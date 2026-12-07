package aijudge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"
)

// SpendPolicy defines hard USD spend ceilings enforced before every judge call.
type SpendPolicy struct {
	DailyCapUSD   float64 `json:"dailyCapUsd"`
	MonthlyCapUSD float64 `json:"monthlyCapUsd"`
	PerItemCapUSD float64 `json:"perItemCapUsd"`
}

// DefaultSpendPolicy returns conservative default spend caps.
func DefaultSpendPolicy() SpendPolicy {
	return SpendPolicy{
		DailyCapUSD:   25.0,
		MonthlyCapUSD: 250.0,
		PerItemCapUSD: 0.50,
	}
}

// KillSwitchState records whether judging is currently paused and when it may auto-resume.
type KillSwitchState struct {
	Paused      bool       `json:"paused"`
	Reason      string     `json:"reason,omitempty"`
	PausedUntil *time.Time `json:"pausedUntil,omitempty"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

// JudgingGate reports whether judging is permitted right now.
type JudgingGate struct {
	Open   bool   `json:"open"`
	Reason string `json:"reason,omitempty"`
}

// EvaluateGate checks the enabled flag, kill-switch pause state, and auto-resume timestamp.
func EvaluateGate(enabled bool, state KillSwitchState, now time.Time) JudgingGate {
	if !enabled {
		return JudgingGate{Open: false, Reason: "env_disabled"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if state.Paused {
		if state.PausedUntil != nil && !now.Before(*state.PausedUntil) {
			return JudgingGate{Open: true}
		}
		reason := state.Reason
		if reason == "" {
			reason = "paused"
		}
		return JudgingGate{Open: false, Reason: reason}
	}
	return JudgingGate{Open: true}
}

// ReserveSpendRequest requests an atomic worst-case spend reservation before calling a judge model.
type ReserveSpendRequest struct {
	ItemID      string
	Spec        JudgeSpec
	Purpose     string
	ReservedUSD float64 // if <= 0, defaults to MaxCallCost(Spec)
	Now         time.Time
}

// SpendReservation is the outcome of Reserve.
type SpendReservation struct {
	CallID         string
	ReservedUSD    float64
	Refused        bool
	RefusedReason  string
	TriggeredPause bool
	PauseReason    string
}

// SpendSettlement records final actual token usage and cost after a judge call completes.
type SpendSettlement struct {
	Status    string // "ok" or "error"
	InTokens  int
	OutTokens int
	CostUSD   float64
	LatencyMs int
	Error     string
}

// SpendSummary reports today's and this month's total reserved/settled AI spend.
type SpendSummary struct {
	TodayUSD   float64 `json:"todayUsd"`
	MonthUSD   float64 `json:"monthUsd"`
	TodayCalls int     `json:"todayCalls"`
}

// SpendLedger atomically enforces daily, monthly, and per-item USD budgets with
// automatic kill-switch pausing when daily or monthly caps are reached.
type SpendLedger interface {
	Reserve(ctx context.Context, req ReserveSpendRequest) (SpendReservation, error)
	Settle(ctx context.Context, callID string, settlement SpendSettlement) error
	Summary(ctx context.Context, now time.Time) (SpendSummary, error)
	KillSwitch(ctx context.Context) (KillSwitchState, error)
	SetPaused(ctx context.Context, paused bool, reason string, until *time.Time, now time.Time) (KillSwitchState, error)
}

type spendRecord struct {
	id          string
	itemID      string
	judge       string
	model       string
	purpose     string
	status      string
	reservedUSD float64
	costUSD     float64
	inTokens    int
	outTokens   int
	latencyMs   int
	errMsg      string
	utcDay      string
	createdAt   time.Time
}

func (r spendRecord) effectiveCost() float64 {
	if r.status == "reserved" {
		return r.reservedUSD
	}
	return r.costUSD
}

// MemorySpendLedger is a thread-safe in-memory SpendLedger enforcing per-item,
// daily, and monthly spend ceilings with automatic kill-switch pause.
type MemorySpendLedger struct {
	mu      sync.Mutex
	policy  SpendPolicy
	state   KillSwitchState
	records map[string]*spendRecord
}

// NewMemorySpendLedger creates an in-memory SpendLedger with policy.
func NewMemorySpendLedger(policy SpendPolicy) *MemorySpendLedger {
	if policy.DailyCapUSD <= 0 && policy.MonthlyCapUSD <= 0 && policy.PerItemCapUSD <= 0 {
		policy = DefaultSpendPolicy()
	}
	return &MemorySpendLedger{
		policy:  policy,
		records: make(map[string]*spendRecord),
	}
}

// Reserve atomically checks kill-switch state and per-item/daily/monthly caps,
// automatically pausing judging when daily (until next UTC day) or monthly
// (indefinitely) caps would be exceeded.
func (l *MemorySpendLedger) Reserve(_ context.Context, req ReserveSpendRequest) (SpendReservation, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	reserved := req.ReservedUSD
	if reserved <= 0 {
		reserved = MaxCallCost(req.Spec)
	}
	today := UTCDay(now)
	monthPrefix := MonthKey(today)

	l.mu.Lock()
	defer l.mu.Unlock()

	if gate := EvaluateGate(true, l.state, now); !gate.Open {
		return SpendReservation{
			Refused:       true,
			RefusedReason: "judging paused: " + gate.Reason,
		}, nil
	}
	// Auto-clear expired pause window when now >= PausedUntil.
	if l.state.Paused && l.state.PausedUntil != nil && !now.Before(*l.state.PausedUntil) {
		l.state = KillSwitchState{Paused: false, UpdatedAt: now}
	}

	var todaySum, monthSum, itemSum float64
	for _, r := range l.records {
		c := r.effectiveCost()
		if r.utcDay == today {
			todaySum += c
		}
		if strings.HasPrefix(r.utcDay, monthPrefix) {
			monthSum += c
		}
		if r.itemID == req.ItemID {
			itemSum += c
		}
	}

	if l.policy.PerItemCapUSD > 0 && itemSum+reserved > l.policy.PerItemCapUSD {
		return SpendReservation{
			Refused:       true,
			RefusedReason: fmt.Sprintf("per-item AI cap ($%.4f) exceeded", l.policy.PerItemCapUSD),
		}, nil
	}
	if l.policy.DailyCapUSD > 0 && todaySum+reserved > l.policy.DailyCapUSD {
		nextDay := CutoffOf(today).Add(time.Second)
		l.state = KillSwitchState{
			Paused:      true,
			Reason:      "daily_cap",
			PausedUntil: &nextDay,
			UpdatedAt:   now,
		}
		return SpendReservation{
			Refused:        true,
			RefusedReason:  "daily AI cap reached",
			TriggeredPause: true,
			PauseReason:    "daily_cap",
		}, nil
	}
	if l.policy.MonthlyCapUSD > 0 && monthSum+reserved > l.policy.MonthlyCapUSD {
		l.state = KillSwitchState{
			Paused:      true,
			Reason:      "monthly_cap",
			PausedUntil: nil,
			UpdatedAt:   now,
		}
		return SpendReservation{
			Refused:        true,
			RefusedReason:  "monthly AI cap reached",
			TriggeredPause: true,
			PauseReason:    "monthly_cap",
		}, nil
	}

	id := newRandomID("call")
	l.records[id] = &spendRecord{
		id:          id,
		itemID:      req.ItemID,
		judge:       req.Spec.Key,
		model:       req.Spec.Model,
		purpose:     req.Purpose,
		status:      "reserved",
		reservedUSD: reserved,
		utcDay:      today,
		createdAt:   now,
	}
	return SpendReservation{
		CallID:      id,
		ReservedUSD: reserved,
	}, nil
}

// Settle updates a reserved call record with actual cost, tokens, latency, and status.
func (l *MemorySpendLedger) Settle(_ context.Context, callID string, s SpendSettlement) error {
	if callID == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.records[callID]
	if !ok {
		return nil
	}
	status := s.Status
	if status == "" {
		status = "ok"
	}
	rec.status = status
	rec.inTokens = s.InTokens
	rec.outTokens = s.OutTokens
	rec.costUSD = s.CostUSD
	rec.latencyMs = s.LatencyMs
	rec.errMsg = truncateText(s.Error, 500)
	return nil
}

// Summary computes today's and this month's total reserved/settled AI spend.
func (l *MemorySpendLedger) Summary(_ context.Context, now time.Time) (SpendSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := UTCDay(now)
	monthPrefix := MonthKey(today)

	l.mu.Lock()
	defer l.mu.Unlock()

	var sum SpendSummary
	for _, r := range l.records {
		c := r.effectiveCost()
		if r.utcDay == today {
			sum.TodayUSD += c
			sum.TodayCalls++
		}
		if strings.HasPrefix(r.utcDay, monthPrefix) {
			sum.MonthUSD += c
		}
	}
	return sum, nil
}

// KillSwitch returns the current pause state.
func (l *MemorySpendLedger) KillSwitch(_ context.Context) (KillSwitchState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state, nil
}

// SetPaused updates the kill switch manually.
func (l *MemorySpendLedger) SetPaused(_ context.Context, paused bool, reason string, until *time.Time, now time.Time) (KillSwitchState, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !paused {
		reason = ""
		until = nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = KillSwitchState{
		Paused:      paused,
		Reason:      reason,
		PausedUntil: until,
		UpdatedAt:   now.UTC(),
	}
	return l.state, nil
}

// PostgresSpendSchemaSQL defines the PostgreSQL tables used by PostgresSpendLedger.
const PostgresSpendSchemaSQL = `
CREATE TABLE IF NOT EXISTS ai_judge_settings (
	id TEXT PRIMARY KEY,
	daily_ai_cap_usd DOUBLE PRECISION NOT NULL DEFAULT 25,
	monthly_ai_cap_usd DOUBLE PRECISION NOT NULL DEFAULT 250,
	per_item_cap_usd DOUBLE PRECISION NOT NULL DEFAULT 0.5,
	judging_paused BOOLEAN NOT NULL DEFAULT FALSE,
	judging_paused_reason TEXT,
	judging_paused_until TIMESTAMPTZ,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ai_judge_calls (
	id TEXT PRIMARY KEY,
	item_id TEXT NOT NULL,
	judge TEXT NOT NULL,
	model TEXT NOT NULL,
	purpose TEXT NOT NULL,
	status TEXT NOT NULL,
	reserved_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
	cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
	in_tokens INTEGER NOT NULL DEFAULT 0,
	out_tokens INTEGER NOT NULL DEFAULT 0,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	error TEXT,
	utc_day TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS ai_judge_calls_day_idx ON ai_judge_calls (utc_day);
CREATE INDEX IF NOT EXISTS ai_judge_calls_item_idx ON ai_judge_calls (item_id);
`

// PostgresSpendLedger is a *sql.DB PostgreSQL SpendLedger adapter using
// transaction-scoped pg_advisory_xact_lock serialization.
type PostgresSpendLedger struct {
	db            *sql.DB
	defaultPolicy SpendPolicy
}

// NewPostgresSpendLedger constructs a PostgresSpendLedger backed by db.
func NewPostgresSpendLedger(db *sql.DB, defaultPolicy SpendPolicy) *PostgresSpendLedger {
	if defaultPolicy.DailyCapUSD <= 0 && defaultPolicy.MonthlyCapUSD <= 0 && defaultPolicy.PerItemCapUSD <= 0 {
		defaultPolicy = DefaultSpendPolicy()
	}
	return &PostgresSpendLedger{db: db, defaultPolicy: defaultPolicy}
}

func (l *PostgresSpendLedger) Reserve(ctx context.Context, req ReserveSpendRequest) (SpendReservation, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	reserved := req.ReservedUSD
	if reserved <= 0 {
		reserved = MaxCallCost(req.Spec)
	}
	today := UTCDay(now)
	monthPrefix := MonthKey(today) + "%"

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return SpendReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockKey("spend", "global")); err != nil {
		return SpendReservation{}, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO ai_judge_settings (id, daily_ai_cap_usd, monthly_ai_cap_usd, per_item_cap_usd, updated_at)
		VALUES ('global', $1, $2, $3, $4)
		ON CONFLICT (id) DO NOTHING
	`, l.defaultPolicy.DailyCapUSD, l.defaultPolicy.MonthlyCapUSD, l.defaultPolicy.PerItemCapUSD, now)
	if err != nil {
		return SpendReservation{}, err
	}

	var dailyCap, monthlyCap, perItemCap float64
	var paused bool
	var pausedReason sql.NullString
	var pausedUntil sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		SELECT daily_ai_cap_usd, monthly_ai_cap_usd, per_item_cap_usd, judging_paused, judging_paused_reason, judging_paused_until
		FROM ai_judge_settings WHERE id = 'global' FOR UPDATE
	`).Scan(&dailyCap, &monthlyCap, &perItemCap, &paused, &pausedReason, &pausedUntil); err != nil {
		return SpendReservation{}, err
	}

	ks := KillSwitchState{Paused: paused, Reason: pausedReason.String}
	if pausedUntil.Valid {
		t := pausedUntil.Time.UTC()
		ks.PausedUntil = &t
	}
	if gate := EvaluateGate(true, ks, now); !gate.Open {
		return SpendReservation{Refused: true, RefusedReason: "judging paused: " + gate.Reason}, nil
	}

	var todaySum, monthSum, itemSum float64
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN utc_day = $1 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0)::float8,
			COALESCE(SUM(CASE WHEN utc_day LIKE $2 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0)::float8,
			COALESCE(SUM(CASE WHEN item_id = $3 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0)::float8
		FROM ai_judge_calls
	`, today, monthPrefix, req.ItemID).Scan(&todaySum, &monthSum, &itemSum); err != nil {
		return SpendReservation{}, err
	}

	if perItemCap > 0 && itemSum+reserved > perItemCap {
		return SpendReservation{
			Refused:       true,
			RefusedReason: fmt.Sprintf("per-item AI cap ($%.4f) exceeded", perItemCap),
		}, nil
	}
	if dailyCap > 0 && todaySum+reserved > dailyCap {
		nextDay := CutoffOf(today).Add(time.Second)
		_, _ = tx.ExecContext(ctx, `
			UPDATE ai_judge_settings
			SET judging_paused = true, judging_paused_reason = $1, judging_paused_until = $2, updated_at = $3
			WHERE id = 'global'
		`, "daily_cap", nextDay, now)
		if err := tx.Commit(); err != nil {
			return SpendReservation{}, err
		}
		return SpendReservation{
			Refused:        true,
			RefusedReason:  "daily AI cap reached",
			TriggeredPause: true,
			PauseReason:    "daily_cap",
		}, nil
	}
	if monthlyCap > 0 && monthSum+reserved > monthlyCap {
		_, _ = tx.ExecContext(ctx, `
			UPDATE ai_judge_settings
			SET judging_paused = true, judging_paused_reason = $1, judging_paused_until = NULL, updated_at = $2
			WHERE id = 'global'
		`, "monthly_cap", now)
		if err := tx.Commit(); err != nil {
			return SpendReservation{}, err
		}
		return SpendReservation{
			Refused:        true,
			RefusedReason:  "monthly AI cap reached",
			TriggeredPause: true,
			PauseReason:    "monthly_cap",
		}, nil
	}

	callID := newRandomID("call")
	_, err = tx.ExecContext(ctx, `
		INSERT INTO ai_judge_calls (id, item_id, judge, model, purpose, status, reserved_usd, cost_usd, in_tokens, out_tokens, utc_day, created_at)
		VALUES ($1, $2, $3, $4, $5, 'reserved', $6, 0, 0, 0, $7, $8)
	`, callID, req.ItemID, req.Spec.Key, req.Spec.Model, req.Purpose, reserved, today, now)
	if err != nil {
		return SpendReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return SpendReservation{}, err
	}
	return SpendReservation{CallID: callID, ReservedUSD: reserved}, nil
}

