package handlers

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode"

	"github.com/thushan/olla/internal/core/domain"
)

// How an absolute path begins: /, ~/, C:\ or \\server.
const pathRoot = `(?:[A-Za-z]:[\\/]|\\\\|~\w*/|/)`

var (
	urlInText = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]+://[^\s"'<>` + "`]*")
	// Without a space, so that a path or an address within it ends where the word does.
	wordInText = regexp.MustCompile(`[^\s"'<>(),;` + "`]+")
	ipv4InWord = regexp.MustCompile(`(?:^|[^\d.])\d{1,3}(?:\.\d{1,3}){3}(?:[^\d]|$)`)
	// A name with a letter, so that 12:30 stays, and nothing after the port, so that
	// 2026-05-04T12:30:01 and qwen:70b do.
	portInWord = regexp.MustCompile(`(?:^|[^\w.:-])[\w.-]*[A-Za-z][\w.-]*:\d{2,5}(?:[^\w:]|:?$)`)

	// In quotes a path may have spaces. Elsewhere only a folder with one leaves a rest.
	quotedPath = regexp.MustCompile(`(["'` + "`])" + pathRoot + `(?:[^"'` + "`]*" + `[\\/])?([^"'\\/` + "`]+)" + `[\\/]*(["'` + "`])")
	// Not after a letter or digit, so that 12/24 GiB, tokens/s and llama/Qwen-3 stay.
	plainPath = regexp.MustCompile(`(^|[^\pL\pN_.%~])` + pathRoot + `(?:[^\s"'<>|` + "`]*" + `[\\/])?([^\s"'<>|\\/` + "`]+)" + `[\\/]*`)
)

// withoutPlaces takes addresses out of a host's own words, and all but the last part of
// absolute paths. The reader is somebody else's gateway.
func withoutPlaces(text string) string {
	if cut, long := strings.CutSuffix(text, "..."); long {
		// The last word is cut off, and what is left of it may no longer look like what it was.
		text = cut[:strings.LastIndexFunc(cut, unicode.IsSpace)+1] + "..."
	}
	text = urlInText.ReplaceAllString(text, "")
	text = wordInText.ReplaceAllStringFunc(text, func(word string) string {
		parts := strings.Split(word, "/")
		for i, part := range parts {
			if hasAddress(part) {
				return strings.Join(parts[:i], "/")
			}
		}
		return word
	})
	text = quotedPath.ReplaceAllString(text, "$1$2$3")
	text = plainPath.ReplaceAllString(text, "$1$2")
	return strings.Join(strings.Fields(text), " ")
}

func hasAddress(word string) bool {
	if ipv4InWord.MatchString(word) || portInWord.MatchString(word) {
		return true
	}
	if strings.Count(word, ":") < 2 {
		return false
	}
	for piece := range strings.FieldsFuncSeq(word, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(":.%", r)
	}) {
		for _, address := range []string{piece, strings.TrimRight(piece, ":.")} {
			if _, err := netip.ParseAddr(address); err == nil {
				return true
			}
		}
	}
	return false
}

// textForPeers makes a host's own words fit for another gateway. It returns nothing for a
// text that names one of the hidden models, given in lower case.
func textForPeers(text string, hidden []string) string {
	text = withoutPlaces(text)
	lower := strings.ToLower(text)
	for _, name := range hidden {
		// Files and messages often have a name without its owner and tag.
		short, _, _ := strings.Cut(name[strings.LastIndex(name, "/")+1:], ":")
		if strings.Contains(lower, name) || short != "" && strings.Contains(lower, short) {
			return ""
		}
	}
	return text
}

// cleanErrors rewrites every text in details that a host chose freely.
func cleanErrors(details *domain.FleetHostDetails, hidden []string) {
	clean := func(failed *domain.LoadErrorStatus) {
		if failed != nil {
			failed.Message = textForPeers(failed.Message, hidden)
		}
	}
	if host := details.Host; host != nil {
		clean(host.Error)
		if host.Blocked != nil {
			host.Blocked.Reason = textForPeers(host.Blocked.Reason, hidden)
		}
	}
	for i := range details.Models {
		clean(details.Models[i].Error)
	}
}
