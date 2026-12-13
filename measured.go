package aijudge

import (
	"regexp"
	"strings"
	"unicode/utf8"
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
	priceTokenRe    = regexp.MustCompile(`([$£€])\s?(\d+(?:[.,]\d+)*)`)
	pureDigitsRe    = regexp.MustCompile(`^\d+$`)
	usGroupedDecRe  = regexp.MustCompile(`^\d{1,3}(?:,\d{3})+\.\d{1,2}$`)
	euGroupedDecRe  = regexp.MustCompile(`^\d{1,3}(?:\.\d{3})+,\d{1,2}$`)
	usGroupedIntRe  = regexp.MustCompile(`^\d{1,3}(?:,\d{3})+$`)
	euGroupedIntRe  = regexp.MustCompile(`^\d{1,3}(?:\.\d{3})+$`)
	plainDotDecRe   = regexp.MustCompile(`^\d+\.\d{1,2}$`)
	plainCommaDecRe = regexp.MustCompile(`^\d+,\d{1,2}$`)
	multiSpaceRe    = regexp.MustCompile(`\s+`)
)

func normalizePriceNumber(num, currency string) (string, bool) {
	if pureDigitsRe.MatchString(num) {
		return num, true
	}
	hasDot := strings.Contains(num, ".")
	hasComma := strings.Contains(num, ",")
	switch {
	case hasDot && hasComma:
		if strings.LastIndexByte(num, '.') > strings.LastIndexByte(num, ',') {
			if !usGroupedDecRe.MatchString(num) {
				return "", false
			}
			return strings.ReplaceAll(num, ",", ""), true
		}
		if !euGroupedDecRe.MatchString(num) {
			return "", false
		}
		cleaned := strings.ReplaceAll(num, ".", "")
		return strings.Replace(cleaned, ",", ".", 1), true
	case hasDot:
		if plainDotDecRe.MatchString(num) {
			return num, true
		}
		// Multiple dot groups (e.g. 1.299.000) or single EUR thousands group (e.g. €1.299).
		if strings.Count(num, ".") > 1 || currency == "EUR" {
			if euGroupedIntRe.MatchString(num) {
				return strings.ReplaceAll(num, ".", ""), true
			}
		}
		return "", false
	case hasComma:
		if plainCommaDecRe.MatchString(num) {
			return strings.Replace(num, ",", ".", 1), true
		}
		if usGroupedIntRe.MatchString(num) {
			return strings.ReplaceAll(num, ",", ""), true
		}
		return "", false
	default:
		return "", false
	}
}

// ExtractCapturedPrice parses the first explicit USD/GBP/EUR currency price in text.
func ExtractCapturedPrice(text string) *CapturedPrice {
	matches := priceTokenRe.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if len(m) < 3 {
			continue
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
			continue
		}
		amount, ok := normalizePriceNumber(m[2], cur)
		if !ok {
			continue
		}
		return &CapturedPrice{Amount: amount, Currency: cur}
	}
	return nil
}

// PricingExcerpt normalizes whitespace and truncates pricing text cleanly at a
// rune and word boundary without splitting multibyte UTF-8 characters.
func PricingExcerpt(text string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 400
	}
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "")
	}
	collapsed := strings.TrimSpace(multiSpaceRe.ReplaceAllString(text, " "))
	runes := []rune(collapsed)
	if len(runes) <= maxLen {
		return collapsed
	}
	if maxLen == 1 {
		return "…"
	}
	cut := string(runes[:maxLen-1])
	if lastSpace := strings.LastIndex(cut, " "); lastSpace > 0 && utf8.RuneCountInString(cut[:lastSpace]) > maxLen/2 {
		cut = cut[:lastSpace]
	}
	return strings.TrimRight(cut, " ") + "…"
}
