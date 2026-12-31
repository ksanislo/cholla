package unifier

import (
	"regexp"
	"strconv"
	"strings"
)

// NameTraits is what the name of a model suggests about it. It is a guess: whatever a
// backend reports comes first.
type NameTraits struct {
	Family string
	// Params is the number of parameters, such as "35B", and ActiveParams how many of them
	// a mixture of experts uses for each token.
	Params       string
	ActiveParams string
	// Quant is spelt as in the name, in upper case.
	Quant string
}

const (
	namePartStart = `(?i)(?:^|[-_:/@ ])`
	namePartEnd   = `(?:$|[-_:/@. ])`

	// minMillionParams keeps a context such as "1M" from passing for a size.
	minMillionParams = 20
)

var (
	nameParamsPattern = regexp.MustCompile(namePartStart + `((?:\d+x|e)?(\d+(?:\.\d+)?)([bm]))` + namePartEnd)
	nameActivePattern = regexp.MustCompile(namePartStart + `a(\d+(?:\.\d+)?b)` + namePartEnd)
	nameQuantPattern  = regexp.MustCompile(namePartStart +
		`((?:ud-)?(?:int\d+-)?[it]?q\d(?:_[a-z0-9]{1,3})*|int[48]|bf16|fp?(?:8|16|32)|nf4|(?:mx|nv)fp[48]|\d-?bits?|awq|gptq)` + namePartEnd)
	nameFamilyPattern = regexp.MustCompile(`^[a-z]{2,}`)
)

// TraitsFromName reads what it can from the name of a model and leaves the rest empty.
func TraitsFromName(name string) NameTraits {
	name = strings.TrimSpace(name)
	var traits NameTraits
	for _, found := range nameParamsPattern.FindAllStringSubmatch(name, -1) {
		if number, err := strconv.ParseFloat(found[2], 64); err == nil && (strings.EqualFold(found[3], "b") || number >= minMillionParams) {
			// The x of "8x7B" stays as people write it.
			traits.Params = strings.ReplaceAll(strings.ToUpper(found[1]), "X", "x")
			break
		}
	}
	if found := nameActivePattern.FindStringSubmatch(name); found != nil && traits.Params != "" {
		traits.ActiveParams = strings.ToUpper(found[1])
	}
	if found := nameQuantPattern.FindStringSubmatch(name); found != nil {
		traits.Quant = strings.ToUpper(found[1])
		if strings.Contains(traits.Quant, "BIT") {
			traits.Quant = strings.ToLower(found[1])
		}
	}
	if traits.Family, _ = extractFamilyAndVariant(name, ""); traits.Family == "" {
		own := strings.ToLower(name[strings.LastIndexByte(name, '/')+1:])
		traits.Family = nameFamilyPattern.FindString(own)
	}
	return traits
}
