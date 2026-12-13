package aijudge

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

func round1(n float64) float64 {
	return math.Round(n*10) / 10
}

// Median returns the statistical median of values (0 if empty).
func Median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := make([]float64, len(values))
	copy(cp, values)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

// TrimmedMean drops the highest and lowest of 4 values and averages the middle
// two; for any other slice length it falls back to Median.
func TrimmedMean(values []float64) float64 {
	if len(values) == 4 {
		cp := make([]float64, 4)
		copy(cp, values)
		sort.Float64s(cp)
		return (cp[1] + cp[2]) / 2
	}
	return Median(values)
}

// JudgeScore returns a judge's score for key clamped to [1, 10] (defaults to 1).
func JudgeScore(out JudgeOutput, key string) float64 {
	s, ok := out.Scores[key]
	if !ok || math.IsNaN(s.Score) || math.IsInf(s.Score, 0) {
		return 1
	}
	if s.Score < 1 {
		return 1
	}
	if s.Score > 10 {
		return 10
	}
	return s.Score
}

// JudgeTotal computes one judge's weighted 0..100 score using DefaultCriteria.
func JudgeTotal(out JudgeOutput) float64 {
	return JudgeTotalWithCriteria(out, DefaultCriteria)
}

func validateCriteria(criteria []CriterionDef) error {
	if len(criteria) == 0 {
		return errors.New("aijudge: criteria must not be empty")
	}
	seen := make(map[string]struct{}, len(criteria))
	var totalWeight float64
	for _, c := range criteria {
		key := strings.TrimSpace(c.Key)
		if key == "" {
			return errors.New("aijudge: criterion key must not be empty")
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("aijudge: duplicate criterion key %q", key)
		}
		seen[key] = struct{}{}
		if math.IsNaN(c.Weight) || math.IsInf(c.Weight, 0) || c.Weight < 0 {
			return fmt.Errorf("aijudge: invalid weight for criterion %q", key)
		}
		totalWeight += c.Weight
	}
	if math.IsNaN(totalWeight) || math.IsInf(totalWeight, 0) || totalWeight <= 0 {
		return errors.New("aijudge: total criterion weight must be positive and finite")
	}
	return nil
}

// JudgeTotalWithCriteria computes one judge's weighted 0..100 score (rounded to
// one decimal) across custom criteria.
func JudgeTotalWithCriteria(out JudgeOutput, criteria []CriterionDef) float64 {
	if len(criteria) == 0 {
		criteria = DefaultCriteria
	}
	if err := validateCriteria(criteria); err != nil {
		return 0
	}
	var sum, totalWeight float64
	for _, c := range criteria {
		sum += c.Weight * JudgeScore(out, c.Key)
		totalWeight += c.Weight
	}
	if totalWeight <= 0 {
		return 0
	}
	// Each score is 1..10; normalize to 0..100 scale.
	return round1((sum / totalWeight) * 10)
}

// ValidateJudgeOutput checks that every criterion has a finite score in [1, 10]
// and a non-empty verdict, clamping confidence to [0, 1].
func ValidateJudgeOutput(out *JudgeOutput, criteria []CriterionDef) error {
	if out == nil || len(out.Scores) == 0 {
		return errors.New("aijudge: judge output missing scores")
	}
	if len(criteria) == 0 {
		criteria = DefaultCriteria
	}
	if err := validateCriteria(criteria); err != nil {
		return err
	}
	for _, c := range criteria {
		s, ok := out.Scores[c.Key]
		if !ok || math.IsNaN(s.Score) || math.IsInf(s.Score, 0) || s.Score < 1 || s.Score > 10 {
			return fmt.Errorf("aijudge: invalid score for criterion %s", c.Key)
		}
	}
	if strings.TrimSpace(out.Verdict) == "" {
		return errors.New("aijudge: judge output missing verdict")
	}
	if math.IsNaN(out.Confidence) || math.IsInf(out.Confidence, -1) || out.Confidence < 0 {
		out.Confidence = 0
	}
	if math.IsInf(out.Confidence, 1) || out.Confidence > 1 {
		out.Confidence = 1
	}
	return nil
}

// AggregateOptions customizes multi-judge rubric aggregation.
type AggregateOptions struct {
	Criteria       []CriterionDef
	Quorum         int
	SplitThreshold float64
	MeasuredWeight float64
}

