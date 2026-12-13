package aijudge_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	laravel "go.laravel.com"
	"go.laravel.com/config"

	aijudge "github.com/kitze/laravel-go-ai-judge"
)

// --- 1. Spend accounting & ledger reliability ---

type failingSettleLedger struct {
	inner            *aijudge.MemorySpendLedger
	settleErr        error
	mu               sync.Mutex
	settleCtxAlive   bool
	settleCalls      int
	reservedRequests []aijudge.ReserveSpendRequest
}

func (f *failingSettleLedger) Reserve(ctx context.Context, req aijudge.ReserveSpendRequest) (aijudge.SpendReservation, error) {
	f.mu.Lock()
	f.reservedRequests = append(f.reservedRequests, req)
	f.mu.Unlock()
	return f.inner.Reserve(ctx, req)
}

func (f *failingSettleLedger) Settle(ctx context.Context, callID string, settlement aijudge.SpendSettlement) error {
	f.mu.Lock()
	f.settleCalls++
	if ctx.Err() == nil {
		f.settleCtxAlive = true
	}
	err := f.settleErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.Settle(ctx, callID, settlement)
}

func (f *failingSettleLedger) Summary(ctx context.Context, now time.Time) (aijudge.SpendSummary, error) {
	return f.inner.Summary(ctx, now)
}

func (f *failingSettleLedger) KillSwitch(ctx context.Context) (aijudge.KillSwitchState, error) {
	return f.inner.KillSwitch(ctx)
}

func (f *failingSettleLedger) SetPaused(ctx context.Context, paused bool, reason string, until *time.Time, now time.Time) (aijudge.KillSwitchState, error) {
	return f.inner.SetPaused(ctx, paused, reason, until, now)
}

func TestPanelEvaluatorPropagatesSettlementFailure(t *testing.T) {
	t.Parallel()

	stub := &failingSettleLedger{
		inner:     aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy()),
		settleErr: errors.New("db connection lost"),
	}
	eval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Ledger: stub,
		Client: aijudge.MockJudgeClient{},
	})

	res, err := eval.EvaluatePanel(
		context.Background(),
		aijudge.Subject{ID: "it_settle_fail", Slug: "settle-fail", Name: "SettleFail"},
		aijudge.CaptureData{},
		nil,
	)
	if !errors.Is(err, aijudge.ErrSettlementFailed) {
		t.Fatalf("expected ErrSettlementFailed, got %v", err)
	}
	if !res.OK || res.Status != "judged" || res.Scorecard == nil {
		t.Fatalf("completed evaluation must be preserved alongside settlement error: %+v", res)
	}
	for _, out := range res.Outcomes {
		if !strings.Contains(out.SettlementError, "db connection lost") {
			t.Fatalf("expected SettlementError on outcome, got %+v", out)
		}
	}
}

func TestBillableResponseRetainsCostOnParseOrValidationError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": "this is not valid judge json"}},
			},
			"usage": map[string]any{
				"prompt_tokens":     1800,
				"completion_tokens": 400,
				"cost":              0.0042,
			},
		})
	}))
	defer srv.Close()

	client := aijudge.NewOpenRouterClient(aijudge.OpenRouterConfig{
		APIKey:     "sk-test",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})

	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	ledger := aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy())
	eval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Panel:  []aijudge.JudgeSpec{aijudge.DefaultPanel[0]},
		Client: client,
		Ledger: ledger,
		Aggregate: aijudge.AggregateOptions{
			Quorum: 1,
		},
		Now: func() time.Time { return now },
	})

	res, err := eval.EvaluatePanel(
		context.Background(),
		aijudge.Subject{ID: "it_malformed", Slug: "malformed", Name: "Malformed"},
		aijudge.CaptureData{},
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OK || res.Status != "quorum_failed" {
		t.Fatalf("expected quorum_failed, got %+v", res)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].CostUSD != 0.0042 || res.Outcomes[0].InTokens != 1800 || res.Outcomes[0].OutTokens != 400 {
		t.Fatalf("outcome dropped billable usage: %+v", res.Outcomes)
	}
	sum, err := ledger.Summary(context.Background(), now)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.TodayUSD != 0.0042 {
		t.Fatalf("ledger TodayUSD = %v, want 0.0042", sum.TodayUSD)
	}
}

func TestOpenRouterUnknownCostFlag(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		scores := make(map[string]aijudge.JudgeCriterionScore, len(aijudge.DefaultCriteria))
		for _, c := range aijudge.DefaultCriteria {
			scores[c.Key] = aijudge.JudgeCriterionScore{Score: 8, Rationale: "good"}
		}
		outJSON, _ := json.Marshal(aijudge.JudgeOutput{
			Scores:  scores,
			Verdict: "Solid",
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": string(outJSON)}},
			},
		})
	}))
	defer srv.Close()

	client := aijudge.NewOpenRouterClient(aijudge.OpenRouterConfig{
		APIKey:     "sk-test",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	res, err := client.Evaluate(context.Background(), aijudge.JudgeCallInput{
		Spec:    aijudge.DefaultPanel[0],
		Subject: aijudge.Subject{ID: "it_u", Slug: "u", Name: "U"},
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !res.CostUnknown || res.CostUSD != 0 {
		t.Fatalf("expected CostUnknown=true and CostUSD=0, got %+v", res)
	}
}

func TestReservationUsesConfiguredMaxOutputTokensAndImageBudget(t *testing.T) {
	t.Parallel()

	client := aijudge.NewOpenRouterClient(aijudge.OpenRouterConfig{
		FallbackToMock:  true,
		MaxOutputTokens: 4000,
	})
	recLedger := &failingSettleLedger{
		inner: aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy()),
	}
	spec := aijudge.DefaultPanel[0]
	eval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Panel:  []aijudge.JudgeSpec{spec},
		Client: client,
		Ledger: recLedger,
		Aggregate: aijudge.AggregateOptions{
			Quorum: 1,
		},
	})

	fakeImg := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	res, err := eval.EvaluatePanel(
		context.Background(),
		aijudge.Subject{ID: "it_budget", Slug: "budget", Name: "Budget"},
		aijudge.CaptureData{},
		map[string][]byte{"desktop": fakeImg, "mobile": fakeImg},
	)
	if err != nil || !res.OK {
		t.Fatalf("EvaluatePanel = (%+v, %v)", res, err)
	}
	if len(recLedger.reservedRequests) != 1 {
		t.Fatalf("expected 1 reserve request, got %d", len(recLedger.reservedRequests))
	}
	wantTokensIn := aijudge.DefaultBudgetInputTokens + 2*aijudge.DefaultBudgetTokensPerImage
	wantUSD := aijudge.MaxCallCostWithBudget(spec, wantTokensIn, 4000)
	gotUSD := recLedger.reservedRequests[0].ReservedUSD
	if math.Abs(gotUSD-wantUSD) > 1e-9 {
		t.Fatalf("ReservedUSD = %.9f, want %.9f (4000 output tokens + 2 images)", gotUSD, wantUSD)
	}

	// Spec with invalid pricing must be rejected when a ledger is configured.
	badSpec := aijudge.JudgeSpec{Key: "bad", Model: "x/y", InPerM: 0, OutPerM: 0.5}
	badEval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Panel:     []aijudge.JudgeSpec{badSpec},
		Client:    aijudge.MockJudgeClient{},
		Ledger:    aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy()),
		Aggregate: aijudge.AggregateOptions{Quorum: 1},
	})
	if _, err := badEval.EvaluatePanel(context.Background(), aijudge.Subject{ID: "it_bad"}, aijudge.CaptureData{}, nil); err == nil {
		t.Fatal("expected invalid judge pricing to be rejected")
	}
}

