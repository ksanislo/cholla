package constants

import "strings"

// RankHeaders and RankFields are all the names under which a Saguaro or another Olla may be
// told how important a request is, whatever the config reads itself.
var (
	RankHeaders = []string{HeaderXSaguaroRank, HeaderXSaguaroPriority, HeaderXPriorityRank}
	RankFields  = []string{"rank", "priority"}
)

// SameHeader reports whether two names are one header to a server that reads X_Name as
// X-Name, as CGI-style ones do.
func SameHeader(x, y string) bool {
	return strings.EqualFold(strings.ReplaceAll(x, "_", "-"), strings.ReplaceAll(y, "_", "-"))
}
