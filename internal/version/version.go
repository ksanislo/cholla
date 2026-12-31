package version

import (
	"fmt"
	"log"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/thushan/olla/internal/util"
	"github.com/thushan/olla/theme"
)

var (
	Name         = "Cholla"
	Edition      = "Community"
	Authors      = "Thushan Fernando"
	Description  = "The AI Proxy for your LLMs"
	Version      = "" // set by the build, see scripts/version.sh
	Commit       = "none"
	Date         = "nowish"
	User         = "local"
	Tool         = "make"
	Runtime      = "Go 1.2x.0"
	Capabilities = []string{
		"load_balancing",
		"health_checking",
		"rate_limiting",
		"model_unification",
		"endpoint_discovery",
		"message_translation",
		"translation_anthropic",
		"passthrough_anthropic",
	}
	SupportedBackends = []string{
		"ollama",
		"lemonade",
		"litellm",
		"llamacpp",
		"lmdeploy",
		"lm_studio",
		"omlx",
		"rapid-mlx",
		"saguaro",
		"sglang",
		"vllm",
		"vllm-mlx",
		"openai_compatible",
		"docker-model-runner",
		"text-embeddings-inference",
	}
	ExperimentalCapabilities = []string{
		"translation_anthropic",
		"passthrough_anthropic",
	}
)

const (
	// BasedOn is the program that Cholla is a fork of, with the release that was merged last.
	BasedOn = "Olla " + UpstreamVersion

	// UpstreamVersion changes when a newer Olla is merged. It is written down here because
	// a checkout need not have Olla's tags.
	UpstreamVersion = "0.2.0"

	// WireName and ShortName are who Cholla says it is to other programs. They stay Olla's:
	// linked gateways know a request that was already forwarded by them, and would send it
	// round in circles under any other name.
	WireName  = "Olla"
	ShortName = "olla"

	GithubHomeText    = "github.com/ksanislo/cholla"
	GithubHomeUri     = "https://" + GithubHomeText
	GithubReleasesUri = GithubHomeUri + "/releases"
	GithubUpstreamUri = "https://github.com/thushan/olla"
	BoxWidth          = 70

	unknownVersion = "0.0.0-dev"
)

func init() {
	if Version == "" {
		Version = unstamped()
	}
}

// unstamped is the version of a binary from a plain "go build", which does not run the
// script that looks for the tag.
func unstamped() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return unknownVersion
	}
	commit, dirty := "", ""
	for _, setting := range info.Settings {
		switch {
		case setting.Key == "vcs.revision":
			commit = "+" + setting.Value[:min(8, len(setting.Value))]
		case setting.Key == "vcs.modified" && setting.Value == "true":
			dirty = "-dirty"
		}
	}
	if commit == "" {
		return unknownVersion
	}
	return unknownVersion + commit + dirty
}

// Differs reports whether two versions of Cholla differ in their first two numbers, which
// change with new features. A version that is not known differs from none.
func Differs(a, b string) bool {
	first, second := release(a), release(b)
	return first != "" && second != "" && first != second
}

// release returns "0.9" for "0.9.1+5.g1a2b3c4", and "" for a build that has no number.
func release(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 3 || strings.HasPrefix(version, unknownVersion) {
		return ""
	}
	for _, number := range parts[:2] {
		if _, err := strconv.ParseUint(number, 10, 32); err != nil {
			return ""
		}
	}
	return parts[0] + "." + parts[1]
}

func PrintVersionInfo(extendedInfo bool, vlog *log.Logger) {
	var b strings.Builder

	if util.ShouldUseColors() {
		b.WriteString(formatAsciiBanner())
	} else {
		b.WriteString(formatPlainBanner())
	}

	if extendedInfo {
		b.WriteString("\n")
		fmt.Fprintf(&b, "Version: %s\n", Version)
		fmt.Fprintf(&b, " Commit: %s\n", Commit)
		fmt.Fprintf(&b, "  Built: %s\n", Date)
		fmt.Fprintf(&b, "  Using: %s\n", Tool)
		fmt.Fprintf(&b, "   With: %s\n", Runtime)
		fmt.Fprintf(&b, "    For: %s\n", runtime.GOOS)
		fmt.Fprintf(&b, "     On: %s\n", runtime.GOARCH)
		fmt.Fprintf(&b, "     By: %s\n", User)
	}

	vlog.Println(b.String())
}

func formatAsciiBanner() string {
	const width = 53
	var b strings.Builder

	b.WriteString(theme.ColourSplash(`╔─────────────────────────────────────────────────────╗
│                                                     │
│   ██████╗██╗  ██╗ ██████╗ ██╗     ██╗      █████╗   │
│  ██╔════╝██║  ██║██╔═══██╗██║     ██║     ██╔══██╗  │
│  ██║     ███████║██║   ██║██║     ██║     ███████║  │
│  ██║     ██╔══██║██║   ██║██║     ██║     ██╔══██║  │
│  ╚██████╗██║  ██║╚██████╔╝███████╗███████╗██║  ██║  │
│                                                     │` + "\n"))

	// shown is what styled looks like without its colours and links.
	line := func(shown, styled string) {
		b.WriteString(theme.ColourSplash("│  "))
		b.WriteString(styled)
		b.WriteString(strings.Repeat(" ", max(0, width-2-len(shown))))
		b.WriteString(theme.ColourSplash("│\n"))
	}
	version := Name + " " + Version
	line(version, theme.ColourVersion(theme.Hyperlink(GithubReleasesUri, version)))
	origin := "based on " + BasedOn + ", "
	line(origin+GithubHomeText, theme.ColourSplash(origin)+theme.StyleUrl(theme.Hyperlink(GithubHomeUri, GithubHomeText)))
	b.WriteString(theme.ColourSplash("╚─────────────────────────────────────────────────────╝"))

	return b.String()
}

func formatPlainBanner() string {
	var b strings.Builder

	b.WriteString("┌" + strings.Repeat("─", BoxWidth-2) + "┐\n")
	b.WriteString(centerLine(Name + " " + Version))
	b.WriteString(centerLine("based on " + BasedOn))
	b.WriteString(centerLine(GithubHomeText))
	b.WriteString("└" + strings.Repeat("─", BoxWidth-2) + "┘")

	return b.String()
}

func centerLine(text string) string {
	if text == "" {
		return "│" + strings.Repeat(" ", BoxWidth-2) + "│\n"
	}

	textLen := len(text)
	if textLen >= BoxWidth-4 { // Leave 4 chars for borders and min padding
		text = text[:BoxWidth-7] + "..."
		textLen = BoxWidth - 4
	}

	totalPadding := BoxWidth - 2 - textLen
	leftPad := totalPadding / 2
	rightPad := totalPadding - leftPad

	return fmt.Sprintf("│%s%s%s│\n",
		strings.Repeat(" ", leftPad),
		text,
		strings.Repeat(" ", rightPad))
}
