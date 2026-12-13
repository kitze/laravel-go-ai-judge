package aijudge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	nanosPerUSD int64 = 1_000_000_000

	memorySpendRetentionDays      = 35
	memorySpendCounterRetainDays  = 65
	memorySpendMaxSettledRetained = 4096
)

var (
	// ErrCallNotFound is returned when settling an unknown spend call ID.
	ErrCallNotFound = errors.New("aijudge: spend call not found")
	// ErrSettlementConflict is returned when attempting to overwrite an
	// already-settled spend call with conflicting values.
	ErrSettlementConflict = errors.New("aijudge: conflicting settlement for already-settled call")
	// ErrInvalidSettlement is returned when a SpendSettlement contains an
	// unrecognized status or negative/non-finite telemetry.
	ErrInvalidSettlement = errors.New("aijudge: invalid spend settlement")
)

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func cloneKillSwitchState(st KillSwitchState) KillSwitchState {
	st.PausedUntil = cloneTime(st.PausedUntil)
	return st
}

func parseDecimalToNanos(raw string, roundUp bool) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("aijudge: empty monetary value")
	}
	if strings.HasPrefix(s, "-") {
		return 0, errors.New("aijudge: negative monetary value")
	}
	s = strings.TrimPrefix(s, "+")
	if strings.ContainsAny(s, "eE") {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, err
		}
		return usdToNanos(f, roundUp)
	}
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if hasDot && strings.Contains(fracPart, ".") {
		return 0, fmt.Errorf("aijudge: invalid monetary value %q", raw)
	}
	if intPart == "" {
		intPart = "0"
	}
	whole, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil || whole < 0 {
		return 0, fmt.Errorf("aijudge: invalid monetary value %q", raw)
	}
	if whole > math.MaxInt64/nanosPerUSD {
		return 0, fmt.Errorf("aijudge: monetary value overflow %q", raw)
	}
	var frac int64
	if fracPart != "" {
		for i := 0; i < len(fracPart); i++ {
			if fracPart[i] < '0' || fracPart[i] > '9' {
				return 0, fmt.Errorf("aijudge: invalid monetary value %q", raw)
			}
		}
		if len(fracPart) <= 9 {
			padded := fracPart + strings.Repeat("0", 9-len(fracPart))
			frac, err = strconv.ParseInt(padded, 10, 64)
			if err != nil {
				return 0, err
			}
		} else {
			head := fracPart[:9]
			tail := fracPart[9:]
			frac, err = strconv.ParseInt(head, 10, 64)
			if err != nil {
				return 0, err
			}
			if roundUp {
				if strings.Trim(tail, "0") != "" {
					frac++
				}
			} else if tail[0] >= '5' {
				frac++
			}
		}
	}
	total := whole * nanosPerUSD
	if frac > math.MaxInt64-total {
		return 0, fmt.Errorf("aijudge: monetary value overflow %q", raw)
	}
	return total + frac, nil
}

func usdToNanos(v float64, roundUp bool) (int64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("aijudge: invalid USD amount %v", v)
	}
	if v == 0 {
		return 0, nil
	}
	return parseDecimalToNanos(strconv.FormatFloat(v, 'f', -1, 64), roundUp)
}

func nanosToUSD(n int64) float64 {
	return float64(n) / float64(nanosPerUSD)
}

type nanoUSD int64

func (n *nanoUSD) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*n = 0
		return nil
	case int64:
		if v < 0 || v > math.MaxInt64/nanosPerUSD {
			return fmt.Errorf("aijudge: invalid monetary int64 %d", v)
		}
		*n = nanoUSD(v * nanosPerUSD)
		return nil
	case float64:
		parsed, err := usdToNanos(v, false)
		if err != nil {
			return err
		}
		*n = nanoUSD(parsed)
		return nil
	case string:
		parsed, err := parseDecimalToNanos(v, false)
		if err != nil {
			return err
		}
		*n = nanoUSD(parsed)
		return nil
	case []byte:
		parsed, err := parseDecimalToNanos(string(v), false)
		if err != nil {
			return err
		}
		*n = nanoUSD(parsed)
		return nil
	default:
		return fmt.Errorf("aijudge: unsupported monetary scan type %T", src)
	}
}

