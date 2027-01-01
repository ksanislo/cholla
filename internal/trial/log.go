package trial

import (
	"bufio"
	"io"
	"regexp"
	"strings"
)

var (
	colours = regexp.MustCompile("\x1b\\[[0-9;]*m")
	// level finds warnings and errors in the text and in the JSON form of the log.
	level = regexp.MustCompile(`\b(WARN|ERROR|FATAL|panic:)|"level":"(WARN|ERROR)`)
	// varies is what differs from one line to the next about the same thing.
	varies = regexp.MustCompile(`"[^"]*"|\S*[0-9]\S*`)
)

// NewWarnings reports warnings and errors in stage whose like is not in live.
func (t *Trial) NewWarnings(stage, live io.Reader) int {
	known := map[string]bool{}
	for _, line := range warnings(live) {
		known[alike(line)] = true
	}
	for _, line := range warnings(stage) {
		// The trial itself comes with wrong keys and unknown names, and looks at the answers.
		if known[alike(line)] || strings.Contains(line, "Client rejected") || strings.Contains(line, "Request rejected") {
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

func alike(line string) string {
	return strings.Join(strings.Fields(varies.ReplaceAllString(line, "")), " ")
}