func (o AggregateOptions) normalized() AggregateOptions {
	out := o
	if len(out.Criteria) == 0 {
		out.Criteria = DefaultCriteria
	}
	if out.Quorum <= 0 {
		out.Quorum = DefaultQuorum
	}
	if math.IsNaN(out.SplitThreshold) || math.IsInf(out.SplitThreshold, 0) || out.SplitThreshold <= 0 {
		out.SplitThreshold = DefaultSplitThreshold
	}
	if math.IsNaN(out.MeasuredWeight) || math.IsInf(out.MeasuredWeight, 0) || out.MeasuredWeight <= 0 || out.MeasuredWeight > 1 {
		out.MeasuredWeight = DefaultMeasuredWeight
	}
	return out
}

// AggregateResult holds either a valid consensus Scorecard or quorum failure info.
type AggregateResult struct {
	OK          bool
	Scorecard   *Scorecard
	ValidJudges int
}

// Aggregate combines judge votes and optional measured signals using defaults:
// quorum=3, 4-judge trimmed mean (median for 3), 60/40 measured blend on
// measured criteria, and split detection when max-min >= 5.
func Aggregate(votes []JudgeVote, measured map[string]float64) AggregateResult {
	return AggregateWithOptions(votes, measured, AggregateOptions{})
}

// AggregateWithOptions performs multi-judge consensus aggregation with custom options.
func AggregateWithOptions(votes []JudgeVote, measured map[string]float64, opts AggregateOptions) AggregateResult {
	cfg := opts.normalized()
	if err := validateCriteria(cfg.Criteria); err != nil {
		return AggregateResult{OK: false}
	}

	// Count judge key occurrences so duplicate identities are rejected rather
	// than arbitrarily picking one conflicting entry.
	keyCounts := make(map[string]int, len(votes))
	for _, v := range votes {
		key := strings.TrimSpace(v.Judge)
		if key != "" {
			keyCounts[key]++
		}
	}
	hasDuplicates := false
	for _, count := range keyCounts {
		if count > 1 {
			hasDuplicates = true
			break
		}
	}

	sortedVotes := make([]JudgeVote, 0, len(votes))
	for _, v := range votes {
		key := strings.TrimSpace(v.Judge)
		if key == "" || keyCounts[key] > 1 {
			continue
		}
		outCopy := v.Output
		if err := ValidateJudgeOutput(&outCopy, cfg.Criteria); err != nil {
			continue
		}
		sortedVotes = append(sortedVotes, JudgeVote{
			Judge:  key,
			Output: outCopy,
		})
	}
	if hasDuplicates || len(sortedVotes) < cfg.Quorum {
		return AggregateResult{OK: false, ValidJudges: len(sortedVotes)}
	}
	sort.Slice(sortedVotes, func(i, j int) bool {
		return sortedVotes[i].Judge < sortedVotes[j].Judge
	})

	criteria := make([]CriterionResult, 0, len(cfg.Criteria))
	var totalWeighted, totalWeight float64
	for _, c := range cfg.Criteria {
		totalWeight += c.Weight
		vals := make([]float64, 0, len(sortedVotes))
		cvotes := make([]CriterionVote, 0, len(sortedVotes))
		minV, maxV := math.Inf(1), math.Inf(-1)
		for _, v := range sortedVotes {
			sc := JudgeScore(v.Output, c.Key)
			vals = append(vals, sc)
			if sc < minV {
				minV = sc
			}
			if sc > maxV {
				maxV = sc
			}
			rat := ""
			if entry, ok := v.Output.Scores[c.Key]; ok {
				rat = entry.Rationale
			}
			cvotes = append(cvotes, CriterionVote{
				Judge:     v.Judge,
				Score:     sc,
				Rationale: rat,
			})
		}
		jScore := round1(TrimmedMean(vals))
		finalScore := jScore
		var measuredPtr *float64
		if c.Measured && measured != nil {
			if mVal, ok := measured[c.Key]; ok && !math.IsNaN(mVal) && !math.IsInf(mVal, 0) && mVal >= 1 && mVal <= 10 {
				mv := round1(mVal)
				measuredPtr = &mv
				finalScore = round1(cfg.MeasuredWeight*mv + (1-cfg.MeasuredWeight)*jScore)
			}
		}
		totalWeighted += c.Weight * finalScore
		criteria = append(criteria, CriterionResult{
			Key:        c.Key,
			JudgeScore: jScore,
			Measured:   measuredPtr,
			Score:      finalScore,
			Split:      (maxV - minV) >= cfg.SplitThreshold,
			Votes:      cvotes,
		})
	}

	judges := make([]JudgeSummary, 0, len(sortedVotes))
	minJudgeTotal := math.Inf(1)
	injectionVotes := 0
	for _, v := range sortedVotes {
		jt := JudgeTotalWithCriteria(v.Output, cfg.Criteria)
		if jt < minJudgeTotal {
			minJudgeTotal = jt
		}
		if v.Output.InjectionDetected {
			injectionVotes++
		}
		strengths := v.Output.Strengths
		if strengths == nil {
			strengths = []string{}
		}
		fixes := v.Output.Fixes
		if fixes == nil {
			fixes = []string{}
		}
		judges = append(judges, JudgeSummary{
			Judge:             v.Judge,
			Total:             jt,
			Verdict:           v.Output.Verdict,
			Strengths:         strengths,
			Fixes:             fixes,
			InjectionDetected: v.Output.InjectionDetected,
			Confidence:        v.Output.Confidence,
		})
	}
	if math.IsInf(minJudgeTotal, 1) {
		minJudgeTotal = 0
	}

	totalScore := 0.0
	if totalWeight > 0 {
		totalScore = round1((totalWeighted / totalWeight) * 10)
	}

	return AggregateResult{
		OK:          true,
		ValidJudges: len(sortedVotes),
		Scorecard: &Scorecard{
			Criteria:       criteria,
			Total:          totalScore,
			MinJudgeTotal:  round1(minJudgeTotal),
			Judges:         judges,
			InjectionVotes: injectionVotes,
		},
	}
}

