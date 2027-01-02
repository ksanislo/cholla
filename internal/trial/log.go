package trial

import (
	"bufio"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

var (
	colours = regexp.MustCompile("\x1b\\[[0-9;]*m")
	// level finds warnings and errors in the text and in the JSON form of the log.
	level = regexp.MustCompile(`\b(WARN|ERROR|FATAL|panic:)|"level":"(WARN|ERROR)`)
	// varies is what differs from one line to the next about the same thing.
	varies = regexp.MustCompile(`"[^"]*"|\S*[0-9]\S*`)
	// harmless are the wrong keys, the unknown names and the stranger at the dashboard that the
	// trial itself comes with, whose answers it looks at, and hosts that are slow to answer at a
	// start, which are compared anyway.
	harmless = []string{"Client rejected", "Request rejected", "dashboard access denied", "Starting without all endpoints"}
)

// NewWarnings reports warnings and errors in stage whose like is not in live.
func (t *Trial) NewWarnings(stage, live io.Reader) int {
	known := map[string]bool{}
	for _, line := range warnings(live) {
		known[alike(line)] = true
	}
	for _, line := range warnings(stage) {
		if known[alike(line)] || slices.ContainsFunc(harmless, func(text string) bool { return strings.Contains(line, text) }) {
			continue
		}
		known[alike(line)] = true
		t.badf("new in the log: %s", line)
	}
	if t.faults == 0 {
		t.okf("no warning or error in its log that the live one does not have")
	}
	return t.faults
}

func warnings(log io.Reader) (lines []string) {
	scanner := bufio.NewScanner(log)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		if line := colours.ReplaceAllString(scanner.Text(), ""); level.MatchString(line) {
			lines = append(lines, line)
		}
	}
	return lines
}

// alike is the same for two lines about the same thing. In JSON the message is in quotes like all
// that varies, so it is taken by its name.
func alike(line string) string {
	if fields := gjson.GetMany(line, "level", "msg"); fields[1].Exists() {
		line = fields[0].String() + " " + fields[1].String()
	}
	return strings.Join(strings.Fields(varies.ReplaceAllString(line, "")), " ")
}
