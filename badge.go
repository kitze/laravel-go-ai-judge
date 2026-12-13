package aijudge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strings"

	"go.laravel.com/web"
)

// DefaultBadgeCacheControl is the default Cache-Control header for SVG badges.
const DefaultBadgeCacheControl = "public, max-age=60, s-maxage=60"

// BadgeOptions configures the 200x54 embeddable SVG score badge renderer.
type BadgeOptions struct {
	Brand        string
	Rank         *int
	Removed      bool
	Theme        string // "dark" (default) or "light"
	Total        *float64
	RemovedLabel string // default: "Removed by maker"
	PendingLabel string // default: "Judging"
	RankSuffix   string // default: "of the day"
}

func isValidXML10Char(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// EscapeXML normalizes invalid UTF-8, removes prohibited XML 1.0 control
// characters, and escapes special XML metacharacters so arbitrary brand names
// or labels always produce well-formed SVG markup.
func EscapeXML(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !isValidXML10Char(r) {
			continue
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// RenderBadgeSVG renders a 200x54 embeddable SVG score badge with XML escaping,
// dark/light themes, top-3 podium stripes, and judging/removed/ranked states.
func RenderBadgeSVG(opts BadgeOptions) string {
	type palette struct {
		bg, border, ink, muted, rank, rank2, rank3, score string
	}
	pal := palette{
		bg: "#0E0F13", border: "#2A2D3A", ink: "#ECEDEF", muted: "#8A8F9C",
		rank: "#F5B83D", rank2: "#C9CED6", rank3: "#D08C5B", score: "#ECEDEF",
	}
	if strings.EqualFold(strings.TrimSpace(opts.Theme), "light") {
		pal = palette{
			bg: "#F7F7F5", border: "#D9DAD5", ink: "#14151A", muted: "#5C5F66",
			rank: "#8A5A0B", rank2: "#6B7280", rank3: "#9A5A2E", score: "#14151A",
		}
	}

	brand := strings.TrimSpace(opts.Brand)
	if brand == "" {
		brand = "AI Judge"
	}
	removedLabel := strings.TrimSpace(opts.RemovedLabel)
	if removedLabel == "" {
		removedLabel = "Removed by maker"
	}
	pendingLabel := strings.TrimSpace(opts.PendingLabel)
	if pendingLabel == "" {
		pendingLabel = "Judging"
	}
	rankSuffix := strings.TrimSpace(opts.RankSuffix)
	if rankSuffix == "" {
		rankSuffix = "of the day"
	}

	safeBrand := EscapeXML(brand)
	safeRemovedLabel := EscapeXML(removedLabel)
	safeRankSuffix := EscapeXML(rankSuffix)

	scoreStr := pendingLabel
	if opts.Total != nil && !math.IsNaN(*opts.Total) && !math.IsInf(*opts.Total, 0) {
		scoreStr = fmt.Sprintf("%d/100", int(math.Round(*opts.Total)))
	}
	safeScoreStr := EscapeXML(scoreStr)

	var label string
	switch {
	case opts.Removed:
		label = fmt.Sprintf("%s %s", brand, removedLabel)
	case opts.Rank == nil:
		label = fmt.Sprintf("%s %s", brand, scoreStr)
	default:
		label = fmt.Sprintf("%s %s #%d %s", brand, scoreStr, *opts.Rank, rankSuffix)
	}
	safeLabel := EscapeXML(label)

	var stripe string
	if !opts.Removed && opts.Rank != nil && *opts.Rank >= 1 && *opts.Rank <= 3 {
		col := pal.rank3
		if *opts.Rank == 1 {
			col = pal.rank
		} else if *opts.Rank == 2 {
			col = pal.rank2
		}
		stripe = fmt.Sprintf(`<rect x="0" y="0" width="5" height="54" rx="2.5" fill="%s"/>`, col)
	}

	markOpacity := "1"
	if opts.Removed {
		markOpacity = "0.45"
	}
	mark := fmt.Sprintf(`
  <g transform="translate(10,9) scale(0.035)" opacity="%s">
    <g transform="translate(0,0) scale(1.0) rotate(-8 512 560)">
      <rect x="460.0" y="560" width="104" height="290" rx="52.0" fill="#ECEDEF"/>
      <rect x="302" y="150" width="420" height="490" rx="76" fill="#F5B83D"/>
      <path d="M398 410 L486 496 L640 322" fill="none" stroke="#0E0F13" stroke-width="70"
        stroke-linecap="round" stroke-linejoin="round"/>
    </g>
  </g>`, markOpacity)

	var scoreLine string
	switch {
	case opts.Removed:
		scoreLine = fmt.Sprintf(`<text x="50" y="25" font-family="Space Grotesk,Inter,sans-serif" font-weight="700" font-size="14.5" fill="%s">%s</text>
  <text x="50" y="42" font-family="Inter,sans-serif" font-weight="600" font-size="12" fill="%s">%s</text>`, pal.ink, safeBrand, pal.muted, safeRemovedLabel)
	case opts.Rank == nil:
		scoreLine = fmt.Sprintf(`<text x="50" y="33" font-family="Space Grotesk,Inter,sans-serif" font-weight="700" font-size="15.5" fill="%s">%s <tspan font-family="JetBrains Mono,monospace" font-size="14">%s</tspan></text>`, pal.score, safeBrand, safeScoreStr)
	default:
		rankColor := pal.muted
		if *opts.Rank <= 3 {
			rankColor = pal.rank
		}
		scoreLine = fmt.Sprintf(`<text x="50" y="25" font-family="Space Grotesk,Inter,sans-serif" font-weight="700" font-size="14.5" fill="%s">%s <tspan font-family="JetBrains Mono,monospace" font-size="13">%s</tspan></text>
  <text x="50" y="42" font-family="Inter,sans-serif" font-weight="600" font-size="12" fill="%s">#%d %s</text>`, pal.ink, safeBrand, safeScoreStr, rankColor, *opts.Rank, safeRankSuffix)
	}

	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="200" height="54" viewBox="0 0 200 54" role="img" aria-label="%s"><rect x=".5" y=".5" width="199" height="53" rx="10" fill="%s" stroke="%s"/>%s%s%s</svg>`,
		safeLabel, pal.bg, pal.border, stripe, mark, scoreLine)
}

// BadgeETag computes a strong quoted SHA-256 ETag for an SVG document.
func BadgeETag(svg string) string {
	sum := sha256.Sum256([]byte(svg))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func etagMatches(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "" {
		return false
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		cand := strings.TrimSpace(part)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == "*" || cand == etag {
			return true
		}
	}
	return false
}

// WriteBadgeSVG writes a rendered SVG badge with Content-Type, ETag,
// Cache-Control, X-Content-Type-Options, and X-Robots-Tag headers, returning
// 304 Not Modified when If-None-Match matches the badge ETag.
func WriteBadgeSVG(w http.ResponseWriter, r *http.Request, opts BadgeOptions, cacheControl string) {
	if strings.TrimSpace(cacheControl) == "" {
		cacheControl = DefaultBadgeCacheControl
	}
	svg := RenderBadgeSVG(opts)
	etag := BadgeETag(svg)

	h := w.Header()
	h.Set("Content-Type", "image/svg+xml; charset=utf-8")
	h.Set("ETag", etag)
	h.Set("Cache-Control", cacheControl)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Robots-Tag", "noindex")

	if r != nil && etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r == nil || r.Method != http.MethodHead {
		_, _ = w.Write([]byte(svg))
	}
}

// BadgeLookupFn resolves BadgeOptions for a badge slug (without ".svg").
// Returning found=false produces a 404 response.
type BadgeLookupFn func(ctx context.Context, slug string, theme string) (opts BadgeOptions, found bool, err error)

// BadgeHTTPHandler serves GET/HEAD requests for "<slug>.svg" badges with ETag
// and Cache-Control support.
func BadgeHTTPHandler(lookup BadgeLookupFn, cacheControl string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || lookup == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rawSlug := strings.TrimSpace(r.PathValue("slug"))
		if rawSlug == "" {
			idx := strings.LastIndexByte(r.URL.Path, '/')
			if idx >= 0 {
				rawSlug = r.URL.Path[idx+1:]
			}
		}
		if !strings.HasSuffix(rawSlug, ".svg") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		slug := strings.TrimSuffix(rawSlug, ".svg")
		if slug == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		theme := "dark"
		if strings.EqualFold(r.URL.Query().Get("theme"), "light") {
			theme = "light"
		}
		opts, found, err := lookup(r.Context(), slug, theme)
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if opts.Theme == "" {
			opts.Theme = theme
		}
		WriteBadgeSVG(w, r, opts, cacheControl)
	})
}

// LaravelBadgeHandler builds a go.laravel.com web.Handler for GET /badge/{slug}.
func LaravelBadgeHandler(lookup BadgeLookupFn, cacheControl string) web.Handler {
	if strings.TrimSpace(cacheControl) == "" {
		cacheControl = DefaultBadgeCacheControl
	}
	return func(r *web.Request) *web.Response {
		if lookup == nil {
			return web.NoContent().WithStatus(http.StatusNotFound)
		}
		rawSlug := strings.TrimSpace(r.PathValue("slug"))
		if !strings.HasSuffix(rawSlug, ".svg") {
			return web.NoContent().WithStatus(http.StatusNotFound)
		}
		slug := strings.TrimSuffix(rawSlug, ".svg")
		if slug == "" {
			return web.NoContent().WithStatus(http.StatusNotFound)
		}
		theme := "dark"
		if strings.EqualFold(r.URL.Query().Get("theme"), "light") {
			theme = "light"
		}
		opts, found, err := lookup(r.Context(), slug, theme)
		if err != nil {
			return &web.Response{
				Status: http.StatusServiceUnavailable,
				Header: http.Header{"Cache-Control": []string{"no-store"}},
			}
		}
		if !found {
			return web.NoContent().WithStatus(http.StatusNotFound)
		}
		if opts.Theme == "" {
			opts.Theme = theme
		}
		svg := RenderBadgeSVG(opts)
		etag := BadgeETag(svg)
		headers := make(http.Header, 5)
		headers.Set("Content-Type", "image/svg+xml; charset=utf-8")
		headers.Set("ETag", etag)
		headers.Set("Cache-Control", cacheControl)
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Robots-Tag", "noindex")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			return &web.Response{
				Status: http.StatusNotModified,
				Header: headers,
			}
		}
		return &web.Response{
			Status: http.StatusOK,
			Header: headers,
			Body:   []byte(svg),
		}
	}
}