func resolveReservedNanos(req ReserveSpendRequest) (int64, float64, error) {
	if math.IsNaN(req.ReservedUSD) || math.IsInf(req.ReservedUSD, 0) || req.ReservedUSD < 0 {
		return 0, 0, fmt.Errorf("aijudge: invalid reserved USD %v", req.ReservedUSD)
	}
	reserved := req.ReservedUSD
	if reserved == 0 {
		cost, err := (CallBudget{}).MaxCallCost(req.Spec, 0)
		if err != nil {
			return 0, 0, err
		}
		reserved = cost
	}
	nanos, err := usdToNanos(reserved, true)
	if err != nil {
		return 0, 0, err
	}
	return nanos, nanosToUSD(nanos), nil
}

type normalizedSettlement struct {
	status      string
	inTokens    int
	outTokens   int
	costNanos   int64
	costUnknown bool
	latencyMs   int
	errMsg      string
}

func normalizeSettlement(s SpendSettlement) (normalizedSettlement, error) {
	status := strings.TrimSpace(s.Status)
	if status == "" {
		status = "ok"
	}
	if status != "ok" && status != "error" {
		return normalizedSettlement{}, fmt.Errorf("%w: unsupported status %q", ErrInvalidSettlement, s.Status)
	}
	if s.InTokens < 0 || s.OutTokens < 0 || s.LatencyMs < 0 {
		return normalizedSettlement{}, fmt.Errorf("%w: negative token or latency telemetry", ErrInvalidSettlement)
	}
	costNanos, err := usdToNanos(s.CostUSD, false)
	if err != nil {
		return normalizedSettlement{}, fmt.Errorf("%w: %v", ErrInvalidSettlement, err)
	}
	return normalizedSettlement{
		status:      status,
		inTokens:    s.InTokens,
		outTokens:   s.OutTokens,
		costNanos:   costNanos,
		costUnknown: s.CostUnknown,
		latencyMs:   s.LatencyMs,
		errMsg:      truncateText(s.Error, 500),
	}, nil
}

func monthDateRange(utcDay string) (start, nextStart string) {
	t, err := time.Parse("2006-01-02", utcDay)
	if err != nil {
		m := MonthKey(utcDay)
		return m + "-01", m + "-32"
	}
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	next := first.AddDate(0, 1, 0)
	return first.Format("2006-01-02"), next.Format("2006-01-02")
}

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
	Status      string // "ok" or "error"
	InTokens    int
	OutTokens   int
	CostUSD     float64
	CostUnknown bool
	LatencyMs   int
	Error       string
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
	id            string
	itemID        string
	judge         string
	model         string
	purpose       string
	status        string
	reservedNanos int64
	costNanos     int64
	costUnknown   bool
	inTokens      int
	outTokens     int
	latencyMs     int
	errMsg        string
	utcDay        string
	createdAt     time.Time
	settledAt     time.Time
}

// MemorySpendLedger is a thread-safe in-memory SpendLedger enforcing per-item,
// daily, and monthly spend ceilings with automatic kill-switch pause.
type MemorySpendLedger struct {
	mu              sync.Mutex
	policy          SpendPolicy
	dailyCapNanos   int64
	monthlyCapNanos int64
	perItemCapNanos int64
	state           KillSwitchState
	records         map[string]*spendRecord
	dayNanos        map[string]int64
	dayCalls        map[string]int
	monthNanos      map[string]int64
	itemNanos       map[string]int64
	itemLastDay     map[string]string
	itemActive      map[string]int
}

// NewMemorySpendLedger creates an in-memory SpendLedger with policy.
func NewMemorySpendLedger(policy SpendPolicy) *MemorySpendLedger {
	if policy.DailyCapUSD <= 0 && policy.MonthlyCapUSD <= 0 && policy.PerItemCapUSD <= 0 {
		policy = DefaultSpendPolicy()
	}
	dailyNanos, _ := usdToNanos(max(0, policy.DailyCapUSD), false)
	monthlyNanos, _ := usdToNanos(max(0, policy.MonthlyCapUSD), false)
	perItemNanos, _ := usdToNanos(max(0, policy.PerItemCapUSD), false)
	return &MemorySpendLedger{
		policy:          policy,
		dailyCapNanos:   dailyNanos,
		monthlyCapNanos: monthlyNanos,
		perItemCapNanos: perItemNanos,
		records:         make(map[string]*spendRecord),
		dayNanos:        make(map[string]int64),
		dayCalls:        make(map[string]int),
		monthNanos:      make(map[string]int64),
		itemNanos:       make(map[string]int64),
		itemLastDay:     make(map[string]string),
		itemActive:      make(map[string]int),
	}
}

