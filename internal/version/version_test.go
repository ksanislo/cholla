package version

import (
	"bytes"
	"log"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/core/domain"
)

func TestBanners(t *testing.T) {
	was := Version
	t.Cleanup(func() { Version = was })
	escapes := regexp.MustCompile("\x1b\\[[0-9;]*m|\x1b\\]8;[^\x1b\a]*(\x1b\\\\|\a)")

	for _, version := range []string{"0.9.0", "10.10.0+125.g1a2b3c4d5-dirty"} {
		Version = version
		for name, banner := range map[string]string{"plain": formatPlainBanner(), "colour": formatAsciiBanner()} {
			text := escapes.ReplaceAllString(banner, "")
			assert.Contains(t, text, "Cholla "+version, name)
			assert.Contains(t, text, "based on Olla "+UpstreamVersion, name)
			lines := strings.Split(text, "\n")
			for _, line := range lines {
				assert.Equal(t, utf8.RuneCountInString(lines[0]), utf8.RuneCountInString(line), "%s: %q", name, line)
			}
		}
	}

	var out bytes.Buffer
	PrintVersionInfo(true, log.New(&out, "", 0))
	assert.Contains(t, out.String(), "Version: "+Version+"\n")
}

func TestUnstamped(t *testing.T) {
	assert.Regexp(t, `^0\.0\.0-dev(\+[0-9a-f]+(-dirty)?)?$`, unstamped())
	assert.NotEmpty(t, Version, "a build without the script has a version too")
}

func TestDiffers(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"0.9.0", "0.9.0", false},
		{"0.9.0", "0.9.7+5.g1a2b3c4-dirty", false},
		{"0.9.0", "0.10.0", true},
		{"0.9.0", "1.9.0", true},
		{"0.9.0", "0.10.0-beta.1", true},
		{"0.10.0-beta.2", "0.10.0-rc.1", false},
		{"0.10.0", "0.10.0-rc.1+2.g1a2b3c4", false},
		{"0.9.0", "", false},
		{"0.9.0", "0.0.0-dev+1a2b3c4", false},
		{"0.9.0", "nonsense", false},
		{"0.9.0", "a.b.c", false},
	} {
		assert.Equal(t, tt.want, Differs(tt.a, tt.b), "%s and %s", tt.a, tt.b)
		assert.Equal(t, tt.want, Differs(tt.b, tt.a), "%s and %s", tt.b, tt.a)
	}
}

// Linked gateways of any age look for these names to not send a request back.
func TestNamesForOtherGatewaysStay(t *testing.T) {
	assert.True(t, domain.ForwardedByOlla(http.Header{"X-Proxied-By": {WireName + "/" + Version}}))
	assert.True(t, domain.ForwardedByOlla(http.Header{"Via": {"1.1 " + ShortName + "/" + Version}}))
}