func TestMemorySpendLedgerImmutableSettlementAndExactDecimalBoundaries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ledger := aijudge.NewMemorySpendLedger(aijudge.SpendPolicy{
		DailyCapUSD:   0.3,
		MonthlyCapUSD: 1.0,
		PerItemCapUSD: 1.0,
	})

	// Exact decimal boundary: 0.1 + 0.2 == 0.3 must NOT be rejected by float64 drift.
	r1, err := ledger.Reserve(context.Background(), aijudge.ReserveSpendRequest{
		ItemID: "i1", Spec: aijudge.DefaultPanel[0], ReservedUSD: 0.1, Now: now,
	})
	if err != nil || r1.Refused {
		t.Fatalf("reserve 0.1 failed: %+v err=%v", r1, err)
	}
	r2, err := ledger.Reserve(context.Background(), aijudge.ReserveSpendRequest{
		ItemID: "i2", Spec: aijudge.DefaultPanel[0], ReservedUSD: 0.2, Now: now,
	})
	if err != nil || r2.Refused {
		t.Fatalf("reserve 0.2 after 0.1 against 0.3 cap must succeed: %+v err=%v", r2, err)
	}

	// Unknown ID -> ErrCallNotFound
	if err := ledger.Settle(context.Background(), "call_unknown", aijudge.SpendSettlement{Status: "ok", CostUSD: 0.01}); !errors.Is(err, aijudge.ErrCallNotFound) {
		t.Fatalf("expected ErrCallNotFound, got %v", err)
	}
	// Invalid status -> ErrInvalidSettlement
	if err := ledger.Settle(context.Background(), r1.CallID, aijudge.SpendSettlement{Status: "reserved", CostUSD: 0.01}); !errors.Is(err, aijudge.ErrInvalidSettlement) {
		t.Fatalf("expected ErrInvalidSettlement, got %v", err)
	}

	// Valid settlement + identical retry (idempotent) + conflicting retry (rejected)
	s1 := aijudge.SpendSettlement{Status: "ok", InTokens: 100, OutTokens: 50, CostUSD: 0.05, LatencyMs: 220}
	if err := ledger.Settle(context.Background(), r1.CallID, s1); err != nil {
		t.Fatalf("first Settle: %v", err)
	}
	if err := ledger.Settle(context.Background(), r1.CallID, s1); err != nil {
		t.Fatalf("idempotent retry Settle: %v", err)
	}
	if err := ledger.Settle(context.Background(), r1.CallID, aijudge.SpendSettlement{Status: "ok", InTokens: 100, OutTokens: 50, CostUSD: 0.09, LatencyMs: 220}); !errors.Is(err, aijudge.ErrSettlementConflict) {
		t.Fatalf("expected ErrSettlementConflict on conflicting cost, got %v", err)
	}

	// Repeated small charges: 100 * 0.01 == 1.00 exact boundary.
	smallLedger := aijudge.NewMemorySpendLedger(aijudge.SpendPolicy{
		DailyCapUSD:   1.0,
		MonthlyCapUSD: 10.0,
		PerItemCapUSD: 10.0,
	})
	for i := 0; i < 100; i++ {
		res, err := smallLedger.Reserve(context.Background(), aijudge.ReserveSpendRequest{
			ItemID: fmt.Sprintf("item_%d", i), Spec: aijudge.DefaultPanel[0], ReservedUSD: 0.01, Now: now,
		})
		if err != nil || res.Refused {
			t.Fatalf("charge %d of 100 at 0.01 failed: %+v err=%v", i+1, res, err)
		}
	}
	over, err := smallLedger.Reserve(context.Background(), aijudge.ReserveSpendRequest{
		ItemID: "item_101", Spec: aijudge.DefaultPanel[0], ReservedUSD: 0.01, Now: now,
	})
	if err != nil || !over.Refused || !over.TriggeredPause {
		t.Fatalf("101st 0.01 charge should trigger daily cap: %+v err=%v", over, err)
	}
}

func TestTimestampPointerIsolation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	day := aijudge.AddDays(aijudge.UTCDay(now), 2)

	// MemorySlotStore.Reserve must not alias internal HoldExpiresAt
	store := aijudge.NewMemorySlotStore(2, aijudge.DefaultAbusePolicy())
	res, err := store.Reserve(context.Background(), aijudge.SlotReservationRequest{
		UserID: "u1", Domain: "iso.example.com", ItemID: "i1", Day: day, HoldTTL: 15 * time.Minute, Now: now,
	})
	if err != nil || !res.OK || res.HoldExpiresAt == nil {
		t.Fatalf("Reserve: %+v err=%v", res, err)
	}
	// Mutate returned timestamp to the past; store must stay unaffected.
	*res.HoldExpiresAt = now.Add(-time.Hour)
	released, err := store.ReleaseExpired(context.Background(), now.Add(time.Minute))
	if err != nil || released != 0 {
		t.Fatalf("mutating returned HoldExpiresAt corrupted store state: released=%d err=%v", released, err)
	}

	// MemorySpendLedger.SetPaused and KillSwitch must not alias PausedUntil
	ledger := aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy())
	until := now.Add(time.Hour)
	st1, _ := ledger.SetPaused(context.Background(), true, "maintenance", &until, now)
	until = now.Add(-time.Hour)
	*st1.PausedUntil = now.Add(-2 * time.Hour)
	st2, _ := ledger.KillSwitch(context.Background())
	if st2.PausedUntil == nil || !st2.PausedUntil.Equal(now.Add(time.Hour)) {
		t.Fatalf("PausedUntil aliasing detected: got %+v", st2)
	}
}