func (l *MemorySpendLedger) compactLocked(today string) {
	recordCutoff := AddDays(today, -memorySpendRetentionDays)
	counterCutoff := AddDays(today, -memorySpendCounterRetainDays)
	monthCutoff := MonthKey(AddDays(today, -400))

	activeDays := make(map[string]struct{})
	activeMonths := make(map[string]struct{})
	settledCount := 0
	for id, r := range l.records {
		if r.status == "reserved" {
			activeDays[r.utcDay] = struct{}{}
			activeMonths[MonthKey(r.utcDay)] = struct{}{}
			continue
		}
		if r.utcDay < recordCutoff {
			delete(l.records, id)
			continue
		}
		settledCount++
	}
	if settledCount > memorySpendMaxSettledRetained {
		settled := make([]*spendRecord, 0, settledCount)
		for _, r := range l.records {
			if r.status != "reserved" {
				settled = append(settled, r)
			}
		}
		sort.Slice(settled, func(i, j int) bool {
			if !settled[i].createdAt.Equal(settled[j].createdAt) {
				return settled[i].createdAt.Before(settled[j].createdAt)
			}
			return settled[i].id < settled[j].id
		})
		toRemove := len(settled) - memorySpendMaxSettledRetained
		for i := 0; i < toRemove; i++ {
			delete(l.records, settled[i].id)
		}
	}

	for d := range l.dayNanos {
		if d < counterCutoff {
			if _, keep := activeDays[d]; !keep {
				delete(l.dayNanos, d)
				delete(l.dayCalls, d)
			}
		}
	}
	for m := range l.monthNanos {
		if m < monthCutoff {
			if _, keep := activeMonths[m]; !keep {
				delete(l.monthNanos, m)
			}
		}
	}
	for itemID, lastDay := range l.itemLastDay {
		if lastDay < counterCutoff && l.itemActive[itemID] == 0 {
			delete(l.itemNanos, itemID)
			delete(l.itemLastDay, itemID)
			delete(l.itemActive, itemID)
		}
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
	reservedNanos, reservedUSD, err := resolveReservedNanos(req)
	if err != nil {
		return SpendReservation{}, err
	}
	today := UTCDay(now)
	monthKey := MonthKey(today)

	l.mu.Lock()
	defer l.mu.Unlock()

	l.compactLocked(today)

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

	todaySum := l.dayNanos[today]
	monthSum := l.monthNanos[monthKey]
	itemSum := l.itemNanos[req.ItemID]

	if l.perItemCapNanos > 0 && itemSum+reservedNanos > l.perItemCapNanos {
		return SpendReservation{
			Refused:       true,
			RefusedReason: fmt.Sprintf("per-item AI cap ($%.4f) exceeded", l.policy.PerItemCapUSD),
		}, nil
	}
	if l.dailyCapNanos > 0 && todaySum+reservedNanos > l.dailyCapNanos {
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
	if l.monthlyCapNanos > 0 && monthSum+reservedNanos > l.monthlyCapNanos {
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
		id:            id,
		itemID:        req.ItemID,
		judge:         req.Spec.Key,
		model:         req.Spec.Model,
		purpose:       req.Purpose,
		status:        "reserved",
		reservedNanos: reservedNanos,
		utcDay:        today,
		createdAt:     now,
	}
	l.dayNanos[today] += reservedNanos
	l.dayCalls[today]++
	l.monthNanos[monthKey] += reservedNanos
	l.itemNanos[req.ItemID] += reservedNanos
	if l.itemLastDay[req.ItemID] < today {
		l.itemLastDay[req.ItemID] = today
	}
	l.itemActive[req.ItemID]++

	return SpendReservation{
		CallID:      id,
		ReservedUSD: reservedUSD,
	}, nil
}

// Settle updates a reserved call record with actual cost, tokens, latency, and status.
// Re-settling an already-settled call with identical values is idempotent;
// conflicting values return ErrSettlementConflict, and unknown IDs return ErrCallNotFound.
func (l *MemorySpendLedger) Settle(_ context.Context, callID string, s SpendSettlement) error {
	if strings.TrimSpace(callID) == "" {
		return ErrCallNotFound
	}
	norm, err := normalizeSettlement(s)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.records[callID]
	if !ok {
		return ErrCallNotFound
	}
	if rec.status != "reserved" {
		if rec.status == norm.status &&
			rec.inTokens == norm.inTokens &&
			rec.outTokens == norm.outTokens &&
			rec.costNanos == norm.costNanos &&
			rec.costUnknown == norm.costUnknown &&
			rec.latencyMs == norm.latencyMs &&
			rec.errMsg == norm.errMsg {
			return nil
		}
		return ErrSettlementConflict
	}
	delta := norm.costNanos - rec.reservedNanos
	l.dayNanos[rec.utcDay] += delta
	l.monthNanos[MonthKey(rec.utcDay)] += delta
	l.itemNanos[rec.itemID] += delta
	if l.itemActive[rec.itemID] > 0 {
		l.itemActive[rec.itemID]--
	}

	rec.status = norm.status
	rec.inTokens = norm.inTokens
	rec.outTokens = norm.outTokens
	rec.costNanos = norm.costNanos
	rec.costUnknown = norm.costUnknown
	rec.latencyMs = norm.latencyMs
	rec.errMsg = norm.errMsg
	rec.settledAt = time.Now().UTC()
	return nil
}

// Summary computes today's and this month's total reserved/settled AI spend.
func (l *MemorySpendLedger) Summary(_ context.Context, now time.Time) (SpendSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := UTCDay(now)
	monthKey := MonthKey(today)

	l.mu.Lock()
	defer l.mu.Unlock()

	return SpendSummary{
		TodayUSD:   nanosToUSD(l.dayNanos[today]),
		MonthUSD:   nanosToUSD(l.monthNanos[monthKey]),
		TodayCalls: l.dayCalls[today],
	}, nil
}

// KillSwitch returns a defensive copy of the current pause state.
func (l *MemorySpendLedger) KillSwitch(_ context.Context) (KillSwitchState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return cloneKillSwitchState(l.state), nil
}

// SetPaused updates the kill switch manually.
func (l *MemorySpendLedger) SetPaused(_ context.Context, paused bool, reason string, until *time.Time, now time.Time) (KillSwitchState, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !paused {
		reason = ""
		until = nil
	} else {
		until = cloneTime(until)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = KillSwitchState{
		Paused:      paused,
		Reason:      reason,
		PausedUntil: until,
		UpdatedAt:   now.UTC(),
	}
	return cloneKillSwitchState(l.state), nil
}

// PostgresSpendSchemaSQL defines the PostgreSQL tables used by PostgresSpendLedger.
const PostgresSpendSchemaSQL = `
CREATE TABLE IF NOT EXISTS ai_judge_settings (
	id TEXT PRIMARY KEY,
	daily_ai_cap_usd NUMERIC(20, 9) NOT NULL DEFAULT 25,
	monthly_ai_cap_usd NUMERIC(20, 9) NOT NULL DEFAULT 250,
	per_item_cap_usd NUMERIC(20, 9) NOT NULL DEFAULT 0.5,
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
	reserved_usd NUMERIC(20, 9) NOT NULL DEFAULT 0,
	cost_usd NUMERIC(20, 9) NOT NULL DEFAULT 0,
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
	reservedNanos, reservedUSD, err := resolveReservedNanos(req)
	if err != nil {
		return SpendReservation{}, err
	}
	today := UTCDay(now)
	monthStart, nextMonthStart := monthDateRange(today)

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

	var dailyCap, monthlyCap, perItemCap nanoUSD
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
	clearedExpiredPause := false
	if ks.Paused && ks.PausedUntil != nil && !now.Before(*ks.PausedUntil) {
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_judge_settings
			SET judging_paused = false, judging_paused_reason = NULL, judging_paused_until = NULL, updated_at = $1
			WHERE id = 'global'
		`, now); err != nil {
			return SpendReservation{}, err
		}
		clearedExpiredPause = true
	}

	var todaySum, monthSum, itemSum nanoUSD
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN utc_day = $1 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN utc_day >= $2 AND utc_day < $3 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN item_id = $4 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0)
		FROM ai_judge_calls
		WHERE (utc_day >= $2 AND utc_day < $3) OR item_id = $4
	`, today, monthStart, nextMonthStart, req.ItemID).Scan(&todaySum, &monthSum, &itemSum); err != nil {
		return SpendReservation{}, err
	}

	if int64(perItemCap) > 0 && int64(itemSum)+reservedNanos > int64(perItemCap) {
		if clearedExpiredPause {
			if err := tx.Commit(); err != nil {
				return SpendReservation{}, err
			}
		}
		return SpendReservation{
			Refused:       true,
			RefusedReason: fmt.Sprintf("per-item AI cap ($%.4f) exceeded", nanosToUSD(int64(perItemCap))),
		}, nil
	}
	if int64(dailyCap) > 0 && int64(todaySum)+reservedNanos > int64(dailyCap) {
		nextDay := CutoffOf(today).Add(time.Second)
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_judge_settings
			SET judging_paused = true, judging_paused_reason = $1, judging_paused_until = $2, updated_at = $3
			WHERE id = 'global'
		`, "daily_cap", nextDay, now); err != nil {
			return SpendReservation{}, err
		}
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
	if int64(monthlyCap) > 0 && int64(monthSum)+reservedNanos > int64(monthlyCap) {
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_judge_settings
			SET judging_paused = true, judging_paused_reason = $1, judging_paused_until = NULL, updated_at = $2
			WHERE id = 'global'
		`, "monthly_cap", now); err != nil {
			return SpendReservation{}, err
		}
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
	`, callID, req.ItemID, req.Spec.Key, req.Spec.Model, req.Purpose, reservedUSD, today, now)
	if err != nil {
		return SpendReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return SpendReservation{}, err
	}
	return SpendReservation{CallID: callID, ReservedUSD: reservedUSD}, nil
}

