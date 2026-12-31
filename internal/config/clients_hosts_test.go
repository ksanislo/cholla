package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What a client may use when its entry says nothing, nothing clear, or something.
func TestClients_WhichHosts(t *testing.T) {
	const base = "x-base: &base {keychain: }\nx-list: &list {keychain: {gpu: {shared: true}}}\nx-none: &none\n"
	for name, tt := range map[string]struct {
		more           string
		fails          string
		after          string // the rest of the file
		all, one, rest bool
	}{
		"a name and a key":      {all: true, one: true, rest: true},
		"said":                  {more: "hosts: all", all: true, one: true, rest: true},
		"said, with exceptions": {more: "hosts: all, keychain: {gpu: {excluded: true}}", all: true, rest: true},
		"a list":                {more: "keychain: {gpu: {shared: true}}", one: true},
		"an empty list":         {more: "keychain: {}"},
		"a merged list":         {more: "<<: *list", one: true},
		"no value":              {more: "keychain: ", fails: "keychain has no value"},
		"null":                  {more: "keychain: null", fails: "keychain has no value"},
		"tilde":                 {more: "keychain: ~", fails: "keychain has no value"},
		"an alias of nothing":   {more: "keychain: *none", fails: "keychain has no value"},
		"merged without value":  {more: "<<: *base", fails: "keychain has no value"},
		"over a merged list":    {more: "<<: *list, keychain: ", fails: "keychain has no value"},
		"hosts without value":   {more: "hosts: ", fails: "hosts has no value"},
		"hosts empty":           {more: `hosts: ""`, fails: "hosts has no value"},
		"misspelt":              {more: "keychains: {gpu: {shared: true}}", fails: "unknown key"},

		// At the wrong indentation the client has none, and would get every host.
		"keychain at the top level":  {after: "keychain:\n  gpu: {shared: true}\n", fails: "keychain in line 6 is not under a client"},
		"one slip more":              {after: "keychains:\n  gpu: {shared: true}\n", fails: "keychains in line 6 is not"},
		"with capitals":              {after: "Keychain:\n  gpu: {shared: true}\n", fails: "keychain in line 6 is not"},
		"without a value":            {after: "keychain:\n", fails: "keychain in line 6 is not"},
		"under server":               {after: "server:\n  port: 40114\n  keychain: {gpu: {shared: true}}\n", fails: "keychain in line 8 is not"},
		"merged into server":         {after: "server:\n  <<: *list\n", fails: "keychain in line 2 is not"},
		"under an endpoint":          {after: "discovery: {static: {endpoints: [{name: gpu, keychain: {gpu: {shared: true}}}]}}\n", fails: "keychain in line 6 is not"},
		"in a section of no meaning": {after: "some-key-section:\n  - sub: {keychain: {gpu: {shared: true}}}\n", fails: "keychain in line 7 is not"},
		"hosts at the top level":     {after: "hosts: all\n", fails: "hosts in line 6 is not"},
		"hosts under proxy":          {after: "proxy: {hosts: all}\n", fails: "hosts in line 6 is not"},
		"excluded at the top level":  {after: "gpu:\n  excluded: true\n", fails: "excluded in line 7 is not"},
		"excluded under the client":  {more: "excluded: true", fails: "unknown key"},
		"an anchor for clients":      {more: "<<: *list", after: "x-more: {keychain: {}, hosts: all}\n", one: true},
		"another key nearby":         {after: "ghosts: 1\n", all: true, one: true, rest: true},
	} {
		t.Run(name, func(t *testing.T) {
			text := base + "clients:\n  - {name: alice, key: some-key-0123456789, " + tt.more + "}\n" + tt.after
			for what, parse := range map[string]func([]byte, string) (*Config, error){"start": Parse, "live": ParseLive} {
				cfg, err := parse([]byte(text), "test.yaml")
				if tt.fails != "" {
					require.ErrorContains(t, err, tt.fails, what)
					assert.NotContains(t, err.Error(), "some-key")
					continue
				}
				require.NoError(t, err, what)
				c := &cfg.Clients[0]
				_, one := c.Entry("gpu")
				_, rest := c.Entry("other")
				assert.Equal(t, []bool{tt.all, tt.one, tt.rest}, []bool{c.MayUseAll(), one, rest}, what)
			}
		})
	}
}