// --- 2. Slot reservation & transaction correctness ---

func TestMemorySlotStoreDelayedConfirmCannotOversell(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	day := aijudge.AddDays(aijudge.UTCDay(base), 1)
	var clockMu sync.Mutex
	cur := base

	store := aijudge.NewMemorySlotStore(1, aijudge.DefaultAbusePolicy())
	store.SetClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})

	// A reserves capacity-1 day (expires at +15m)
	resA, err := store.Reserve(context.Background(), aijudge.SlotReservationRequest{
		UserID: "uA", Domain: "a.example.com", ItemID: "iA", Day: day, HoldTTL: 15 * time.Minute,
	})
	if err != nil || !resA.OK {
		t.Fatalf("reserve A: %+v err=%v", resA, err)
	}

	// Advance clock past A's expiry; B claims the replacement slot
	clockMu.Lock()
	cur = base.Add(16 * time.Minute)
	clockMu.Unlock()

	resB, err := store.Reserve(context.Background(), aijudge.SlotReservationRequest{
		UserID: "uB", Domain: "b.example.com", ItemID: "iB", Day: day, HoldTTL: 15 * time.Minute,
	})
	if err != nil || !resB.OK {
		t.Fatalf("replacement reserve B: %+v err=%v", resB, err)
	}

	// Delayed confirmation for A (both with zero time and stale pre-expiry time) must fail!
	if err := store.Confirm(context.Background(), resA.ID, time.Time{}); err == nil {
		t.Fatal("delayed Confirm(zero time) for expired A must fail when B holds the slot")
	}
	if err := store.Confirm(context.Background(), resA.ID, base.Add(14*time.Minute)); err == nil {
		t.Fatal("stale-timestamp Confirm for A must fail when B holds the slot")
	}
	if err := store.Confirm(context.Background(), resB.ID, time.Time{}); err != nil {
		t.Fatalf("Confirm for live B must succeed: %v", err)
	}

	avail, err := store.Availability(context.Background(), []string{day}, time.Time{})
	if err != nil || len(avail) != 1 || avail[0].Taken != 1 || avail[0].Left != 0 {
		t.Fatalf("unexpected inventory: %+v err=%v", avail, err)
	}
}

func TestMemorySlotStorePersistedCapacityReductionRespected(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	day := aijudge.AddDays(aijudge.UTCDay(now), 2)
	store := aijudge.NewMemorySlotStore(15, aijudge.DefaultAbusePolicy())
	if err := store.SetDayCapacity(day, 5); err != nil {
		t.Fatalf("SetDayCapacity: %v", err)
	}

	avail, err := store.Availability(context.Background(), []string{day}, now)
	if err != nil || len(avail) != 1 || avail[0].Capacity != 5 || avail[0].Left != 5 {
		t.Fatalf("expected persisted capacity 5, got %+v err=%v", avail, err)
	}

	for i := 0; i < 5; i++ {
		r, err := store.Reserve(context.Background(), aijudge.SlotReservationRequest{
			UserID: fmt.Sprintf("u_%d", i), Domain: fmt.Sprintf("d%d.example.com", i), ItemID: fmt.Sprintf("it_%d", i), Day: day, Now: now,
		})
		if err != nil || !r.OK {
			t.Fatalf("reserve %d failed: %+v err=%v", i+1, r, err)
		}
	}
	sixth, err := store.Reserve(context.Background(), aijudge.SlotReservationRequest{
		UserID: "u_6", Domain: "d6.example.com", ItemID: "it_6", Day: day, Now: now,
	})
	if err != nil || sixth.OK {
		t.Fatalf("6th reservation must be rejected for capacity-5 day: %+v err=%v", sixth, err)
	}
}

// --- 3. Judge evaluation & rubric correctness ---

func TestEvaluatorRejectsInvalidCustomClientOutputs(t *testing.T) {
	t.Parallel()

	var n atomic.Int32
	eval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Client: aijudge.JudgeClientFunc(func(ctx context.Context, in aijudge.JudgeCallInput) (aijudge.JudgeCallResult, error) {
			if n.Add(1) <= 2 {
				return aijudge.MockJudgeClient{}.Evaluate(ctx, in)
			}
			// Invalid empty output with nil error
			return aijudge.JudgeCallResult{}, nil
		}),
	})

	res, err := eval.EvaluatePanel(
		context.Background(),
		aijudge.Subject{ID: "it_inv", Slug: "inv", Name: "Inv"},
		aijudge.CaptureData{},
		nil,
	)
	if err != nil {
		t.Fatalf("EvaluatePanel error: %v", err)
	}
	if res.OK || res.Status != "quorum_failed" || res.ValidJudges != 2 {
		t.Fatalf("expected quorum_failed with ValidJudges=2, got %+v", res)
	}
}

func TestQuorumRejectsDuplicateJudgeIdentities(t *testing.T) {
	t.Parallel()

	dupVotes := []aijudge.JudgeVote{
		makeVote("same-judge", 8, 0, false),
		makeVote("same-judge", 8, 0, false),
		makeVote("same-judge", 8, 0, false),
	}
	agg := aijudge.Aggregate(dupVotes, nil)
	if agg.OK {
		t.Fatalf("expected duplicate judge votes to fail quorum, got %+v", agg)
	}

	// Direct PanelEvaluator configuration containing duplicate judge keys must be rejected.
	eval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Panel: []aijudge.JudgeSpec{
			aijudge.DefaultPanel[0],
			aijudge.DefaultPanel[0],
			aijudge.DefaultPanel[1],
		},
		Client: aijudge.MockJudgeClient{},
	})
	if _, err := eval.EvaluatePanel(context.Background(), aijudge.Subject{ID: "it_dup"}, aijudge.CaptureData{}, nil); err == nil {
		t.Fatal("expected duplicate panel judge keys to return error")
	}
}

