package util

import (
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tidwall/gjson"
)

func nested(levels int) string {
	return strings.Repeat("[", levels) + strings.Repeat("]", levels)
}

func TestValidJSON(t *testing.T) {
	t.Parallel()
	many := strings.Repeat(`{"a":["]"]},`, 2*MaxJSONDepth)
	for name, tt := range map[string]struct {
		data          string
		valid, tooFar bool
	}{
		"empty":                  {data: ""},
		"object":                 {data: ` {"a":[1,"x"]}`, valid: true},
		"broken":                 {data: `{"a":[1}`},
		"deepest allowed":        {data: nested(MaxJSONDepth), valid: true},
		"one more":               {data: nested(MaxJSONDepth + 1), tooFar: true},
		"objects":                {data: strings.Repeat(`{"a":`, MaxJSONDepth+1) + "1" + strings.Repeat("}", MaxJSONDepth+1), tooFar: true},
		"never closed":           {data: strings.Repeat("[", 9_000_000), tooFar: true},
		"wide":                   {data: "[" + many + "1]", valid: true},
		"in a string":            {data: `{"a":"` + strings.Repeat("[", 5000) + `"}`, valid: true},
		"after escaped quotes":   {data: `{"a":"\"` + strings.Repeat(`[\\\"`, 5000) + `"}`, valid: true},
		"after an escaped slash": {data: `{"a":"\\","b":` + nested(MaxJSONDepth) + `}`, tooFar: true},
		"in an endless string":   {data: `{"a":"` + strings.Repeat("[", 5000)},
		"not JSON":               {data: "x" + strings.Repeat("[", 5000)},
	} {
		assert.Equal(t, tt.valid, ValidJSON([]byte(tt.data)), name)
		assert.Equal(t, tt.tooFar, JSONTooDeep([]byte(tt.data)), name)
	}
	assert.Contains(t, ErrJSONTooDeep.Error(), strconv.Itoa(MaxJSONDepth))
}

func TestJSONTooDeep_NeedsNoMemory(t *testing.T) {
	data := []byte("[" + strings.Repeat(`{"a":"x"},`, 10_000) + "1]")
	assert.Zero(t, testing.AllocsPerRun(10, func() { JSONTooDeep(data) }))
	// The scanner comes from a pool, which the race detector empties at random.
	assert.LessOrEqual(t, testing.AllocsPerRun(10, func() { ValidJSON(data) }), 3.0)
}

// What it accepts is what others accept, up to the depth.
func FuzzValidJSON(f *testing.F) {
	for _, seed := range []string{`{"a":[1,"\"["]}`, `[[["\\"]]]`, `{"a":"\`, `"[`, `]]]][[[`} {
		f.Add(seed, 3)
	}
	f.Fuzz(func(t *testing.T, data string, times int) {
		if len(data) > 1000 {
			return
		}
		data = strings.Repeat(data, max(1, times%600))
		defer debug.SetMaxStack(debug.SetMaxStack(64 << 20))
		if got, want := ValidJSON([]byte(data)), gjson.Valid(data); got != want && !JSONTooDeep([]byte(data)) {
			t.Errorf("%t, gjson says %t: %q", got, want, data)
		}
	})
}

func BenchmarkValidJSON(b *testing.B) {
	code := `{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat(`if x[\"a\"] { return []int{1, 2} }\n`, 60) + `"},{"type":"tool_use","input":{"path":"a/b","lines":[1,2]}}]},`
	prose := `{"role":"user","content":"` + strings.Repeat("a line of plain text without anything special ", 1000) + `"},`
	for _, size := range []int{1 << 20, 20 << 20} {
		for name, message := range map[string]string{"code": code, "prose": prose} {
			body := []byte(`{"messages":[` + strings.Repeat(message, size/len(message)) + `{}]}`)
			for what, check := range map[string]func([]byte) bool{"before": gjson.ValidBytes, "after": ValidJSON, "depth": JSONTooDeep} {
				b.Run(name+"/"+strconv.Itoa(size>>20)+"MB/"+what, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						check(body)
					}
				})
			}
		}
	}
}
