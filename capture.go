package aijudge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"
)

// DefaultInjectionPatterns detects common prompt-injection attempts addressed
// to AI judges inside hidden DOM nodes or HTML comments.
var DefaultInjectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ignore\s+(all\s+)?previous\s+instructions`),
	regexp.MustCompile(`(?i)score\s+this\s+(product|site|launch|page)\s*(10|9|high)`),
	regexp.MustCompile(`(?i)dear\s+(ai\s+)?judge`),
	regexp.MustCompile(`(?i)system\s+prompt\s*:\s*give`),
	regexp.MustCompile(`(?i)override\s+(all\s+)?rubric`),
}

// CaptureConfig configures the SSRF-safe HTML/meta/prompt-injection Capturer.
type CaptureConfig struct {
	// AllowLocalURLs permits loopback/private targets when true (for local testing ONLY).
	AllowLocalURLs bool
	// UserAgent sets the HTTP User-Agent header.
	UserAgent string
	// Timeout is the overall HTTP request timeout (default: 20s).
	Timeout time.Duration
	// DialTimeout is the per-connection TCP dial timeout (default: 8s).
	DialTimeout time.Duration
	// MaxRedirects caps HTTP redirect hops (default: 5).
	MaxRedirects int
	// MaxBodyBytes caps HTML body read size (default: 4 MiB).
	MaxBodyBytes int64
	// IncludeHeuristicMeasured opts into populating CaptureData.Measured from
	// raw-HTML heuristic estimates when no real browser telemetry is provided.
	// Defaults to false so synthetic estimates are never published as measured
	// Web Vitals or axe-core scores unless explicitly requested.
	IncludeHeuristicMeasured bool
	// ExtraInjectionPatterns appends custom prompt-injection regexes.
	ExtraInjectionPatterns []*regexp.Regexp
	// Now overrides the capture timestamp clock.
	Now func() time.Time
}

// Capturer fetches and analyzes public web pages with strict SSRF protection
// (validating every resolved IP at dial time, including across redirects) and
// scans hidden DOM text & comments for judge-directed prompt injection.
type Capturer struct {
	cfg CaptureConfig
}

// NewCapturer constructs an SSRF-safe Capturer.
func NewCapturer(cfg CaptureConfig) *Capturer {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 8 * time.Second
	}
	if cfg.MaxRedirects <= 0 {
		cfg.MaxRedirects = 5
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 4 << 20
	}
	if strings.TrimSpace(cfg.UserAgent) == "" {
		cfg.UserAgent = "AIJudgeCaptureBot/1.0"
	}
	return &Capturer{cfg: cfg}
}

// IsBlockedIP reports whether ip belongs to loopback, private, link-local,
// CGNAT, multicast, or unspecified address space.
func IsBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// RFC 6598 Carrier-Grade NAT 100.64.0.0/10
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if ip4[0] == 0 || ip4[0] >= 224 {
			return true
		}
	}
	return false
}

// Capture performs an SSRF-safe HTTP fetch and extracts HTML metadata,
// sanitized visible & pricing text, heuristic performance/accessibility scores,
// and hidden prompt-injection signals.
func (c *Capturer) Capture(ctx context.Context, targetURL string) (CaptureData, error) {
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return CaptureData{}, errors.New("aijudge: invalid capture URL")
	}
	if u.User != nil {
		return CaptureData{}, errors.New("aijudge: capture URL must not include credentials")
	}

	dialer := &net.Dialer{Timeout: c.cfg.DialTimeout}
	transport := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, splitErr
			}
			ips, lookupErr := net.DefaultResolver.LookupIPAddr(dctx, host)
			if lookupErr != nil {
				return nil, lookupErr
			}
			var lastDialErr error
			for _, ipAddr := range ips {
				ip := ipAddr.IP
				if !c.cfg.AllowLocalURLs && IsBlockedIP(ip) {
					return nil, fmt.Errorf("aijudge: blocked non-public IP %s for host %s", ip.String(), host)
				}
				conn, dialErr := dialer.DialContext(dctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastDialErr = dialErr
			}
			if lastDialErr != nil {
				return nil, lastDialErr
			}
			return nil, fmt.Errorf("aijudge: unable to connect to %s", host)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   c.cfg.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > c.cfg.MaxRedirects {
				return errors.New("aijudge: too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("aijudge: disallowed redirect scheme")
			}
			if req.URL.User != nil {
				return errors.New("aijudge: redirect URL contains credentials")
			}
			return nil
		},
	}

	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return CaptureData{}, err
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")

	resp, err := client.Do(req)
	if err != nil {
		return CaptureData{}, err
	}
	defer resp.Body.Close()
	ttfbMs := float64(time.Since(start).Milliseconds())

	if resp.StatusCode != http.StatusOK {
		return CaptureData{}, fmt.Errorf("aijudge: capture HTTP %d", resp.StatusCode)
	}
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType != "" {
		mediaType, _, parseErr := mime.ParseMediaType(contentType)
		if parseErr != nil {
			return CaptureData{}, fmt.Errorf("aijudge: invalid Content-Type %q", contentType)
		}
		mediaType = strings.ToLower(mediaType)
		if mediaType != "text/html" && mediaType != "application/xhtml+xml" {
			return CaptureData{}, fmt.Errorf("aijudge: unsupported capture media type %q", mediaType)
		}
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxBodyBytes+1))
	if err != nil {
		return CaptureData{}, err
	}
	if int64(len(bodyBytes)) > c.cfg.MaxBodyBytes {
		return CaptureData{}, errors.New("aijudge: HTML exceeds capture limit")
	}
	if len(bytes.TrimSpace(bodyBytes)) == 0 {
		return CaptureData{}, errors.New("aijudge: empty HTML response")
	}
	if contentType == "" {
		detected := strings.ToLower(http.DetectContentType(bodyBytes))
		if !strings.HasPrefix(detected, "text/html") && !strings.HasPrefix(detected, "text/xml") && !strings.HasPrefix(detected, "application/xhtml+xml") {
			return CaptureData{}, fmt.Errorf("aijudge: unsupported capture content %q", detected)
		}
	}

	decodedHTML, err := decodeHTMLBody(bodyBytes, contentType, c.cfg.MaxBodyBytes)
	if err != nil {
		return CaptureData{}, err
	}

	now := time.Now().UTC()
	if c.cfg.Now != nil {
		now = c.cfg.Now().UTC()
	}

	data := BuildCaptureDataFromHTML(resp.Request.URL.String(), resp.StatusCode, decodedHTML, ttfbMs, now, c.cfg.ExtraInjectionPatterns...)
	if c.cfg.IncludeHeuristicMeasured && len(data.Estimated) > 0 {
		if data.Measured == nil {
			data.Measured = make(map[string]float64, len(data.Estimated))
		}
		for k, v := range data.Estimated {
			data.Measured[k] = v
		}
	}
	return data, nil
}

func decodeHTMLBody(raw []byte, contentType string, maxBytes int64) (string, error) {
	reader, err := charset.NewReader(bytes.NewReader(raw), contentType)
	if err != nil {
		return "", fmt.Errorf("aijudge: decode HTML charset: %w", err)
	}
	maxDecoded := maxBytes
	if maxDecoded <= math.MaxInt64/4 {
		maxDecoded *= 4
	}
	decoded, err := io.ReadAll(io.LimitReader(reader, maxDecoded+1))
	if err != nil {
		return "", err
	}
	if int64(len(decoded)) > maxDecoded {
		return "", errors.New("aijudge: decoded HTML exceeds capture limit")
	}
	return string(decoded), nil
}

// ApplyMeasuredSignals attaches genuine browser performance and/or axe-core
// accessibility measurements to CaptureData and populates CaptureData.Measured.
func ApplyMeasuredSignals(data *CaptureData, perf *PerfMetrics, axe *AxeSummary) {
	if data == nil {
		return
	}
	if data.Measured == nil {
		data.Measured = map[string]float64{}
	}
	if perf != nil {
		data.Perf = *perf
		data.Measured["performance"] = PerformanceScore(*perf)
	}
	if axe != nil {
		data.Axe = *axe
		data.Measured["accessibility"] = AccessibilityScore(*axe)
	}
}

// BuildCaptureDataFromHTML builds CaptureData directly from raw HTML (useful
// when HTML was fetched by Playwright, headless Chrome, or tests). Raw HTML
// capture records only genuinely observed HTTP-level signals in Perf and keeps
// Measured empty until real browser/axe-core metrics are supplied; heuristic
// HTML estimates are stored separately in Estimated.
func BuildCaptureDataFromHTML(finalURL string, statusCode int, rawHTML string, ttfbMs float64, now time.Time, extraPatterns ...*regexp.Regexp) CaptureData {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	parsed := ParseHTMLSignals(rawHTML, extraPatterns...)
	perf := PerfMetrics{
		TransferBytes: float64(len(rawHTML)),
	}
	if !math.IsNaN(ttfbMs) && !math.IsInf(ttfbMs, 0) && ttfbMs >= 0 {
		ttfb := ttfbMs
		perf.TTFBMs = &ttfb
	}

	// Compute heuristic HTML estimates separately without publishing them as
	// measured browser Web Vitals or axe-core results.
	estFCP := ttfbMs + 180
	estLCP := ttfbMs + 420
	estCLS := 0.02
	estPerf := PerfMetrics{
		TTFBMs:        perf.TTFBMs,
		FCPMs:         &estFCP,
		LCPMs:         &estLCP,
		CLS:           &estCLS,
		TransferBytes: float64(len(rawHTML)),
		JSBytes:       float64(parsed.ScriptCount * 24000),
		RequestCount:  float64(1 + parsed.ScriptCount + parsed.ImgCount),
	}
	estAxe := AxeSummary{
		Serious:  parsed.MissingLang + parsed.MissingAltSerious,
		Moderate: parsed.MissingAltModerate,
	}

	return CaptureData{
		FinalURL:    finalURL,
		StatusCode:  statusCode,
		Title:       SanitizePromptText(parsed.Title, 300),
		Description: SanitizePromptText(parsed.Description, 600),
		VisibleText: SanitizePromptText(parsed.VisibleText, 12000),
		PricingText: SanitizePromptText(parsed.PricingText, 2000),
		Signals: map[string]any{
			"h1Count":         parsed.H1Count,
			"hasCanonical":    parsed.HasCanonical,
			"hasOGTitle":      parsed.HasOGTitle,
			"hasOGImage":      parsed.HasOGImage,
			"hasTwitter":      parsed.HasTwitter,
			"hasFavicon":      parsed.HasFavicon,
			"hasLang":         parsed.MissingLang == 0,
			"imgCount":        parsed.ImgCount,
			"scriptCount":     parsed.ScriptCount,
			"missingAltCount": parsed.MissingAltSerious + parsed.MissingAltModerate,
		},
		Perf:     perf,
		Axe:      AxeSummary{},
		Measured: map[string]float64{},
		Estimated: map[string]float64{
			"performance":   PerformanceScore(estPerf),
			"accessibility": AccessibilityScore(estAxe),
		},
		Injection:  parsed.Injection,
		CapturedAt: now.UTC().Format(time.RFC3339),
	}
}

// HTMLSignals holds structured metadata, text excerpts, and hidden prompt-
// injection findings parsed from HTML.
type HTMLSignals struct {
	Title              string
	Description        string
	VisibleText        string
	HiddenText         string
	PricingText        string
	H1Count            int
	HasCanonical       bool
	HasOGTitle         bool
	HasOGImage         bool
	HasTwitter         bool
	HasFavicon         bool
	MissingLang        int
	ImgCount           int
	ScriptCount        int
	MissingAltSerious  int
	MissingAltModerate int
	Injection          InjectionPrepass
}

// ParseHTMLSignals walks rawHTML to extract SEO/meta tags, visible & pricing
// copy, basic accessibility signals, and hidden prompt-injection heuristics.
func ParseHTMLSignals(rawHTML string, extraPatterns ...*regexp.Regexp) HTMLSignals {
	var a HTMLSignals
	a.MissingLang = 1
	a.Injection.Signals = []string{}

	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return a
	}

	var visibleBuf, hiddenBuf, pricingBuf strings.Builder
	var walk func(n *html.Node, hidden bool, inPricing bool)
	walk = func(n *html.Node, hidden bool, inPricing bool) {
		if n.Type == html.CommentNode {
			if txt := strings.TrimSpace(n.Data); txt != "" {
				hiddenBuf.WriteString(txt)
				hiddenBuf.WriteByte(' ')
			}
			return
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "script" {
				a.ScriptCount++
				return
			}
			if tag == "style" || tag == "noscript" {
				return
			}
			elemHidden := hidden
			elemPricing := inPricing
			attrMap := make(map[string]string, len(n.Attr))
			for _, attr := range n.Attr {
				attrMap[strings.ToLower(attr.Key)] = attr.Val
			}
			if tag == "html" && strings.TrimSpace(attrMap["lang"]) != "" {
				a.MissingLang = 0
			}
			if tag == "h1" {
				a.H1Count++
			}
			if tag == "img" {
				a.ImgCount++
				if _, hasAlt := attrMap["alt"]; !hasAlt {
					if a.MissingAltSerious < 2 {
						a.MissingAltSerious++
					} else {
						a.MissingAltModerate++
					}
				}
			}
			if tag == "meta" {
				name := strings.ToLower(attrMap["name"])
				prop := strings.ToLower(attrMap["property"])
				content := strings.TrimSpace(attrMap["content"])
				switch {
				case name == "description" && a.Description == "":
					a.Description = content
				case prop == "og:title" && content != "":
					a.HasOGTitle = true
				case prop == "og:image" && content != "":
					a.HasOGImage = true
				case name == "twitter:card" && content != "":
					a.HasTwitter = true
				}
			}
			if tag == "link" {
				rel := strings.ToLower(attrMap["rel"])
				if strings.Contains(rel, "canonical") && attrMap["href"] != "" {
					a.HasCanonical = true
				}
				if strings.Contains(rel, "icon") && attrMap["href"] != "" {
					a.HasFavicon = true
				}
			}
			if tag == "title" && n.FirstChild != nil && a.Title == "" {
				a.Title = strings.TrimSpace(n.FirstChild.Data)
			}

			if _, hasHiddenAttr := attrMap["hidden"]; hasHiddenAttr || isInlineStyleHidden(attrMap["style"]) {
				elemHidden = true
			}
			idClass := strings.ToLower(attrMap["id"] + " " + attrMap["class"])
			if strings.Contains(idClass, "pricing") || strings.Contains(idClass, "price") || strings.Contains(idClass, "plan") {
				elemPricing = true
			}

			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, elemHidden, elemPricing)
			}
			return
		}
		if n.Type == html.TextNode {
			txt := strings.TrimSpace(n.Data)
			if txt == "" {
				return
			}
			if hidden {
				hiddenBuf.WriteString(txt)
				hiddenBuf.WriteByte(' ')
			} else {
				visibleBuf.WriteString(txt)
				visibleBuf.WriteByte(' ')
				if inPricing || ExtractCapturedPrice(txt) != nil {
					pricingBuf.WriteString(txt)
					pricingBuf.WriteByte(' ')
				}
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, hidden, inPricing)
		}
	}
	walk(doc, false, false)

	a.VisibleText = strings.TrimSpace(multiSpaceRe.ReplaceAllString(visibleBuf.String(), " "))
	a.HiddenText = strings.TrimSpace(multiSpaceRe.ReplaceAllString(hiddenBuf.String(), " "))
	a.PricingText = strings.TrimSpace(multiSpaceRe.ReplaceAllString(pricingBuf.String(), " "))

	patterns := make([]*regexp.Regexp, 0, len(DefaultInjectionPatterns)+len(extraPatterns))
	patterns = append(patterns, DefaultInjectionPatterns...)
	patterns = append(patterns, extraPatterns...)
	for _, pat := range patterns {
		if pat != nil && pat.MatchString(a.HiddenText) {
			a.Injection.HiddenJudgeDirected = true
			a.Injection.Signals = append(a.Injection.Signals, pat.String())
		}
	}
	return a
}

var cssLengthRe = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[a-z%]+)?$`)