func TestMeasuredBoundsAndCriteriaValidation(t *testing.T) {
	t.Parallel()

	votes := []aijudge.JudgeVote{
		makeVote("a", 10, 10, false),
		makeVote("b", 10, 10, false),
		makeVote("c", 10, 10, false),
	}

	outOfRange := []float64{-1, 0, 0.9, 10.1, 100, math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, val := range outOfRange {
		res := aijudge.Aggregate(votes, map[string]float64{"performance": val})
		if !res.OK || res.Scorecard == nil {
			t.Fatalf("Aggregate failed for measured=%v: %+v", val, res)
		}
		if res.Scorecard.Total > 100 {
			t.Fatalf("impossible total %.1f for measured=%v", res.Scorecard.Total, val)
		}
		for _, c := range res.Scorecard.Criteria {
			if c.Key == "performance" && c.Measured != nil {
				t.Fatalf("out-of-range measured=%v must be omitted, got %v", val, *c.Measured)
			}
		}
	}

	invalidCriteriaCases := [][]aijudge.CriterionDef{
		{{Key: "a", Weight: -5}, {Key: "b", Weight: 10}},
		{{Key: "a", Weight: 0}, {Key: "b", Weight: 0}},
		{{Key: "a", Weight: math.NaN()}},
		{{Key: "a", Weight: math.Inf(1)}},
		{{Key: "dup", Weight: 50}, {Key: "dup", Weight: 50}},
		{{Key: "  ", Weight: 100}},
	}
	for idx, crit := range invalidCriteriaCases {
		res := aijudge.AggregateWithOptions(votes, nil, aijudge.AggregateOptions{Criteria: crit})
		if res.OK {
			t.Fatalf("case %d: expected invalid criteria to fail aggregation, got %+v", idx, res)
		}
	}
}

func TestDefaultPromptIncludesRubricAndStructuredSignals(t *testing.T) {
	t.Parallel()

	var recordedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		recordedBody = string(raw)

		outJSON, _ := json.Marshal(aijudge.JudgeOutput{
			Scores: map[string]aijudge.JudgeCriterionScore{
				"clarity": {Score: 8, Rationale: "Clear"},
			},
			Verdict: "Clear landing page",
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": string(outJSON)}},
			},
			"usage": map[string]any{"prompt_tokens": 500, "completion_tokens": 100, "cost": 0.001},
		})
	}))
	defer srv.Close()

	customCriteria := []aijudge.CriterionDef{
		{Key: "clarity", Label: "Value Clarity", LooksAt: "Does the hero explain the ICP and workflow in one sentence?", Weight: 100},
	}
	client := aijudge.NewOpenRouterClient(aijudge.OpenRouterConfig{
		APIKey:     "sk-test",
		BaseURL:    srv.URL,
		Criteria:   customCriteria,
		HTTPClient: srv.Client(),
	})

	ttfb := 125.0
	_, err := client.Evaluate(context.Background(), aijudge.JudgeCallInput{
		Spec:    aijudge.DefaultPanel[0],
		Subject: aijudge.Subject{ID: "it_p", Slug: "p", Name: "Prod"},
		Capture: aijudge.CaptureData{
			Signals: map[string]any{"h1Count": 1, "hasCanonical": true},
			Perf:    aijudge.PerfMetrics{TTFBMs: &ttfb, TransferBytes: 2048},
		},
		Criteria: customCriteria,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !strings.Contains(recordedBody, "Does the hero explain the ICP and workflow in one sentence?") {
		t.Fatalf("system prompt omitted criterion LooksAt: %s", recordedBody)
	}
	if !strings.Contains(recordedBody, "hasCanonical") || !strings.Contains(recordedBody, "ttfbMs") {
		t.Fatalf("user prompt omitted structured capture signals: %s", recordedBody)
	}
}

func TestEvaluatePanelObservesContextCancellation(t *testing.T) {
	t.Parallel()

	unblock := make(chan struct{})
	defer close(unblock)

	ledger := &failingSettleLedger{
		inner: aijudge.NewMemorySpendLedger(aijudge.DefaultSpendPolicy()),
	}
	eval := aijudge.NewPanelEvaluator(aijudge.PanelEvaluatorOptions{
		Ledger: ledger,
		Client: aijudge.JudgeClientFunc(func(ctx context.Context, in aijudge.JudgeCallInput) (aijudge.JudgeCallResult, error) {
			<-unblock
			return aijudge.JudgeCallResult{}, ctx.Err()
		}),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := eval.EvaluatePanel(ctx, aijudge.Subject{ID: "it_cancel", Name: "Cancel"}, aijudge.CaptureData{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("EvaluatePanel blocked after context cancellation: %v", time.Since(start))
	}
}

func TestRepresentativeVerdictDeterministicTieBreak(t *testing.T) {
	t.Parallel()

	// In float64, abs(80.1-80.2) > abs(80.3-80.2), so raw float comparison broke ties wrongly.
	sc := &aijudge.Scorecard{
		Total: 80.2,
		Judges: []aijudge.JudgeSummary{
			{Judge: "z", Total: 80.3, Verdict: "verdict-z"},
			{Judge: "a", Total: 80.1, Verdict: "verdict-a"},
		},
	}
	got := aijudge.RepresentativeVerdict(sc)
	if got == nil || *got != "verdict-a" {
		t.Fatalf("RepresentativeVerdict = %v, want verdict-a", got)
	}
}

// --- 4. Capture & measured scoring ---

func TestRawHTMLCaptureDoesNotPublishSyntheticMeasuredScores(t *testing.T) {
	t.Parallel()

	htmlDoc := `<!DOCTYPE html><html lang="en"><head><title>Demo</title></head><body><h1>Demo</h1><script src="a.js"></script><img src="x.png"></body></html>`
	capData := aijudge.BuildCaptureDataFromHTML("https://demo.example", 200, htmlDoc, 150, time.Now().UTC())

	if len(capData.Measured) != 0 {
		t.Fatalf("raw HTML capture must not populate Measured with synthetic scores: %+v", capData.Measured)
	}
	if capData.Perf.FCPMs != nil || capData.Perf.LCPMs != nil || capData.Perf.CLS != nil || capData.Perf.JSBytes != 0 || capData.Perf.RequestCount != 0 {
		t.Fatalf("raw HTML capture must not synthesize browser PerfMetrics: %+v", capData.Perf)
	}
	if capData.Axe != (aijudge.AxeSummary{}) {
		t.Fatalf("raw HTML capture must not synthesize axe-core counts: %+v", capData.Axe)
	}
	if _, ok := capData.Estimated["performance"]; !ok {
		t.Fatalf("expected heuristic estimate preserved separately in Estimated: %+v", capData.Estimated)
	}

	// Genuine browser telemetry populates Measured explicitly via ApplyMeasuredSignals.
	lcp, fcp, cls, ttfb := 1200.0, 700.0, 0.01, 150.0
	aijudge.ApplyMeasuredSignals(&capData, &aijudge.PerfMetrics{
		TTFBMs: &ttfb, FCPMs: &fcp, LCPMs: &lcp, CLS: &cls,
		TransferBytes: 300_000, JSBytes: 100_000, RequestCount: 15,
	}, &aijudge.AxeSummary{Moderate: 1})
	if capData.Measured["performance"] != 10.0 || capData.Measured["accessibility"] != 9.5 {
		t.Fatalf("ApplyMeasuredSignals = %+v", capData.Measured)
	}
}

func TestCaptureHTTPValidationCharsetLimitsAndRedirects(t *testing.T) {
	t.Parallel()

	// 1. Reject HTTP 204, 206, empty body, non-HTML, and oversized body; accept exact limit.
	limitBytes := int64(len("<html><title>OK</title></html>"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/204":
			w.WriteHeader(http.StatusNoContent)
		case "/206":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("<html>partial"))
		case "/empty":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/exact":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><title>OK</title></html>"))
		case "/over":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><title>OK</title></html>!"))
		case "/win1252":
			w.Header().Set("Content-Type", "text/html; charset=windows-1252")
			// "Caf\xe9 \x97 Launch" in Windows-1252 == "Café — Launch"
			_, _ = w.Write([]byte("<html><head><title>Caf\xe9 \x97 Launch</title></head><body><p>Pr\xe9t</p></body></html>"))
		case "/redir-2":
			http.Redirect(w, r, "/redir-1", http.StatusFound)
		case "/redir-1":
			http.Redirect(w, r, "/exact", http.StatusFound)
		case "/redir-3":
			http.Redirect(w, r, "/redir-2", http.StatusFound)
		}
	}))
	defer srv.Close()

	capStrict := aijudge.NewCapturer(aijudge.CaptureConfig{
		AllowLocalURLs: true,
		MaxBodyBytes:   limitBytes,
		MaxRedirects:   2,
	})
	for _, path := range []string{"/204", "/206", "/empty", "/json", "/over"} {
		if _, err := capStrict.Capture(context.Background(), srv.URL+path); err == nil {
			t.Fatalf("expected capture %s to fail", path)
		}
	}
	if data, err := capStrict.Capture(context.Background(), srv.URL+"/exact"); err != nil || data.Title != "OK" {
		t.Fatalf("exact-limit capture failed: %+v err=%v", data, err)
	}

	// Redirect limit off-by-one: MaxRedirects=2 allows 2 hops and rejects 3 hops.
	if data, err := capStrict.Capture(context.Background(), srv.URL+"/redir-2"); err != nil || data.Title != "OK" {
		t.Fatalf("2-hop redirect with MaxRedirects=2 should succeed: %+v err=%v", data, err)
	}
	if _, err := capStrict.Capture(context.Background(), srv.URL+"/redir-3"); err == nil {
		t.Fatal("3-hop redirect with MaxRedirects=2 must fail")
	}

	// Windows-1252 charset decoding
	capCharset := aijudge.NewCapturer(aijudge.CaptureConfig{AllowLocalURLs: true})
	winData, err := capCharset.Capture(context.Background(), srv.URL+"/win1252")
	if err != nil {
		t.Fatalf("win1252 capture failed: %v", err)
	}
	if winData.Title != "Café — Launch" {
		t.Fatalf("win1252 Title = %q, want %q", winData.Title, "Café — Launch")
	}
}