func (l *PostgresSpendLedger) Settle(ctx context.Context, callID string, s SpendSettlement) error {
	if strings.TrimSpace(callID) == "" {
		return ErrCallNotFound
	}
	norm, err := normalizeSettlement(s)
	if err != nil {
		return err
	}
	var errArg any
	if norm.errMsg != "" {
		errArg = norm.errMsg
	}
	res, err := l.db.ExecContext(ctx, `
		UPDATE ai_judge_calls
		SET status = $1, in_tokens = $2, out_tokens = $3, cost_usd = $4, latency_ms = $5, error = $6
		WHERE id = $7 AND status = 'reserved'
	`, norm.status, norm.inTokens, norm.outTokens, nanosToUSD(norm.costNanos), norm.latencyMs, errArg, callID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}

	var existingStatus string
	var existingIn, existingOut, existingLatency int
	var existingCost nanoUSD
	var existingErr sql.NullString
	err = l.db.QueryRowContext(ctx, `
		SELECT status, in_tokens, out_tokens, cost_usd, latency_ms, error
		FROM ai_judge_calls WHERE id = $1
	`, callID).Scan(&existingStatus, &existingIn, &existingOut, &existingCost, &existingLatency, &existingErr)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCallNotFound
	}
	if err != nil {
		return err
	}
	if existingStatus == norm.status &&
		existingIn == norm.inTokens &&
		existingOut == norm.outTokens &&
		int64(existingCost) == norm.costNanos &&
		existingLatency == norm.latencyMs &&
		existingErr.String == norm.errMsg {
		return nil
	}
	return ErrSettlementConflict
}

func (l *PostgresSpendLedger) Summary(ctx context.Context, now time.Time) (SpendSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := UTCDay(now)
	monthStart, nextMonthStart := monthDateRange(today)
	var todaySum, monthSum nanoUSD
	var todayCalls int
	err := l.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN utc_day = $1 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN utc_day >= $2 AND utc_day < $3 THEN CASE WHEN status = 'reserved' THEN reserved_usd ELSE cost_usd END ELSE 0 END), 0),
			COALESCE(COUNT(*) FILTER (WHERE utc_day = $1), 0)::int
		FROM ai_judge_calls
		WHERE utc_day >= $2 AND utc_day < $3
	`, today, monthStart, nextMonthStart).Scan(&todaySum, &monthSum, &todayCalls)
	return SpendSummary{
		TodayUSD:   nanosToUSD(int64(todaySum)),
		MonthUSD:   nanosToUSD(int64(monthSum)),
		TodayCalls: todayCalls,
	}, err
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
		PausedUntil: cloneTime(until),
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
	if max <= 0 {
		return s
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
