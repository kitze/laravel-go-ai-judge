# laravel-go-ai-judge

[![Go Reference](https://pkg.go.dev/badge/github.com/kitze/laravel-go-ai-judge.svg)](https://pkg.go.dev/github.com/kitze/laravel-go-ai-judge)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Multi-model AI rubric evaluator for Go and [Laravel for Go (`go.laravel.com`)](https://go.laravel.com) — OpenRouter multimodal client, deterministic mock judge, trimmed-mean/median aggregation with measured-signal blending and split detection, daily/monthly/per-item spend ledger with automatic kill-switch pause, SSRF-safe HTML/meta/prompt-injection capture & sanitizer, atomic `FOR UPDATE` daily slot reservation (PostgreSQL & in-memory adapters), and a 200×54 embeddable SVG score badge renderer.

## Installation

```bash
go get github.com/kitze/laravel-go-ai-judge
```

## Features

- **OpenRouter multimodal client + deterministic mock judge:** Evaluates text + base64 screenshots across a 4-model panel (distinct provider families) with strict JSON schema validation, code-fence stripping, and token-based cost tracking.
- **Multi-judge consensus aggregation:** Trimmed mean for 4 judges (median for 3), configurable quorum, 60/40 measured-signal blending on performance & accessibility (`PerformanceScore` & `AccessibilityScore`), split/disagreement detection (`max - min >= 5`), and deterministic leaderboard ranking (`RankItems`).
- **AI spend ledger & automatic kill switch:** Enforces per-item, daily, and monthly USD caps atomically (`MemorySpendLedger` and `PostgresSpendLedger` with `pg_advisory_xact_lock` + `FOR UPDATE`), auto-pausing judging until the next UTC day on daily cap or indefinitely on monthly cap.
- **SSRF-safe HTML capture & prompt-injection sanitizer:** Validates every resolved IP at TCP dial time (blocking loopback, private, link-local, and CGNAT ranges across redirects), extracts SEO/OG/pricing signals, detects judge-directed instructions in hidden DOM nodes and HTML comments, and strips zero-width/control characters (`SanitizePromptText`).
- **Atomic `FOR UPDATE` daily slot reservation:** `SlotStore` with `MemorySlotStore` and `PostgresSlotStore` (`SELECT ... FOR UPDATE` + deterministic `pg_advisory_xact_lock`), temporary hold TTL expiration, day finalization locks, and anti-abuse cooldown checks.
- **200×54 embeddable SVG score badge:** XML-escaped dark/light SVG badges with top-3 accent stripes, strong SHA-256 `ETag` (`304 Not Modified`), `Cache-Control`, `X-Content-Type-Options: nosniff`, and ready-to-mount HTTP & Laravel handlers.

## Quick Start

```go
package main

import (
	"context"
	"fmt"
	"log"

	aijudge "github.com/kitze/laravel-go-ai-judge"
)

func main() {
	ledger := aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy())
	client := aijudge.NewOpenRouterClient(aijudge.OpenRouterConfig{
		APIKey:         "", // set OPENROUTER_API_KEY in production
		FallbackToMock: true,
	})
	evaluator := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Client: client,
		Ledger: ledger,
	})

	capture := aijudge.BuildCaptureDataFromHTML(
		"https://example.com",
		200,
		`<html lang="en"><head><title>AcmeApp</title></head><body><h1>AcmeApp</h1><p>$19/mo</p></body></html>`,
		120,
		aijudge.CaptureTimeOf("2026-12-07"),
	)

	res, err := evaluator.EvaluatePanel(context.Background(), aijudge.Subject{
		ID:   "sub_1",
		Slug: "acme-app",
		Name: "AcmeApp",
		URL:  "https://example.com",
	}, capture, nil)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("status=%s total=%.1f/100\n", res.Status, res.Scorecard.Total)
}
```

## Laravel for Go Integration

Register the package in `bootstrap/app.go`:

```go
package bootstrap

import (
	"context"

	aijudge "github.com/kitze/laravel-go-ai-judge"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			aijudge.New(func(cfg *aijudge.Config) {
				cfg.BadgeLookup = func(ctx context.Context, slug, theme string) (aijudge.BadgeOptions, bool, error) {
					rank := 1
					score := 89.4
					return aijudge.BadgeOptions{
						Brand: "ShipJury",
						Rank:  &rank,
						Total: &score,
						Theme: theme,
					}, true, nil
				}
			}),
		},
	}
}

// Retrieve inside any handler or job:
// evaluator := aijudge.EvaluatorFrom(r.Context())
// capturer  := aijudge.CapturerFrom(r.Context())
```

### Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `AI_JUDGE_ENABLED` | `true` | Master kill switch for panel evaluations |
| `OPENROUTER_API_KEY` | `""` | OpenRouter bearer token |
| `OPENROUTER_BASE_URL` | `https://openrouter.ai/api/v1` | OpenRouter API base URL |
| `AI_JUDGE_PANEL` | 4-model default panel | JSON array of 4 distinct `JudgeSpec` entries |
| `AI_JUDGE_BRAND_NAME` | `AI Judge` | Brand name for User-Agent, headers, and badges |
| `AI_JUDGE_APP_URL` | `APP_URL` | Application URL sent as `HTTP-Referer` |
| `AI_JUDGE_DAILY_CAP_USD` | `25` | Daily spend ceiling (auto-pauses until next UTC day) |
| `AI_JUDGE_MONTHLY_CAP_USD` | `250` | Monthly spend ceiling (auto-pauses until resumed) |
| `AI_JUDGE_PER_ITEM_CAP_USD` | `0.5` | Maximum USD budget per evaluated item |
| `AI_JUDGE_SLOTS_PER_DAY` | `15` | Default daily slot reservation capacity |
| `AI_JUDGE_ALLOW_LOCAL_URLS` | `false` | Allow loopback/private URLs during capture (tests only) |
| `AI_JUDGE_FALLBACK_TO_MOCK` | `true` | Fall back to `MockJudgeClient` when `OPENROUTER_API_KEY` is empty |
| `AI_JUDGE_BADGE_PATH` | `/badge/{slug}` | Route pattern when `BadgeLookup` is configured |
| `AI_JUDGE_BADGE_CACHE_CONTROL` | `public, max-age=60, s-maxage=60` | Cache-Control header on SVG badge responses |

## API Overview

- **Clients & Evaluator:** `OpenRouterClient`, `NewOpenRouterClient`, `MockJudgeClient`, `PanelEvaluator`, `NewPanelEvaluator`, `ResolvePanel`, `DefaultPanel`, `JudgeProfiles`
- **Rubric & Measured Scoring:** `Aggregate`, `AggregateWithOptions`, `TrimmedMean`, `Median`, `JudgeTotal`, `RankItems`, `RepresentativeVerdict`, `PerformanceScore`, `AccessibilityScore`, `ExtractCapturedPrice`, `PricingExcerpt`
- **Spend Ledger & Kill Switch:** `SpendLedger`, `MemorySpendLedger`, `PostgresSpendLedger`, `PostgresSpendSchemaSQL`, `EvaluateGate`, `MaxCallCost`, `CallCost`
- **SSRF Capture & Sanitizer:** `Capturer`, `NewCapturer`, `ParseHTMLSignals`, `BuildCaptureDataFromHTML`, `SanitizePromptText`, `IsBlockedIP`, `RegistrableDomain`, `CheckTargetURL`, `Slugify`
- **Daily Slot Reservation:** `SlotStore`, `MemorySlotStore`, `PostgresSlotStore`, `PostgresSlotsSchemaSQL`, `CheckAbuse`, `UTCDay`, `BookableDays`, `CutoffOf`, `CaptureTimeOf`, `ISOWeekKey`, `ParseISOWeekKey`, `ParseMonthKey`
- **SVG Score Badges:** `RenderBadgeSVG`, `EscapeXML`, `BadgeETag`, `WriteBadgeSVG`, `BadgeHTTPHandler`, `LaravelBadgeHandler`
- **Laravel Package:** `New`, `Package`, `Config`, `From`, `EvaluatorFrom`, `CapturerFrom`

## Verification

```bash
gofmt -l .
go vet ./...
go test -count=1 -race ./...
```

## License

MIT © 2026 Kitze. See [LICENSE](LICENSE).
