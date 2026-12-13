// Package aijudge provides a multi-model AI rubric evaluator for Go and
// Laravel for Go applications: OpenRouter multimodal judge client and
// deterministic mock judge, trimmed-mean/median multi-judge aggregation with
// measured-signal blending and split detection, daily/monthly/per-item AI
// spend ledger with automatic kill-switch pause, SSRF-safe HTML/meta/prompt-
// injection capture and sanitizer, atomic FOR UPDATE daily slot reservation
// (with Postgres and in-memory adapters), and a 200x54 embeddable SVG score
// badge renderer with XML escaping and ETag/cache headers.
package aijudge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

const (
	// DefaultQuorum is the minimum number of valid judge votes required.
	DefaultQuorum = 3
	// DefaultSplitThreshold marks a criterion as split when max-min >= threshold.
	DefaultSplitThreshold = 5.0
	// DefaultMeasuredWeight blends 60% measured score + 40% judge aggregate on measured criteria.
	DefaultMeasuredWeight = 0.6
	// DefaultBudgetInputTokens is the worst-case input token budget per judge call.
	DefaultBudgetInputTokens = 14000
	// DefaultBudgetMaxOutputTokens is the max completion token cap per judge call.
	DefaultBudgetMaxOutputTokens = 1000
	// DefaultBudgetTokensPerImage is the worst-case input token estimate per multimodal image.
	DefaultBudgetTokensPerImage = 1600
)

// CriterionDef defines a single weighted rubric criterion.
type CriterionDef struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	LooksAt  string  `json:"looksAt"`
	Weight   float64 `json:"weight"`
	Measured bool    `json:"measured,omitempty"`
}

// DefaultCriteria is the built-in 9-criterion product launch rubric (weights sum to 100).
var DefaultCriteria = []CriterionDef{
	{Key: "design", Label: "Design", LooksAt: "Visual polish, hierarchy, typography, consistency, desktop and mobile", Weight: 15},
	{Key: "landing", Label: "Landing page", LooksAt: "Is the value prop clear in 5 seconds? Primary CTA, structure, social proof, mobile layout", Weight: 15},
	{Key: "copy", Label: "Copy", LooksAt: "Clarity, specificity, benefit over feature, no filler, grammar", Weight: 12},
	{Key: "uniqueness", Label: "Idea uniqueness", LooksAt: "Novelty vs. the most similar past launches and well-known incumbents", Weight: 12},
	{Key: "seo", Label: "SEO", LooksAt: "title/description length, one H1, headings, canonical, robots, sitemap, lang, alt coverage, structured data", Weight: 10},
	{Key: "social", Label: "Meta / OG", LooksAt: "og:title/description/image present and sized, twitter:card, favicon; OG image quality", Weight: 8},
	{Key: "performance", Label: "Performance", LooksAt: "LCP, FCP, CLS, TTFB, page weight, JS bytes, request count", Weight: 10, Measured: true},
	{Key: "accessibility", Label: "Accessibility", LooksAt: "axe-core violations by impact, contrast, alt text, labels, lang", Weight: 8, Measured: true},
	{Key: "pricing", Label: "Pricing clarity", LooksAt: "Can a visitor find the price and what they get within one click? Free tier/trial clear? Hidden contact-us?", Weight: 10},
}

// JudgeSpec defines one model on the multi-model judging panel and its token pricing.
type JudgeSpec struct {
	Key     string  `json:"key"`
	Model   string  `json:"model"`
	InPerM  float64 `json:"inPerM"`
	OutPerM float64 `json:"outPerM"`
}

// DefaultPanel configures four distinct provider families for trimmed-mean consensus.
var DefaultPanel = []JudgeSpec{
	{Key: "deepseek-v4.1-flash", Model: "deepseek/deepseek-v4.1-flash-1017", InPerM: 0.15, OutPerM: 0.6},
	{Key: "gemini-3.1-flash-lite", Model: "google/gemini-3.1-flash-lite", InPerM: 0.25, OutPerM: 1.5},
	{Key: "gpt-6-luna", Model: "openai/gpt-6-luna", InPerM: 0.10, OutPerM: 0.5},
	{Key: "claude-haiku-5.5", Model: "anthropic/claude-haiku-5.5", InPerM: 0.10, OutPerM: 0.5},
}