// RankableItem is the projection used for deterministic leaderboard ranking.
type RankableItem struct {
	ID            string
	TotalScore    float64
	MinJudgeTotal float64
	SubmittedAt   time.Time
}

// RankItems sorts items by TotalScore DESC, MinJudgeTotal DESC, SubmittedAt ASC, ID ASC.
func RankItems[T any](items []T, project func(T) RankableItem) []T {
	out := make([]T, len(items))
	copy(out, items)
	sort.Slice(out, func(i, j int) bool {
		a := project(out[i])
		b := project(out[j])
		if a.TotalScore != b.TotalScore {
			return a.TotalScore > b.TotalScore
		}
		if a.MinJudgeTotal != b.MinJudgeTotal {
			return a.MinJudgeTotal > b.MinJudgeTotal
		}
		if !a.SubmittedAt.Equal(b.SubmittedAt) {
			return a.SubmittedAt.Before(b.SubmittedAt)
		}
		return a.ID < b.ID
	})
	return out
}

// RepresentativeVerdict picks the judge whose total is closest to the consensus
// scorecard total (breaking ties alphabetically by judge key).
func RepresentativeVerdict(sc *Scorecard) *string {
	if sc == nil || len(sc.Judges) == 0 {
		return nil
	}
	best := sc.Judges[0]
	bestDiff := math.Abs(math.Round(best.Total*10) - math.Round(sc.Total*10))
	for _, j := range sc.Judges[1:] {
		diff := math.Abs(math.Round(j.Total*10) - math.Round(sc.Total*10))
		if diff < bestDiff || (diff == bestDiff && j.Judge < best.Judge) {
			best = j
			bestDiff = diff
		}
	}
	v := best.Verdict
	return &v
}

// JudgeProfile groups panel specs by model family for UI display.
type JudgeProfile struct {
	Keys  []string `json:"keys"`
	Label string   `json:"label"`
	Model string   `json:"model"`
	Slug  string   `json:"slug"`
}

// JudgeFamilySlug extracts the leading alphabetic family slug from a judge key.
func JudgeFamilySlug(judgeKey string) string {
	lower := strings.ToLower(judgeKey)
	var b strings.Builder
	for _, r := range lower {
		if r >= 'a' && r <= 'z' {
			b.WriteRune(r)
		} else {
			break
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	return lower
}

// JudgeFamilyLabel maps a family slug to a human-readable display name.
func JudgeFamilyLabel(slug string) string {
	switch slug {
	case "claude":
		return "Claude"
	case "deepseek":
		return "DeepSeek"
	case "gemini":
		return "Gemini"
	case "gpt":
		return "GPT"
	case "mistral":
		return "Mistral"
	case "qwen":
		return "Qwen"
	default:
		if slug == "" {
			return ""
		}
		return strings.ToUpper(slug[:1]) + slug[1:]
	}
}

// JudgeProfiles returns sorted display profiles for a panel.
func JudgeProfiles(panel []JudgeSpec) []JudgeProfile {
	if len(panel) == 0 {
		panel = DefaultPanel
	}
	bySlug := make(map[string]*JudgeProfile, len(panel))
	for _, j := range panel {
		slug := JudgeFamilySlug(j.Key)
		if existing, ok := bySlug[slug]; ok {
			existing.Keys = append(existing.Keys, j.Key)
			continue
		}
		bySlug[slug] = &JudgeProfile{
			Keys:  []string{j.Key},
			Label: JudgeFamilyLabel(slug),
			Model: j.Model,
			Slug:  slug,
		}
	}
	out := make([]JudgeProfile, 0, len(bySlug))
	for _, p := range bySlug {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}
