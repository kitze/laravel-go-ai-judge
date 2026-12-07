package aijudge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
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
			if len(via) >= c.cfg.MaxRedirects {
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

	if resp.StatusCode >= 400 {
		return CaptureData{}, fmt.Errorf("aijudge: capture HTTP %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxBodyBytes))
	if err != nil {
		return CaptureData{}, err
	}

	now := time.Now().UTC()
	if c.cfg.Now != nil {
		now = c.cfg.Now().UTC()
	}

	return BuildCaptureDataFromHTML(resp.Request.URL.String(), resp.StatusCode, string(bodyBytes), ttfbMs, now, c.cfg.ExtraInjectionPatterns...), nil
}

// BuildCaptureDataFromHTML builds CaptureData directly from raw HTML (useful
// when HTML was fetched by Playwright, headless Chrome, or tests).
func BuildCaptureDataFromHTML(finalURL string, statusCode int, rawHTML string, ttfbMs float64, now time.Time, extraPatterns ...*regexp.Regexp) CaptureData {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	parsed := ParseHTMLSignals(rawHTML, extraPatterns...)
	fcpMs := ttfbMs + 180
	lcpMs := ttfbMs + 420
	cls := 0.02
	perf := PerfMetrics{
		TTFBMs:        &ttfbMs,
		FCPMs:         &fcpMs,
		LCPMs:         &lcpMs,
		CLS:           &cls,
		TransferBytes: float64(len(rawHTML)),
		JSBytes:       float64(parsed.ScriptCount * 24000),
		RequestCount:  float64(1 + parsed.ScriptCount + parsed.ImgCount),
	}
	axe := AxeSummary{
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
			"h1Count":      parsed.H1Count,
			"hasCanonical": parsed.HasCanonical,
			"hasOGTitle":   parsed.HasOGTitle,
			"hasOGImage":   parsed.HasOGImage,
			"hasTwitter":   parsed.HasTwitter,
			"hasFavicon":   parsed.HasFavicon,
			"hasLang":      parsed.MissingLang == 0,
			"imgCount":     parsed.ImgCount,
		},
		Perf: perf,
		Axe:  axe,
		Measured: map[string]float64{
			"performance":   PerformanceScore(perf),
			"accessibility": AccessibilityScore(axe),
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

			styleCompact := strings.ReplaceAll(strings.ToLower(attrMap["style"]), " ", "")
			if _, hasHiddenAttr := attrMap["hidden"]; hasHiddenAttr ||
				strings.Contains(styleCompact, "display:none") ||
				strings.Contains(styleCompact, "visibility:hidden") ||
				strings.Contains(styleCompact, "opacity:0;") ||
				strings.HasSuffix(styleCompact, "opacity:0") ||
				strings.Contains(styleCompact, "font-size:0") {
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
				if inPricing || priceRe.MatchString(txt) {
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
	host := strings.ToLower(u.Hostname())
	isIP := net.ParseIP(host) != nil
	local := isLocalHost(host)
	_, icann := publicsuffix.PublicSuffix(host)
	hasPublicDomain := strings.Contains(host, ".") && (icann || RegistrableDomain(u.String()) != host)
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
