package provider

import "testing"

func TestShouldSkipKnownNonChatCatalogModels(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "gpt-image-2.6-flare", want: true},
		{model: "recraft-v4.1-flash-v2", want: true},
		{model: "Kwai-Kolors/Kolors", want: true},
		{model: "diffusiongemma-26b-a4b-it", want: true},
		{model: "heygen-voice-1-turbo", want: true},
		{model: "BAAI/bge-m3", want: true},
		{model: "XingChenASR-V3.2-Ultra", want: true},
		{model: "antdigital/lingdt-decision-fast-1.0:free", want: true},
		{model: "mercury-decide", want: true},
		{model: "perplexity/pplx-decider-v1.3:free", want: true},
		{model: "llama-guard-4-12b", want: true},
		{model: "llama-3.1-nemotron-safety-guard-8b-v3", want: true},
		{model: "llama-3.2-90b-vision-instruct", want: false},
		{model: "google/gemma-4-31b-it", want: false},
		{model: "gpt-5.6-luna", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := ShouldSkip(tt.model); got != tt.want {
				t.Fatalf("ShouldSkip(%q) = %t, want %t", tt.model, got, tt.want)
			}
		})
	}
}
