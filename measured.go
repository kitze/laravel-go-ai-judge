package aijudge

import (
	"regexp"
	"strings"
)

const oneMB = 1024.0 * 1024.0

// Band maps value linearly onto [1, 10]: value <= good yields 10, value >= bad yields 1.
func Band(value, good, bad float64) float64 {
	if value <= good {
		return 10
	}
	if value >= bad {
		return 1
	}
	return 10 - (9*(value-good))/(bad-good)
}

// PerformanceScore computes a 1..10 measured performance score from Web Vitals
// and transfer weight signals.
func PerformanceScore(m PerfMetrics) float64 {
	lcp := 6000.0
	if m.LCPMs != nil {
		lcp = *m.LCPMs
	}
	fcp := 4000.0
	if m.FCPMs != nil {
		fcp = *m.FCPMs
	}
	cls := 0.5
	if m.CLS != nil {
		cls = *m.CLS
	}
	ttfb := 2000.0
	if m.TTFBMs != nil {
		ttfb = *m.TTFBMs
	}
	score := Band(lcp, 2500, 6000)*0.35 +
		Band(fcp, 1800, 4000)*0.15 +
		Band(cls, 0.1, 0.5)*0.15 +
		Band(ttfb, 800, 2000)*0.10 +
		Band(m.TransferBytes, 1*oneMB, 6*oneMB)*0.10 +
		Band(m.JSBytes, 0.3*oneMB, 2*oneMB)*0.10 +
		Band(m.RequestCount, 40, 200)*0.05
	return round1(score)
}

// AccessibilityScore computes a 1..10 measured accessibility score from
// axe-core violation counts weighted by severity impact.
func AccessibilityScore(a AxeSummary) float64 {
	penalty := float64(a.Critical)*3 + float64(a.Serious)*1.5 + float64(a.Moderate)*0.5 + float64(a.Minor)*0.1
	score := 10 - penalty
	if score < 1 {
		score = 1
	}
	return round1(score)
}

// CapturedPrice represents a currency amount extracted from visible pricing copy.
type CapturedPrice struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

var (
	priceRe      = regexp.MustCompile(`([$£€])\s?(\d{1,3}(?:,\d{3})+|\d+)(?:[.,](\d{1,2}))?(?:\D|$)`)
	multiSpaceRe = regexp.MustCompile(`\s+`)
)

// ExtractCapturedPrice parses the first explicit USD/GBP/EUR currency price in text.
func ExtractCapturedPrice(text string) *CapturedPrice {
	m := priceRe.FindStringSubmatch(text)
	if len(m) < 3 {
		return nil
	}
	var cur string
	switch m[1] {
	case "$":
		cur = "USD"
	case "£":
		cur = "GBP"
	case "€":
		cur = "EUR"
	default:
		return nil
	}
	whole := strings.ReplaceAll(m[2], ",", "")
	amount := whole
	if len(m) >= 4 && m[3] != "" {
		amount = whole + "." + m[3]
	}
	return &CapturedPrice{Amount: amount, Currency: cur}
}

// PricingExcerpt normalizes whitespace and truncates pricing text cleanly at a word boundary.
func PricingExcerpt(text string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 400
	}
	collapsed := strings.TrimSpace(multiSpaceRe.ReplaceAllString(text, " "))
	if len(collapsed) <= maxLen {
		return collapsed
	}
	cut := collapsed[:maxLen-1]
	if lastSpace := strings.LastIndex(cut, " "); lastSpace > maxLen/2 {
		cut = cut[:lastSpace]
	}
	return strings.TrimRight(cut, " ") + "…"
}
