package provider

import (
	"slices"
	"testing"
)

func TestPickTopModelsPerVendorReturnsTopThreePerVendor(t *testing.T) {
	picks := PickTopModelsPerVendor([]string{
		"claude-sonnet-4.5",
		"claude-sonnet-4.5-thinking",
		"claude-sonnet-4.6",
		"claude-haiku-4.5",
		"gpt-5.4",
		"gpt-5.3-codex",
		"gpt-5.4-mini",
		"gpt-4o",
	}, 3)

	got := make(map[string][]string)
	for _, pick := range picks {
		got[pick.Vendor] = append(got[pick.Vendor], pick.Model)
	}

	wantClaude := []string{
		"claude-sonnet-4.6",
		"claude-sonnet-4.5-thinking",
		"claude-sonnet-4.5",
	}
	wantGPT := []string{
		"gpt-5.4",
		"gpt-5.3-codex",
		"gpt-5.4-mini",
	}

	assertModels := func(vendor string, gotModels, wantModels []string) {
		if len(gotModels) != len(wantModels) {
			t.Fatalf("%s picks = %v, want %v", vendor, gotModels, wantModels)
		}
		for i := range wantModels {
			if gotModels[i] != wantModels[i] {
				t.Fatalf("%s picks = %v, want %v", vendor, gotModels, wantModels)
			}
		}
	}

	assertModels("Claude", got["Claude"], wantClaude)
	assertModels("GPT", got["GPT"], wantGPT)
}

func TestPickTopModelsPerVendorRejectsNonPositiveLimit(t *testing.T) {
	if picks := PickTopModelsPerVendor([]string{"gpt-5.4"}, 0); len(picks) != 0 {
		t.Fatalf("expected no picks, got %v", picks)
	}
}

func TestPickFlagshipsPrefersNewerCoreModelOverKeywordBoost(t *testing.T) {
	got := PickFlagships([]string{"gpt-5.3-codex", "gpt-5.4", "gpt-5.4-mini"})
	if got["GPT"] != "gpt-5.4" {
		t.Fatalf("GPT flagship = %s, want gpt-5.4", got["GPT"])
	}
}

// A capped run must keep every vendor represented: round-robin takes each
// vendor's best before any vendor's second-best. A plain global ranking would
// let a station's 200 GPT variants bury the one Claude model it offers.
func TestSelectTrackedKeepsVendorCoverageUnderCap(t *testing.T) {
	models := []string{
		"gpt-5.4", "gpt-5.3", "gpt-5.2", "gpt-4o", "gpt-5.4-mini",
		"claude-sonnet-4.6", "claude-haiku-4.5",
		"gemini-2.5-pro",
	}
	got := SelectTracked(models, 3)
	if len(got) != 3 {
		t.Fatalf("SelectTracked returned %d models, want 3: %v", len(got), got)
	}
	vendors := make(map[string]bool)
	for _, m := range got {
		vendors[IdentifyVendor(m)] = true
	}
	for _, want := range []string{"GPT", "Claude", "Gemini"} {
		if !vendors[want] {
			t.Fatalf("vendor %s missing from capped selection %v", want, got)
		}
	}
	// Each vendor should contribute its strongest model, not an arbitrary one.
	for _, want := range []string{"gpt-5.4", "claude-sonnet-4.6", "gemini-2.5-pro"} {
		if !slices.Contains(got, want) {
			t.Fatalf("expected flagship %s in capped selection %v", want, got)
		}
	}
}

// The cap exists to survive the 48h staleness sweep: the same models must be
// chosen every round, or most of a large catalog expires before its next turn.
func TestSelectTrackedIsDeterministic(t *testing.T) {
	models := []string{
		"gpt-5.4", "gpt-5.3", "claude-sonnet-4.6", "claude-opus-4.5",
		"gemini-2.5-pro", "deepseek-v3.2", "glm-4.6", "qwen3-max",
	}
	first := SelectTracked(models, 4)
	for i := 0; i < 20; i++ {
		got := SelectTracked(models, 4)
		if !slices.Equal(first, got) {
			t.Fatalf("selection drifted between runs: %v vs %v", first, got)
		}
	}
}

func TestSelectTrackedPassesThroughWhenUnderLimit(t *testing.T) {
	models := []string{"gpt-5.4", "claude-sonnet-4.6"}
	if got := SelectTracked(models, 10); !slices.Equal(got, models) {
		t.Fatalf("SelectTracked = %v, want the input unchanged", got)
	}
	if got := SelectTracked(models, 0); !slices.Equal(got, models) {
		t.Fatalf("SelectTracked with no cap = %v, want the input unchanged", got)
	}
}

func TestResolveClientModeAutoUsesClaudeFamilyNames(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4.6", "sonnet5", "opus4.8", "haiku-3.5"} {
		if got := ResolveClientMode(ClientModeAuto, model); got != ClientModeClaudeCode {
			t.Errorf("ResolveClientMode(auto, %q) = %q, want %q", model, got, ClientModeClaudeCode)
		}
	}
	if got := ResolveClientMode(ClientModeAuto, "gpt-5.6-sol"); got != ClientModeCodex {
		t.Fatalf("ResolveClientMode(auto, gpt-5.6-sol) = %q, want %q", got, ClientModeCodex)
	}
}