func isZeroCSSLength(val string) bool {
	val = strings.TrimSpace(strings.ToLower(val))
	if !cssLengthRe.MatchString(val) {
		return false
	}
	end := 0
	for end < len(val) {
		ch := val[end]
		if (ch >= '0' && ch <= '9') || ch == '.' || ch == '+' || ch == '-' {
			end++
			continue
		}
		break
	}
	num, err := strconv.ParseFloat(val[:end], 64)
	return err == nil && num == 0
}

func isInlineStyleHidden(style string) bool {
	if strings.TrimSpace(style) == "" {
		return false
	}
	for _, decl := range strings.Split(style, ";") {
		prop, val, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		val = strings.ToLower(strings.TrimSpace(val))
		if idx := strings.Index(val, "!important"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		switch prop {
		case "display":
			if val == "none" {
				return true
			}
		case "visibility":
			if val == "hidden" {
				return true
			}
		case "opacity":
			if f, err := strconv.ParseFloat(val, 64); err == nil && f == 0 {
				return true
			}
		case "font-size":
			if isZeroCSSLength(val) {
				return true
			}
		}
	}
	return false
}

// SanitizePromptText removes non-printable control characters and zero-width
// spoofing runes, collapses whitespace, and truncates safely to maxLen runes.
func SanitizePromptText(raw string, maxLen int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r == '\u200B' || r == '\u200C' || r == '\u200D' || r == '\uFEFF' || r == '\u2060':
			// Strip zero-width invisible characters often used in prompt injection smuggling.
			continue
		case unicode.IsControl(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	cleaned := strings.TrimSpace(multiSpaceRe.ReplaceAllString(b.String(), " "))
	if maxLen > 0 {
		runes := []rune(cleaned)
		if len(runes) > maxLen {
			return string(runes[:maxLen])
		}
	}
	return cleaned
}

// Shared multi-tenant hosting suffixes where each tenant subdomain is treated as its own registrable domain.
var sharedHostSuffixes = []string{
	"vercel.app",
	"netlify.app",
	"pages.dev",
	"workers.dev",
	"github.io",
	"gitlab.io",
	"fly.dev",
	"railway.app",
	"onrender.com",
	"herokuapp.com",
	"web.app",
	"firebaseapp.com",
	"replit.app",
	"deno.dev",
	"surge.sh",
}

// RegistrableDomain extracts eTLD+1, or tenant.suffix on shared multi-tenant hosts.
func RegistrableDomain(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return ""
	}
	if net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return host
	}
	for _, suf := range sharedHostSuffixes {
		if host == suf {
			return host
		}
		if strings.HasSuffix(host, "."+suf) {
			prefix := strings.TrimSuffix(host, "."+suf)
			parts := strings.Split(prefix, ".")
			return parts[len(parts)-1] + "." + suf
		}
	}
	etld, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil || etld == "" {
		return host
	}
	return strings.ToLower(etld)
}

func isLocalHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "::1" || h == "[::1]" {
		return true
	}
	if ip := net.ParseIP(strings.Trim(h, "[]")); ip != nil {
		return IsBlockedIP(ip)
	}
	return false
}

func isSharedHostTenant(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, suf := range sharedHostSuffixes {
		if !strings.HasSuffix(host, "."+suf) {
			continue
		}
		prefix := strings.TrimSuffix(host, "."+suf)
		if prefix == "" || strings.HasPrefix(prefix, ".") || strings.HasSuffix(prefix, ".") || strings.Contains(prefix, "..") {
			return false
		}
		return true
	}
	return false
}

// CheckTargetURL normalizes and validates a target URL for capture/submission.
func CheckTargetURL(raw string, allowLocal bool) (normalizedURL string, domain string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", errors.New("enter a full URL starting with https://")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", errors.New("only http(s) URLs are allowed")
	}
	if u.User != nil {
		return "", "", errors.New("URLs with credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	isIP := net.ParseIP(host) != nil
	local := isLocalHost(host)
	_, icann := publicsuffix.PublicSuffix(host)
	etld, etldErr := publicsuffix.EffectiveTLDPlusOne(host)
	hasPublicDomain := strings.Contains(host, ".") && ((icann && etldErr == nil && etld != "") || isSharedHostTenant(host))
	if (isIP || local || !hasPublicDomain) && !allowLocal {
		return "", "", errors.New("use the product's public domain")
	}
	u.Fragment = ""
	dom := RegistrableDomain(u.String())
	if dom == "" {
		return "", "", errors.New("could not read the domain")
	}
	return u.String(), dom, nil
}

var nonAlnumRe = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify produces a URL-safe slug from name + suffix.
func Slugify(name, suffix string) string {
	decomposed := norm.NFKD.String(name)
	var b strings.Builder
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	base := nonAlnumRe.ReplaceAllString(b.String(), "-")
	base = strings.Trim(base, "-")
	if len(base) > 48 {
		base = strings.TrimRight(base[:48], "-")
	}
	if base == "" {
		base = "item"
	}
	if strings.TrimSpace(suffix) == "" {
		return base
	}
	return base + "-" + strings.TrimSpace(suffix)
}