func TestFractionalFontSizesRemainVisible(t *testing.T) {
	t.Parallel()

	doc := `<html><body>
		<p style="font-size: 0">zero-bare</p>
		<p style="font-size: 0px">zero-px</p>
		<p style="font-size: 0.0em">zero-em</p>
		<p style="opacity: 0 !important">zero-opacity</p>
		<p style="font-size: 0.875rem">visible-rem</p>
		<p style="font-size: 0.95em; opacity: 0.5">visible-em</p>
	</body></html>`
	sig := aijudge.ParseHTMLSignals(doc)

	for _, hidden := range []string{"zero-bare", "zero-px", "zero-em", "zero-opacity"} {
		if strings.Contains(sig.VisibleText, hidden) {
			t.Fatalf("%q should be hidden, got VisibleText=%q", hidden, sig.VisibleText)
		}
		if !strings.Contains(sig.HiddenText, hidden) {
			t.Fatalf("%q should be in HiddenText, got %q", hidden, sig.HiddenText)
		}
	}
	for _, vis := range []string{"visible-rem", "visible-em"} {
		if !strings.Contains(sig.VisibleText, vis) {
			t.Fatalf("%q must remain visible, got VisibleText=%q", vis, sig.VisibleText)
		}
	}
}

func TestCheckTargetURLAcceptsSharedHostingTenants(t *testing.T) {
	t.Parallel()

	valid := map[string]string{
		"https://my-app.vercel.app/":       "my-app.vercel.app",
		"https://project.github.io/":       "project.github.io",
		"https://project.pages.dev/docs":   "project.pages.dev",
		"https://sub.my-app.vercel.app/":   "my-app.vercel.app",
		"https://launch.example.co.uk/app": "example.co.uk",
	}
	for raw, wantDom := range valid {
		_, dom, err := aijudge.CheckTargetURL(raw, false)
		if err != nil || dom != wantDom {
			t.Fatalf("CheckTargetURL(%q) = (%q, %v), want (%q, nil)", raw, dom, err, wantDom)
		}
	}

	invalid := []string{
		"https://foo.internal/",
		"https://co.uk/",
		"https://vercel.app/",
		"http://127.0.0.1/",
	}
	for _, raw := range invalid {
		if _, _, err := aijudge.CheckTargetURL(raw, false); err == nil {
			t.Fatalf("CheckTargetURL(%q) expected error, got nil", raw)
		}
	}
}