// ResolvePanel parses a JSON judge panel string or returns a copy of DefaultPanel
// when raw is empty. It validates four distinct judge keys and provider families.
func ResolvePanel(raw string) ([]JudgeSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		cp := make([]JudgeSpec, len(DefaultPanel))
		copy(cp, DefaultPanel)
		return cp, nil
	}
	var panel []JudgeSpec
	if err := json.Unmarshal([]byte(raw), &panel); err != nil {
		return nil, fmt.Errorf("aijudge: parse panel JSON: %w", err)
	}
	if len(panel) != 4 {
		return nil, errors.New("aijudge: judge panel must configure exactly 4 judges")
	}
	keys := make(map[string]bool, len(panel))
	families := make(map[string]bool, len(panel))
	for _, j := range panel {
		if strings.TrimSpace(j.Key) == "" || strings.TrimSpace(j.Model) == "" ||
			math.IsNaN(j.InPerM) || math.IsInf(j.InPerM, 0) || j.InPerM <= 0 ||
			math.IsNaN(j.OutPerM) || math.IsInf(j.OutPerM, 0) || j.OutPerM <= 0 {
			return nil, errors.New("aijudge: invalid judge spec in panel")
		}
		keys[j.Key] = true
		families[strings.Split(j.Model, "/")[0]] = true
	}
	if len(keys) != 4 || len(families) != 4 {
		return nil, errors.New("aijudge: configure four distinct judge keys and provider families")
	}
	return panel, nil
}

// CallBudget defines worst-case token budgets shared between generation caps
// and spend reservations.
type CallBudget struct {
	InputTokens     int
	MaxOutputTokens int
	TokensPerImage  int
}

func (b CallBudget) normalized() CallBudget {
	if b.InputTokens <= 0 {
		b.InputTokens = DefaultBudgetInputTokens
	}
	if b.MaxOutputTokens <= 0 {
		b.MaxOutputTokens = DefaultBudgetMaxOutputTokens
	}
	if b.TokensPerImage <= 0 {
		b.TokensPerImage = DefaultBudgetTokensPerImage
	}
	return b
}

// MaxCallCost computes the worst-case USD reservation for spec given this
// budget and the number of non-empty multimodal images attached to the call.
func (b CallBudget) MaxCallCost(spec JudgeSpec, imageCount int) (float64, error) {
	if imageCount < 0 {
		return 0, errors.New("aijudge: negative image count")
	}
	if math.IsNaN(spec.InPerM) || math.IsInf(spec.InPerM, 0) || spec.InPerM <= 0 ||
		math.IsNaN(spec.OutPerM) || math.IsInf(spec.OutPerM, 0) || spec.OutPerM <= 0 {
		return 0, fmt.Errorf("aijudge: invalid token pricing for judge %q", spec.Key)
	}
	nb := b.normalized()
	inTokens := nb.InputTokens + imageCount*nb.TokensPerImage
	if inTokens <= 0 || nb.MaxOutputTokens <= 0 {
		return 0, errors.New("aijudge: invalid token budget")
	}
	cost := MaxCallCostWithBudget(spec, inTokens, nb.MaxOutputTokens)
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
		return 0, fmt.Errorf("aijudge: invalid reservation estimate for judge %q", spec.Key)
	}
	return cost, nil
}

// MaxCallCost returns the worst-case USD cost reservation for a single judge call.
func MaxCallCost(spec JudgeSpec) float64 {
	return MaxCallCostWithBudget(spec, DefaultBudgetInputTokens, DefaultBudgetMaxOutputTokens)
}

// MaxCallCostWithBudget computes worst-case USD cost for custom input/output token budgets.
func MaxCallCostWithBudget(spec JudgeSpec, inTokens, outTokens int) float64 {
	return (float64(inTokens)*spec.InPerM + float64(outTokens)*spec.OutPerM) / 1_000_000.0
}

// CallCost computes actual USD cost from reported prompt and completion tokens.
func CallCost(spec JudgeSpec, inTokens, outTokens int) float64 {
	return (float64(inTokens)*spec.InPerM + float64(outTokens)*spec.OutPerM) / 1_000_000.0
}

