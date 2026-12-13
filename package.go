package aijudge

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
)

// DefaultBadgeRoutePath is the default Laravel route path for embeddable SVG badges.
const DefaultBadgeRoutePath = "/badge/{slug}"

// Config configures the aijudge Laravel for Go package.
type Config struct {
	Enabled           bool
	OpenRouterAPIKey  string
	OpenRouterBaseURL string
	PanelJSON         string
	BrandName         string
	AppURL            string
	DailyCapUSD       float64
	MonthlyCapUSD     float64
	PerItemCapUSD     float64
	SlotsPerDay       int
	AllowLocalURLs    bool
	FallbackToMock    bool
	BadgePath         string
	BadgeCacheControl string
	Criteria          []CriterionDef
	AbusePolicy       AbusePolicy
	HTTPClient        *http.Client

	// Optional dependency overrides.
	Client      JudgeClient
	Ledger      SpendLedger
	Slots       SlotStore
	Capturer    *Capturer
	BadgeLookup BadgeLookupFn
}

// Package integrates the multi-model AI judge evaluator, spend ledger, slot
// store, SSRF-safe capturer, and optional SVG badge route into Laravel for Go.
type Package struct {
	configure []func(*Config)
	cfg       Config
	evaluator *PanelEvaluator
	ledger    SpendLedger
	slots     SlotStore
	capturer  *Capturer
}

// New creates a new aijudge Laravel package.
func New(configure ...func(*Config)) *Package {
	return &Package{configure: configure}
}

// Register reads AI_JUDGE_* / OPENROUTER_* environment variables, wires the
// evaluator, spend ledger, slot store, and capturer into Laravel's service
// container, and optionally mounts the embeddable SVG badge route when
// Config.BadgeLookup is provided.
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	defaults := DefaultSpendPolicy()

	cfg := Config{
		Enabled:           env.Bool("AI_JUDGE_ENABLED", true),
		OpenRouterAPIKey:  env.String("OPENROUTER_API_KEY", ""),
		OpenRouterBaseURL: env.String("OPENROUTER_BASE_URL", DefaultOpenRouterBaseURL),
		PanelJSON:         env.String("AI_JUDGE_PANEL", ""),
		BrandName:         env.String("AI_JUDGE_BRAND_NAME", "AI Judge"),
		AppURL:            env.String("AI_JUDGE_APP_URL", env.String("APP_URL", "")),
		DailyCapUSD:       parseEnvFloat(env.String("AI_JUDGE_DAILY_CAP_USD", ""), defaults.DailyCapUSD),
		MonthlyCapUSD:     parseEnvFloat(env.String("AI_JUDGE_MONTHLY_CAP_USD", ""), defaults.MonthlyCapUSD),
		PerItemCapUSD:     parseEnvFloat(env.String("AI_JUDGE_PER_ITEM_CAP_USD", ""), defaults.PerItemCapUSD),
		SlotsPerDay:       env.Int("AI_JUDGE_SLOTS_PER_DAY", DefaultSlotsPerDay),
		AllowLocalURLs:    env.Bool("AI_JUDGE_ALLOW_LOCAL_URLS", false),
		FallbackToMock:    env.Bool("AI_JUDGE_FALLBACK_TO_MOCK", true),
		BadgePath:         env.String("AI_JUDGE_BADGE_PATH", DefaultBadgeRoutePath),
		BadgeCacheControl: env.String("AI_JUDGE_BADGE_CACHE_CONTROL", DefaultBadgeCacheControl),
		AbusePolicy:       DefaultAbusePolicy(),
	}

	for _, fn := range p.configure {
		if fn != nil {
			fn(&cfg)
		}
	}

	panel, err := ResolvePanel(cfg.PanelJSON)
	if err != nil {
		return err
	}

	ledger := cfg.Ledger
	if ledger == nil {
		ledger = NewMemorySpendLedger(SpendPolicy{
			DailyCapUSD:   cfg.DailyCapUSD,
			MonthlyCapUSD: cfg.MonthlyCapUSD,
			PerItemCapUSD: cfg.PerItemCapUSD,
		})
	}

	slots := cfg.Slots
	if slots == nil {
		slots = NewMemorySlotStore(cfg.SlotsPerDay, cfg.AbusePolicy)
	}

	capturer := cfg.Capturer
	if capturer == nil {
		ua := strings.TrimSpace(cfg.BrandName) + "CaptureBot/1.0"
		if cfg.AppURL != "" {
			ua += " (+" + cfg.AppURL + ")"
		}
		capturer = NewCapturer(CaptureConfig{
			AllowLocalURLs: cfg.AllowLocalURLs,
			UserAgent:      ua,
		})
	}

	client := cfg.Client
	if client == nil {
		client = NewOpenRouterClient(OpenRouterConfig{
			APIKey:         cfg.OpenRouterAPIKey,
			BaseURL:        cfg.OpenRouterBaseURL,
			Referer:        cfg.AppURL,
			Title:          cfg.BrandName,
			Criteria:       cfg.Criteria,
			HTTPClient:     cfg.HTTPClient,
			FallbackToMock: cfg.FallbackToMock,
		})
	}

	enabled := cfg.Enabled
	evaluator := NewPanelEvaluator(PanelEvaluatorOptions{
		Panel:   panel,
		Client:  client,
		Ledger:  ledger,
		Enabled: &enabled,
		Aggregate: AggregateOptions{
			Criteria: cfg.Criteria,
		},
	})

	p.cfg = cfg
	p.ledger = ledger
	p.slots = slots
	p.capturer = capturer
	p.evaluator = evaluator

	app.Services(p)
	app.Services(evaluator)
	app.Services(capturer)

	if cfg.BadgeLookup != nil {
		badgePath := strings.TrimSpace(cfg.BadgePath)
		if badgePath == "" {
			badgePath = DefaultBadgeRoutePath
		}
		handler := LaravelBadgeHandler(cfg.BadgeLookup, cfg.BadgeCacheControl)
		app.Bare(func(route *routing.Router, _ *config.Config) {
			route.Get(badgePath, handler).Name("aijudge.badge")
		})
	}

	return nil
}

// Evaluator returns the configured *PanelEvaluator.
func (p *Package) Evaluator() *PanelEvaluator { return p.evaluator }

// Ledger returns the configured SpendLedger.
func (p *Package) Ledger() SpendLedger { return p.ledger }

// Slots returns the configured SlotStore.
func (p *Package) Slots() SlotStore { return p.slots }

// Capturer returns the configured SSRF-safe *Capturer.
func (p *Package) Capturer() *Capturer { return p.capturer }

// Config returns the active package Config.
func (p *Package) Config() Config { return p.cfg }

// From retrieves the registered *Package from ctx.
func From(ctx context.Context) *Package {
	return laravel.ServicesOf[*Package](ctx)
}

// EvaluatorFrom retrieves the registered *PanelEvaluator from ctx.
func EvaluatorFrom(ctx context.Context) *PanelEvaluator {
	return laravel.ServicesOf[*PanelEvaluator](ctx)
}

// CapturerFrom retrieves the registered *Capturer from ctx.
func CapturerFrom(ctx context.Context) *Capturer {
	return laravel.ServicesOf[*Capturer](ctx)
}

func parseEnvFloat(raw string, fallback float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return fallback
	}
	return v
}
