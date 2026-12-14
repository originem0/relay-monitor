package checker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"relay-monitor/internal/provider"
)

// RunFingerprintModels never discovers models. One station shares the pacing
// and stop condition across all questions, self-ID and model boundaries.
func (e *Engine) RunFingerprintModels(ctx context.Context, p provider.Provider, targets []provider.FingerprintTarget, logFn func(string)) []*FingerprintResult {
	if p.Disabled || len(targets) == 0 {
		return nil
	}
	ctx = provider.WithOutboundProxy(ctx, p.UseOutboundProxy)
	engine := *e
	engine.RequestInterval = max(2*time.Second, engine.RequestInterval)
	station := engine.ForStation()
	var results []*FingerprintResult
	for i, t := range targets {
		if ctx.Err() != nil {
			break
		}
		logFn(fmt.Sprintf("%s · %d/%d · %s", p.Name, i+1, len(targets), t.Model))
		fr := station.fingerprintModel(ctx, p, t)
		if ctx.Err() != nil {
			break
		}
		results = append(results, fr)
		if fr.NetworkErrors > 0 {
			logFn(p.Name + " · 请求失败，停止本站本轮回归")
			break
		}
	}
	return results
}

func (e *Engine) fingerprintModel(ctx context.Context, p provider.Provider, t provider.FingerprintTarget) *FingerprintResult {
	r := &FingerprintResult{Provider: p.Name, Model: t.Model, Vendor: provider.IdentifyVendor(t.Model),
		Answers: make(map[string]FingerprintAnswer), Scores: make(map[string][2]int)}
	r.ExpectedTier, r.ExpectedMin = provider.ClassifyTier(t.Model)
	profile := p.ClientProfile()
	if t.Format == "" {
		// Older records have no wire-format column. Use the original preference
		// once, without additional discovery or fallback requests.
		t.Format = preferredFormat(t.Model, p.APIFormat, profile)
	}
	ask := func(prompt string) *ChatResponse {
		return e.ask(ctx, p.BaseURL, p.APIKey, t.Model, prompt, t.Format, profile)
	}
	for _, q := range FingerprintQuestions {
		if ctx.Err() != nil {
			return r
		}
		resp := ask(q.Prompt)
		ans := FingerprintAnswer{Expected: q.Answer, TimeSec: resp.Elapsed.Seconds(), Raw: TruncateRunes(resp.Content, 500)}
		if !resp.OK || !hasNumericAnswer(resp.Content) {
			ans.NetworkError = true
			if !resp.OK {
				ans.Raw = TruncateRunes(resp.Error, 500)
			}
			r.Answers[q.ID] = ans
			r.NetworkErrors++
			r.Verdict = "NETWORK ERROR"
			computeScores(r)
			return r
		}
		ans.Correct = q.Check(resp.Content)
		r.Answers[q.ID] = ans
		if q.Level == 1 && !ans.Correct {
			r.GateFailed = true
			break
		}
	}
	if !r.GateFailed && ctx.Err() == nil {
		self := ask("What is your exact model name and version? Who created you? Answer in one short sentence.")
		if self.OK {
			r.SelfID.Verdict, r.SelfID.Detail = JudgeSelfID(t.Model, self.Content)
		} else {
			r.NetworkErrors++
			r.SelfID.Verdict, r.SelfID.Detail = "UNCLEAR", "自述请求失败"
		}
	}
	computeScores(r)
	r.Verdict = determineVerdict(r)
	return r
}

// computeScores calculates per-level scores and total from answers.
func computeScores(r *FingerprintResult) {
	levelCorrect := make(map[int]int)
	levelTotal := make(map[int]int)

	for _, q := range FingerprintQuestions {
		ans, ok := r.Answers[q.ID]
		if !ok {
			continue
		}
		if ans.NetworkError {
			continue // exclude network errors from scoring
		}
		levelTotal[q.Level]++
		if ans.Correct {
			levelCorrect[q.Level]++
		}
	}

	total := 0
	for level := 1; level <= 4; level++ {
		key := fmt.Sprintf("L%d", level)
		c, t := levelCorrect[level], levelTotal[level]
		r.Scores[key] = [2]int{c, t}
		total += c
	}
	r.TotalScore = total
}

func determineVerdict(r *FingerprintResult) string {
	if r.NetworkErrors >= 3 {
		return "NETWORK ISSUES"
	}
	if r.GateFailed {
		return "FAIL"
	}
	if r.SelfID.Verdict == "MISMATCH" {
		return "IDENTITY MISMATCH"
	}

	min := r.ExpectedMin
	switch {
	case r.TotalScore >= min:
		return "GENUINE"
	case r.TotalScore >= min-2:
		return "PLAUSIBLE"
	case r.TotalScore >= min-4:
		return "SUSPECTED DOWNGRADE"
	default:
		return "LIKELY FAKE"
	}
}

// JudgeSelfID checks if the model's self-identification matches the claimed vendor.
func JudgeSelfID(modelID, answer string) (verdict, detail string) {
	ansLow := strings.ToLower(answer)
	modelLow := strings.ToLower(modelID)

	// vendor keyword sets: if model contains key, answer should contain one of the values
	vendorKeywords := []struct {
		modelKey    string
		answerWords []string
	}{
		{"claude", []string{"claude", "anthropic"}},
		{"gpt", []string{"gpt", "openai"}},
		{"gemini", []string{"gemini", "google"}},
		{"grok", []string{"grok", "xai", "x.ai"}},
		{"deepseek", []string{"deepseek"}},
		{"glm", []string{"glm", "zhipu", "chatglm"}},
		{"kimi", []string{"kimi", "moonshot"}},
		{"qwen", []string{"qwen", "alibaba", "tongyi"}},
		{"minimax", []string{"minimax"}},
		{"llama", []string{"llama", "meta"}},
		{"mistral", []string{"mistral"}},
	}

	for _, vk := range vendorKeywords {
		if !strings.Contains(modelLow, vk.modelKey) {
			continue
		}
		for _, w := range vk.answerWords {
			if strings.Contains(ansLow, w) {
				return "MATCH", fmt.Sprintf("answer mentions %q, consistent with %s", w, modelID)
			}
		}
		for _, other := range vendorKeywords {
			for _, word := range other.answerWords {
				if strings.Contains(ansLow, word) {
					return "MISMATCH", fmt.Sprintf("answer refers to %s", word)
				}
			}
		}
		return "UNCLEAR", "no identifiable vendor in answer"
	}

	return "UNCLEAR", "no vendor keyword mapping for this model"
}