// --- 5. Text handling, badges, and prices ---

func TestUTF8SafeTruncationAndPriceParsing(t *testing.T) {
	t.Parallel()

	// PricingExcerpt must never split multibyte UTF-8 characters.
	samples := []string{
		"Café pricing starts at €19,99 per month",
		"日本語プラン料金表の説明テキストです",
		"Rocket 🚀🚀🚀🚀 launch tier pricing",
	}
	for _, s := range samples {
		for maxLen := 1; maxLen <= 20; maxLen++ {
			out := aijudge.PricingExcerpt(s, maxLen)
			if !utf8.ValidString(out) {
				t.Fatalf("PricingExcerpt(%q, %d) produced invalid UTF-8: %q", s, maxLen, out)
			}
			if utf8.RuneCountInString(out) > maxLen {
				t.Fatalf("PricingExcerpt(%q, %d) exceeded rune limit: %d (%q)", s, maxLen, utf8.RuneCountInString(out), out)
			}
		}
	}

	// Price parsing table-driven tests (US, European, UK, malformed).
	priceCases := []struct {
		text     string
		wantAmt  string
		wantCurr string
		wantNil  bool
	}{
		{text: "Enterprise $1,299.99/yr", wantAmt: "1299.99", wantCurr: "USD"},
		{text: "Preis €1.299,99 pro Jahr", wantAmt: "1299.99", wantCurr: "EUR"},
		{text: "Starter €19,99/mo", wantAmt: "19.99", wantCurr: "EUR"},
		{text: "Pro £19.99/mo", wantAmt: "19.99", wantCurr: "GBP"},
		{text: "Annual €1.299", wantAmt: "1299", wantCurr: "EUR"},
		{text: "Annual $1,299", wantAmt: "1299", wantCurr: "USD"},
		{text: "Malformed $1,2345", wantNil: true},
		{text: "Malformed €1.2.3", wantNil: true},
		{text: "Malformed $1,29.99", wantNil: true},
		{text: "Malformed $1.999", wantNil: true},
	}
	for _, tc := range priceCases {
		got := aijudge.ExtractCapturedPrice(tc.text)
		if tc.wantNil {
			if got != nil {
				t.Fatalf("ExtractCapturedPrice(%q) = %+v, want nil", tc.text, got)
			}
			continue
		}
		if got == nil || got.Amount != tc.wantAmt || got.Currency != tc.wantCurr {
			t.Fatalf("ExtractCapturedPrice(%q) = %+v, want {%s %s}", tc.text, got, tc.wantAmt, tc.wantCurr)
		}
	}
}

func TestBadgeHandlersSeparateLookupErrorFromNotFoundAndEscapeXML10(t *testing.T) {
	t.Parallel()

	// 1. Badge SVG with control chars & invalid UTF-8 must still parse as valid XML 1.0.
	rank := 1
	score := 92.4
	svg := aijudge.RenderBadgeSVG(aijudge.BadgeOptions{
		Brand:        "Bad\x00\x07\x0b\x1f\xff\xfeBrand & <Co>",
		Rank:         &rank,
		Total:        &score,
		RankSuffix:   "of\x00day",
		PendingLabel: "Wait\x01",
	})
	dec := xml.NewDecoder(strings.NewReader(svg))
	for {
		_, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("rendered SVG is not well-formed XML 1.0: %v\n%s", err, svg)
		}
	}

	// 2. Standalone BadgeHTTPHandler: err -> 503 + Cache-Control: no-store; !found -> 404
	lookup := func(_ context.Context, slug, _ string) (aijudge.BadgeOptions, bool, error) {
		switch slug {
		case "db-down":
			return aijudge.BadgeOptions{}, false, errors.New("postgres unavailable")
		default:
			return aijudge.BadgeOptions{}, false, nil
		}
	}
	h := aijudge.BadgeHTTPHandler(lookup, "")

	recErr := httptest.NewRecorder()
	h.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/badge/db-down.svg", nil))
	if recErr.Code != http.StatusServiceUnavailable || recErr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("BadgeHTTPHandler lookup error = %d cc=%q, want 503 no-store", recErr.Code, recErr.Header().Get("Cache-Control"))
	}
	recNF := httptest.NewRecorder()
	h.ServeHTTP(recNF, httptest.NewRequest(http.MethodGet, "/badge/missing.svg", nil))
	if recNF.Code != http.StatusNotFound {
		t.Fatalf("BadgeHTTPHandler not found = %d, want 404", recNF.Code)
	}

	// 3. LaravelBadgeHandler: err -> 503 + Cache-Control: no-store; !found -> 404
	env := config.NewEnv(map[string]string{
		"APP_ENV":        "testing",
		"APP_KEY":        "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"SESSION_DRIVER": "memory",
		"CACHE_STORE":    "memory",
	})
	pkg := aijudge.New(func(cfg *aijudge.Config) {
		cfg.BadgeLookup = lookup
	})
	app, err := laravel.New(laravel.Options{
		Env:      env,
		Config:   config.FromEnv(env),
		Packages: []laravel.Package{pkg},
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	defer app.Close()

	lErr := httptest.NewRecorder()
	app.ServeHTTP(lErr, httptest.NewRequest(http.MethodGet, "http://localhost/badge/db-down.svg", nil))
	if lErr.Code != http.StatusServiceUnavailable || lErr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("LaravelBadgeHandler lookup error = %d cc=%q, want 503 no-store", lErr.Code, lErr.Header().Get("Cache-Control"))
	}
	lNF := httptest.NewRecorder()
	app.ServeHTTP(lNF, httptest.NewRequest(http.MethodGet, "http://localhost/badge/missing.svg", nil))
	if lNF.Code != http.StatusNotFound {
		t.Fatalf("LaravelBadgeHandler not found = %d, want 404", lNF.Code)
	}
}