// Subject describes the product or item being evaluated by the judging panel.
type Subject struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Tagline     string `json:"tagline,omitempty"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	URL         string `json:"url"`
}

// JudgeCriterionScore is one judge's 1..10 score and rationale for a criterion.
type JudgeCriterionScore struct {
	Score     float64 `json:"score"`
	Rationale string  `json:"rationale"`
}

// JudgeOutput is the structured JSON evaluation returned by a single judge model.
type JudgeOutput struct {
	Scores            map[string]JudgeCriterionScore `json:"scores"`
	Verdict           string                         `json:"verdict"`
	Strengths         []string                       `json:"strengths"`
	Fixes             []string                       `json:"fixes"`
	InjectionDetected bool                           `json:"injectionDetected"`
	Confidence        float64                        `json:"confidence"`
}

// JudgeVote binds a judge key to its validated JudgeOutput.
type JudgeVote struct {
	Judge  string
	Output JudgeOutput
}

// CriterionVote records one judge's vote inside a published CriterionResult.
type CriterionVote struct {
	Judge     string  `json:"judge"`
	Score     float64 `json:"score"`
	Rationale string  `json:"rationale"`
}

// CriterionResult is one rubric criterion in the aggregated Scorecard.
type CriterionResult struct {
	Key        string          `json:"key"`
	JudgeScore float64         `json:"judgeScore"`
	Measured   *float64        `json:"measured"`
	Score      float64         `json:"score"`
	Split      bool            `json:"split"`
	Votes      []CriterionVote `json:"votes"`
}

// JudgeSummary summarizes one judge's verdict and total inside a Scorecard.
type JudgeSummary struct {
	Judge             string   `json:"judge"`
	Total             float64  `json:"total"`
	Verdict           string   `json:"verdict"`
	Strengths         []string `json:"strengths"`
	Fixes             []string `json:"fixes"`
	InjectionDetected bool     `json:"injectionDetected"`
	Confidence        float64  `json:"confidence"`
}

// Scorecard is the final multi-judge consensus evaluation.
type Scorecard struct {
	Criteria       []CriterionResult `json:"criteria"`
	Total          float64           `json:"total"`
	MinJudgeTotal  float64           `json:"minJudgeTotal"`
	Judges         []JudgeSummary    `json:"judges"`
	InjectionVotes int               `json:"injectionVotes"`
}

// PerfMetrics holds measured page performance signals.
type PerfMetrics struct {
	TTFBMs        *float64 `json:"ttfbMs"`
	FCPMs         *float64 `json:"fcpMs"`
	LCPMs         *float64 `json:"lcpMs"`
	CLS           *float64 `json:"cls"`
	TransferBytes float64  `json:"transferBytes"`
	JSBytes       float64  `json:"jsBytes"`
	RequestCount  float64  `json:"requestCount"`
}

// AxeSummary holds measured accessibility violation counts by impact.
type AxeSummary struct {
	Critical int `json:"critical"`
	Serious  int `json:"serious"`
	Moderate int `json:"moderate"`
	Minor    int `json:"minor"`
}

// InjectionPrepass holds prompt-injection detection findings from HTML capture.
type InjectionPrepass struct {
	HiddenJudgeDirected bool     `json:"hiddenJudgeDirected"`
	Signals             []string `json:"signals"`
}

// CaptureData holds extracted site metadata, sanitized visible/pricing text,
// measured performance/accessibility scores, and prompt-injection findings.
type CaptureData struct {
	FinalURL    string             `json:"finalUrl"`
	StatusCode  int                `json:"statusCode"`
	Title       string             `json:"title"`
	Description string             `json:"description"`
	VisibleText string             `json:"visibleText"`
	PricingText string             `json:"pricingText"`
	Signals     map[string]any     `json:"signals"`
	Perf        PerfMetrics        `json:"perf"`
	Axe         AxeSummary         `json:"axe"`
	Measured    map[string]float64 `json:"measured"`
	Estimated   map[string]float64 `json:"estimated,omitempty"`
	Injection   InjectionPrepass   `json:"injection"`
	CapturedAt  string             `json:"capturedAt"`
}

// JudgeCallInput carries all text and multimodal image inputs for one judge call.
type JudgeCallInput struct {
	Spec     JudgeSpec
	Subject  Subject
	Capture  CaptureData
	Images   map[string][]byte // e.g. "desktopFold", "mobileFold", "ogImage"
	Criteria []CriterionDef
}

// JudgeCallResult is the output and usage telemetry from a single judge call.
type JudgeCallResult struct {
	Model       string
	Output      JudgeOutput
	InTokens    int
	OutTokens   int
	CostUSD     float64
	CostUnknown bool
}

// JudgeClient evaluates a Subject using a single JudgeSpec.
type JudgeClient interface {
	Evaluate(ctx context.Context, in JudgeCallInput) (JudgeCallResult, error)
}

// JudgeClientFunc adapts an ordinary function into a JudgeClient.
type JudgeClientFunc func(ctx context.Context, in JudgeCallInput) (JudgeCallResult, error)

func (f JudgeClientFunc) Evaluate(ctx context.Context, in JudgeCallInput) (JudgeCallResult, error) {
	return f(ctx, in)
}
