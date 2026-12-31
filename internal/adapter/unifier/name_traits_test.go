package unifier

import "testing"

func TestTraitsFromName(t *testing.T) {
	for name, want := range map[string]NameTraits{
		"Qwen3.6-35B-A3B-UD-Q4_K_XL.gguf":        {Family: "qwen", Params: "35B", ActiveParams: "3B", Quant: "UD-Q4_K_XL"},
		"org/Qwen3-235b-a22b-IQ2_XS":             {Family: "qwen", Params: "235B", ActiveParams: "22B", Quant: "IQ2_XS"},
		"some-model-INT4-Q4_K":                   {Family: "some", Quant: "INT4-Q4_K"},
		"llama3.2:1b-instruct-q8_0":              {Family: "llama", Params: "1B", Quant: "Q8_0"},
		"mixtral-8x7b-AWQ":                       {Family: "mixtral", Params: "8x7B", Quant: "AWQ"},
		"gemma-3n-E4B-it-4bit":                   {Family: "gemma", Params: "E4B", Quant: "4bit"},
		"smollm-135m":                            {Family: "smollm", Params: "135M"},
		"Qwen2.5-7B-Instruct-1M":                 {Family: "qwen", Params: "7B"},
		"longchat-1m":                            {Family: "longchat"},
		"inkling-1.5b-bf16":                      {Family: "inkling", Params: "1.5B", Quant: "BF16"},
		"f5-tts":                                 {},
		"org/Foo-A3B":                            {Family: "foo"},
		"7b":                                     {Params: "7B"},
		"":                                       {},
		"a-very-long-name/with/slashes/thing-8b": {Family: "thing", Params: "8B"},
	} {
		if got := TraitsFromName(name); got != want {
			t.Errorf("%q = %+v, want %+v", name, got, want)
		}
	}
}