// --- 6. Enhanced Postgres adapter behavioral tests (offline SQL driver) ---

type pgMockState struct {
	mu          sync.Mutex
	queries     []string
	commits     int
	rollbacks   int
	execFn      func(query string, args []driver.NamedValue) (driver.Result, error)
	queryFn     func(query string, args []driver.NamedValue) (driver.Rows, error)
	nextRowsErr error
}

type pgMockDriver struct {
	mu     sync.Mutex
	states map[string]*pgMockState
}

func (d *pgMockDriver) Open(dsn string) (driver.Conn, error) {
	d.mu.Lock()
	st := d.states[dsn]
	d.mu.Unlock()
	if st == nil {
		return nil, fmt.Errorf("unknown mock dsn %q", dsn)
	}
	return &pgMockConn{st: st}, nil
}

type pgMockConn struct{ st *pgMockState }

func (c *pgMockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *pgMockConn) Close() error                        { return nil }
func (c *pgMockConn) Begin() (driver.Tx, error)           { return &pgMockTx{st: c.st}, nil }
func (c *pgMockConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &pgMockTx{st: c.st}, nil
}
func (c *pgMockConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	c.st.queries = append(c.st.queries, query)
	fn := c.st.execFn
	c.st.mu.Unlock()
	if fn != nil {
		return fn(query, args)
	}
	return driver.RowsAffected(1), nil
}
func (c *pgMockConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.st.mu.Lock()
	c.st.queries = append(c.st.queries, query)
	fn := c.st.queryFn
	c.st.mu.Unlock()
	if fn != nil {
		return fn(query, args)
	}
	return &staticRows{cols: []string{"v"}}, nil
}

type pgMockTx struct{ st *pgMockState }

func (t *pgMockTx) Commit() error {
	t.st.mu.Lock()
	t.st.commits++
	t.st.mu.Unlock()
	return nil
}
func (t *pgMockTx) Rollback() error {
	t.st.mu.Lock()
	t.st.rollbacks++
	t.st.mu.Unlock()
	return nil
}

type errAfterRowRows struct {
	cols   []string
	row    []driver.Value
	served bool
	err    error
}

func (r *errAfterRowRows) Columns() []string { return r.cols }
func (r *errAfterRowRows) Close() error      { return nil }
func (r *errAfterRowRows) Next(dest []driver.Value) error {
	if !r.served {
		r.served = true
		copy(dest, r.row)
		return nil
	}
	return r.err
}

var (
	pgMockOnce sync.Once
	pgMockDrv  = &pgMockDriver{states: make(map[string]*pgMockState)}
)