func (l *PostgresSpendLedger) Settle(ctx context.Context, callID string, s SpendSettlement) error {
	if callID == "" {
		return nil
	}
	var errArg any
	if s.Error != "" {
		errArg = truncateText(s.Error, 500)
	}
	status := s.Status
	if status == "" {
		status = "ok"
	}
	_, err := l.db.ExecContext(ctx, `
		UPDATE ai_judge_calls
		SET status = $1, in_tokens = $2, out_tokens = $3, cost_usd = $4, latency_ms = $5, error = $6
		WHERE id = $7
	`, status, s.InTokens, s.OutTokens, s.CostUSD, s.LatencyMs, errArg, callID)
	return err
}

func (l *PostgresSpendLedger) Summary(ctx context.Context, now time.Time) (SpendSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := UTCDay(now)
	monthPrefix := MonthKey(today) + "%"
	var sum SpendSummary
	err := l.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN utc_day = $1 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0)::float8,
			COALESCE(SUM(CASE WHEN utc_day LIKE $2 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0)::float8,
			COALESCE(COUNT(*) FILTER (WHERE utc_day = $1), 0)::int
		FROM ai_judge_calls
	`, today, monthPrefix).Scan(&sum.TodayUSD, &sum.MonthUSD, &sum.TodayCalls)
	return sum, err
}

func (l *PostgresSpendLedger) KillSwitch(ctx context.Context) (KillSwitchState, error) {
	var paused bool
	var reason sql.NullString
	var until sql.NullTime
	var updatedAt time.Time
	err := l.db.QueryRowContext(ctx, `
		SELECT judging_paused, judging_paused_reason, judging_paused_until, updated_at
		FROM ai_judge_settings WHERE id = 'global'
	`).Scan(&paused, &reason, &until, &updatedAt)
	if err == sql.ErrNoRows {
		return KillSwitchState{}, nil
	}
	if err != nil {
		return KillSwitchState{}, err
	}
	st := KillSwitchState{Paused: paused, Reason: reason.String, UpdatedAt: updatedAt}
	if until.Valid {
		t := until.Time.UTC()
		st.PausedUntil = &t
	}
	return st, nil
}

func (l *PostgresSpendLedger) SetPaused(ctx context.Context, paused bool, reason string, until *time.Time, now time.Time) (KillSwitchState, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var reasonArg any
	var untilArg any
	if paused {
		if reason != "" {
			reasonArg = reason
		}
		if until != nil {
			t := until.UTC()
			untilArg = t
		}
	} else {
		reason = ""
		until = nil
	}
	_, err := l.db.ExecContext(ctx, `
		INSERT INTO ai_judge_settings (id, daily_ai_cap_usd, monthly_ai_cap_usd, per_item_cap_usd, judging_paused, judging_paused_reason, judging_paused_until, updated_at)
		VALUES ('global', $1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE SET
			judging_paused = EXCLUDED.judging_paused,
			judging_paused_reason = EXCLUDED.judging_paused_reason,
			judging_paused_until = EXCLUDED.judging_paused_until,
			updated_at = EXCLUDED.updated_at
	`, l.defaultPolicy.DailyCapUSD, l.defaultPolicy.MonthlyCapUSD, l.defaultPolicy.PerItemCapUSD, paused, reasonArg, untilArg, now.UTC())
	if err != nil {
		return KillSwitchState{}, err
	}
	return KillSwitchState{
		Paused:      paused,
		Reason:      reason,
		PausedUntil: until,
		UpdatedAt:   now.UTC(),
	}, nil
}

func advisoryLockKey(prefix, val string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix + ":" + strings.ToLower(val)))
	return int64(h.Sum64())
}

func newRandomID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func truncateText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max]
}
