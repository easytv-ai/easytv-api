package model

import "testing"

func TestPrettyModelName(t *testing.T) {
	cases := map[string]string{
		"qwen-image-2.0-pro":      "Qwen Image 2.0 Pro",
		"gpt-image-2.5-sunburst":  "Gpt Image 2.5 Sunburst",
		"openai/gpt-image-2.5":    "Gpt Image 2.5",
		"easyapi:seedance_1.5":    "Seedance 1.5",
		"qwen-audio-3.0-tts-plus": "Qwen Audio 3.0 Tts Plus",
		"a--b__c":                 "A B C",
		"":                        "",
	}
	for input, want := range cases {
		if got := PrettyModelName(input); got != want {
			t.Fatalf("PrettyModelName(%q) = %q, want %q", input, got, want)
		}
	}
}