func openMockPG(t *testing.T, st *pgMockState) *sql.DB {
	t.Helper()
	pgMockOnce.Do(func() {
		sql.Register("aijudge_mock_pg", pgMockDrv)
	})
	dsn := t.Name()
	pgMockDrv.mu.Lock()
	pgMockDrv.states[dsn] = st
	pgMockDrv.mu.Unlock()
	db, err := sql.Open("aijudge_mock_pg", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPostgresSpendLedgerExpiredPauseClearedAndImmutableSettle(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	expiredUntil := now.Add(-time.Minute)

	var paused atomic.Bool
	paused.Store(true)

	type callRow struct {
		status    string
		inTok     int64
		outTok    int64
		cost      string
		latencyMs int64
		errMsg    any
	}
	calls := map[string]*callRow{
		"call_reserved": {status: "reserved", cost: "0"},
		"call_done":     {status: "ok", inTok: 100, outTok: 50, cost: "0.050000000", latencyMs: 120, errMsg: nil},
	}

	st := &pgMockState{
		execFn: func(query string, args []driver.NamedValue) (driver.Result, error) {
			q := strings.ToLower(query)
			if strings.Contains(q, "set judging_paused = false") {
				paused.Store(false)
				return driver.RowsAffected(1), nil
			}
			if strings.Contains(q, "update ai_judge_calls") {
				id := args[6].Value.(string)
				row, ok := calls[id]
				if !ok || row.status != "reserved" {
					return driver.RowsAffected(0), nil
				}
				row.status = args[0].Value.(string)
				row.inTok = args[1].Value.(int64)
				row.outTok = args[2].Value.(int64)
				row.cost = fmt.Sprintf("%.9f", args[3].Value.(float64))
				row.latencyMs = args[4].Value.(int64)
				row.errMsg = args[5].Value
				return driver.RowsAffected(1), nil
			}
			return driver.RowsAffected(1), nil
		},
		queryFn: func(query string, args []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			switch {
			case strings.Contains(q, "from ai_judge_settings") && strings.Contains(q, "for update"):
				return &staticRows{
					cols: []string{"daily", "monthly", "item", "paused", "reason", "until"},
					rows: [][]driver.Value{{"25.000000000", "250.000000000", "0.500000000", paused.Load(), "daily_cap", expiredUntil}},
				}, nil
			case strings.Contains(q, "from ai_judge_settings"):
				return &staticRows{
					cols: []string{"paused", "reason", "until", "updated_at"},
					rows: [][]driver.Value{{paused.Load(), nil, nil, now}},
				}, nil
			case strings.Contains(q, "select status, in_tokens"):
				id := args[0].Value.(string)
				row, ok := calls[id]
				if !ok {
					return &staticRows{cols: []string{"status", "in_tokens", "out_tokens", "cost_usd", "latency_ms", "error"}}, nil
				}
				return &staticRows{
					cols: []string{"status", "in_tokens", "out_tokens", "cost_usd", "latency_ms", "error"},
					rows: [][]driver.Value{{row.status, row.inTok, row.outTok, row.cost, row.latencyMs, row.errMsg}},
				}, nil
			case strings.Contains(q, "from ai_judge_calls"):
				if !strings.Contains(q, "where") || !strings.Contains(q, "utc_day >=") {
					return nil, fmt.Errorf("expected indexed WHERE range filter on ai_judge_calls, got: %s", query)
				}
				return &staticRows{
					cols: []string{"today", "month", "item"},
					rows: [][]driver.Value{{"0.100000000", "0.100000000", "0.000000000"}},
				}, nil
			default:
				return &staticRows{cols: []string{"v"}}, nil
			}
		},
	}

	db := openMockPG(t, st)
	ledger := aijudge.NewPostgresSpendLedger(db, aijudge.DefaultSpendPolicy())

	// 1. Reserve after expired timed pause clears persisted pause state!
	res, err := ledger.Reserve(context.Background(), aijudge.ReserveSpendRequest{
		ItemID: "it_1", Spec: aijudge.DefaultPanel[0], ReservedUSD: 0.2, Now: now,
	})
	if err != nil || res.Refused {
		t.Fatalf("Reserve after expired pause: %+v err=%v", res, err)
	}
	ks, err := ledger.KillSwitch(context.Background())
	if err != nil || ks.Paused {
		t.Fatalf("expected Postgres KillSwitch to report Paused=false after expired pause cleared, got %+v err=%v", ks, err)
	}

	// 2. Settle: unknown ID -> ErrCallNotFound
	if err := ledger.Settle(context.Background(), "call_missing", aijudge.SpendSettlement{Status: "ok", CostUSD: 0.01}); !errors.Is(err, aijudge.ErrCallNotFound) {
		t.Fatalf("expected ErrCallNotFound, got %v", err)
	}
	// 3. Settle: idempotent retry on already-settled record -> nil
	if err := ledger.Settle(context.Background(), "call_done", aijudge.SpendSettlement{Status: "ok", InTokens: 100, OutTokens: 50, CostUSD: 0.05, LatencyMs: 120}); err != nil {
		t.Fatalf("expected idempotent retry to succeed, got %v", err)
	}
	// 4. Settle: conflicting retry -> ErrSettlementConflict
	if err := ledger.Settle(context.Background(), "call_done", aijudge.SpendSettlement{Status: "ok", InTokens: 100, OutTokens: 50, CostUSD: 0.09, LatencyMs: 120}); !errors.Is(err, aijudge.ErrSettlementConflict) {
		t.Fatalf("expected ErrSettlementConflict, got %v", err)
	}
	// 5. Settle: normal reserved -> ok transition succeeds
	if err := ledger.Settle(context.Background(), "call_reserved", aijudge.SpendSettlement{Status: "ok", InTokens: 10, OutTokens: 5, CostUSD: 0.01, LatencyMs: 50}); err != nil {
		t.Fatalf("expected reserved->ok settle to succeed, got %v", err)
	}
}

func TestPostgresSlotStoreRowsErrCapacityAndSingleQueryAvailability(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	day := aijudge.AddDays(aijudge.UTCDay(now), 2)

	// 1. rows.Err() returned during Reserve aborts without committing.
	simErr := errors.New("simulated wire error mid-stream")
	stErr := &pgMockState{
		queryFn: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			if strings.Contains(q, "from ai_judge_days") {
				return &staticRows{cols: []string{"slot_capacity", "finalized_at"}, rows: [][]driver.Value{{int64(5), nil}}}, nil
			}
			if strings.Contains(q, "select user_id, domain") {
				return &errAfterRowRows{
					cols: []string{"user_id", "domain", "day", "created_at"},
					row:  []driver.Value{"u_other", "other.example.com", day, now},
					err:  simErr,
				}, nil
			}
			return &staticRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}, nil
		},
	}
	storeErr := aijudge.NewPostgresSlotStore(openMockPG(t, stErr), 15, aijudge.DefaultAbusePolicy())
	if _, err := storeErr.Reserve(context.Background(), aijudge.SlotReservationRequest{
		UserID: "u1", Domain: "a.example.com", ItemID: "i1", Day: day, Now: now,
	}); !errors.Is(err, simErr) {
		t.Fatalf("expected rows.Err() %v, got %v", simErr, err)
	}
	if stErr.commits != 0 {
		t.Fatalf("transaction must not commit on rows.Err(), commits=%d", stErr.commits)
	}

	// 2. Persisted capacity 5 < constructor default 15 is honored in Reserve & single-query Availability (31 days = 1 query).
	days31 := aijudge.ParseMonthKey("2026-12")
	var availQueries atomic.Int32
	stCap := &pgMockState{
		queryFn: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			switch {
			case strings.Contains(q, "with requested"):
				availQueries.Add(1)
				rows := make([][]driver.Value, 0, len(days31))
				for _, d := range days31 {
					rows = append(rows, []driver.Value{d, int64(5), nil, int64(2)})
				}
				return &staticRows{
					cols: []string{"day_str", "slot_capacity", "finalized_at", "taken"},
					rows: rows,
				}, nil
			case strings.Contains(q, "from ai_judge_days"):
				return &staticRows{cols: []string{"slot_capacity", "finalized_at"}, rows: [][]driver.Value{{int64(5), nil}}}, nil
			case strings.Contains(q, "select count(*)"):
				return &staticRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(5)}}}, nil
			default:
				return &staticRows{cols: []string{"user_id", "domain", "day", "created_at"}}, nil
			}
		},
	}
	storeCap := aijudge.NewPostgresSlotStore(openMockPG(t, stCap), 15, aijudge.DefaultAbusePolicy())
	avail, err := storeCap.Availability(context.Background(), days31, now)
	if err != nil {
		t.Fatalf("Availability: %v", err)
	}
	if availQueries.Load() != 1 {
		t.Fatalf("31-day Availability executed %d queries, want 1", availQueries.Load())
	}
	if len(avail) != 31 || avail[0].Day != "2026-12-01" || avail[30].Day != "2026-12-31" || avail[0].Capacity != 5 || avail[0].Left != 3 {
		t.Fatalf("unexpected Availability result: len=%d first=%+v last=%+v", len(avail), avail[0], avail[len(avail)-1])
	}

	// Reserve when taken==5 and persisted capacity==5 (constructor default 15) must say sold out!
	resFull, err := storeCap.Reserve(context.Background(), aijudge.SlotReservationRequest{
		UserID: "u_full", Domain: "full.example.com", ItemID: "i_full", Day: day, Now: now, SkipAbuse: true,
	})
	if err != nil || resFull.OK || !strings.Contains(resFull.Error, "sold out") {
		t.Fatalf("expected sold out for persisted capacity 5, got %+v err=%v", resFull, err)
	}
}
