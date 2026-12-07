package aijudge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultHoldDuration is the default temporary reservation hold TTL (15 minutes).
	DefaultHoldDuration = 15 * time.Minute
	// DefaultSlotsPerDay is the default daily slot capacity.
	DefaultSlotsPerDay = 15
	// DefaultAbuseDomainWindowDays enforces 1 slot per registrable domain per 30 days.
	DefaultAbuseDomainWindowDays = 30
	// DefaultAbuseAccountPerDay enforces 1 slot per account per UTC day.
	DefaultAbuseAccountPerDay = 1
	// DefaultAbuseAccountPer30Days enforces up to 4 slots per account per 30 days.
	DefaultAbuseAccountPer30Days = 4
)

var (
	dayKeyRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	weekKeyRe  = regexp.MustCompile(`^(\d{4})-W(\d{2})$`)
	monthKeyRe = regexp.MustCompile(`^(\d{4})-(\d{2})$`)
)

// UTCDay formats t as YYYY-MM-DD in UTC.
func UTCDay(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// IsValidUTCDay validates a YYYY-MM-DD calendar date.
func IsValidUTCDay(day string) bool {
	if !dayKeyRe.MatchString(day) {
		return false
	}
	parsed, err := time.Parse("2006-01-02", day)
	return err == nil && parsed.Format("2006-01-02") == day
}

// AddDays adds delta days to a YYYY-MM-DD date string.
func AddDays(day string, delta int) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return day
	}
	return t.UTC().AddDate(0, 0, delta).Format("2006-01-02")
}

// BookableDays returns today through horizonDays ahead (default 30 if <= 0).
func BookableDays(now time.Time, horizonDays int) []string {
	if horizonDays <= 0 {
		horizonDays = 30
	}
	today := UTCDay(now)
	days := make([]string, 0, horizonDays+1)
	for i := 0; i <= horizonDays; i++ {
		days = append(days, AddDays(today, i))
	}
	return days
}

// CutoffOf returns 23:59:59Z on day.
func CutoffOf(day string) time.Time {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return time.Now().UTC()
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, time.UTC)
}

// CaptureTimeOf returns 00:05:00Z on day.
func CaptureTimeOf(day string) time.Time {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return time.Now().UTC()
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 5, 0, 0, time.UTC)
}

// MonthKey extracts YYYY-MM from YYYY-MM-DD.
func MonthKey(day string) string {
	if len(day) >= 7 {
		return day[:7]
	}
	return ""
}

// ISOWeekKey returns YYYY-Www for a YYYY-MM-DD date string.
func ISOWeekKey(day string) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return ""
	}
	y, w := t.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

// ParseISOWeekKey returns the 7 YYYY-MM-DD days of an ISO week, or nil if invalid.
func ParseISOWeekKey(key string) []string {
	m := weekKeyRe.FindStringSubmatch(key)
	if len(m) != 3 {
		return nil
	}
	year, _ := strconv.Atoi(m[1])
	week, _ := strconv.Atoi(m[2])
	if week < 1 || week > 53 || year < 2020 || year > 2100 {
		return nil
	}
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	wd := int(jan4.Weekday())
	if wd == 0 {
		wd = 7
	}
	week1Monday := jan4.AddDate(0, 0, -(wd - 1))
	monday := week1Monday.AddDate(0, 0, (week-1)*7)
	checkYear, checkWeek := monday.ISOWeek()
	if checkYear != year || checkWeek != week {
		return nil
	}
	days := make([]string, 7)
	for i := 0; i < 7; i++ {
		days[i] = monday.AddDate(0, 0, i).Format("2006-01-02")
	}
	return days
}

// ParseMonthKey returns all YYYY-MM-DD days in YYYY-MM, or nil if invalid.
func ParseMonthKey(key string) []string {
	m := monthKeyRe.FindStringSubmatch(key)
	if len(m) != 3 {
		return nil
	}
	year, _ := strconv.Atoi(m[1])
	month, _ := strconv.Atoi(m[2])
	if month < 1 || month > 12 || year < 2020 || year > 2100 {
		return nil
	}
	start := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	next := start.AddDate(0, 1, 0)
	var days []string
	for d := start; d.Before(next); d = d.AddDate(0, 0, 1) {
		days = append(days, d.Format("2006-01-02"))
	}
	return days
}

// AbusePolicy defines per-domain and per-account slot reservation limits.
type AbusePolicy struct {
	DomainWindowDays int
	AccountPerDay    int
	AccountPerWindow int
}

// DefaultAbusePolicy returns standard anti-spam slot booking limits.
func DefaultAbusePolicy() AbusePolicy {
	return AbusePolicy{
		DomainWindowDays: DefaultAbuseDomainWindowDays,
		AccountPerDay:    DefaultAbuseAccountPerDay,
		AccountPerWindow: DefaultAbuseAccountPer30Days,
	}
}

// PriorReservation represents an existing active booking checked by CheckAbuse.
type PriorReservation struct {
	UserID    string
	Domain    string
	Day       string
	CreatedAt time.Time
}

// CheckAbuse enforces per-domain cooldown, per-account daily limit, and rolling
// window booking limit.
func CheckAbuse(userID, domain, day string, now time.Time, prior []PriorReservation, policy AbusePolicy, countBooking bool) error {
	if !IsValidUTCDay(day) {
		return errors.New("invalid launch day")
	}
	if policy.DomainWindowDays <= 0 {
		policy.DomainWindowDays = DefaultAbuseDomainWindowDays
	}
	if policy.AccountPerDay <= 0 {
		policy.AccountPerDay = DefaultAbuseAccountPerDay
	}
	if policy.AccountPerWindow <= 0 {
		policy.AccountPerWindow = DefaultAbuseAccountPer30Days
	}

	dayTime, _ := time.Parse("2006-01-02", day)
	for _, p := range prior {
		if domain != "" && strings.EqualFold(p.Domain, domain) {
			if pt, err := time.Parse("2006-01-02", p.Day); err == nil {
				diffDays := dayTime.Sub(pt).Hours() / 24
				if diffDays < 0 {
					diffDays = -diffDays
				}
				if diffDays < float64(policy.DomainWindowDays) {
					return fmt.Errorf("domain already reserved on %s; limit is one per %d days", p.Day, policy.DomainWindowDays)
				}
			}
		}
	}

	var sameDayCount, recentAccountCount int
	windowStart := now.Add(-time.Duration(policy.DomainWindowDays) * 24 * time.Hour)
	for _, p := range prior {
		if userID == "" || p.UserID != userID {
			continue
		}
		if p.Day == day {
			sameDayCount++
		}
		if !p.CreatedAt.Before(windowStart) {
			recentAccountCount++
		}
	}
	if sameDayCount >= policy.AccountPerDay {
		return errors.New("account already has a reservation on that day")
	}
	if countBooking && recentAccountCount >= policy.AccountPerWindow {
		return fmt.Errorf("limit: %d reservations per account per %d days", policy.AccountPerWindow, policy.DomainWindowDays)
	}
	return nil
}

// SlotStatus enumerates reservation lifecycle states.
type SlotStatus string

const (
	SlotReserved  SlotStatus = "reserved"
	SlotConfirmed SlotStatus = "confirmed"
	SlotReleased  SlotStatus = "released"
)

// SlotReservationRequest describes a request to atomically claim a daily slot.
type SlotReservationRequest struct {
	UserID    string
	Domain    string
	ItemID    string
	Day       string        // YYYY-MM-DD UTC
	HoldTTL   time.Duration // default: 15m
	Now       time.Time
	SkipAbuse bool
}

// SlotReservation is the outcome of an atomic daily slot reservation attempt.
type SlotReservation struct {
	OK            bool       `json:"ok"`
	ID            string     `json:"id,omitempty"`
	Day           string     `json:"day"`
	Status        SlotStatus `json:"status,omitempty"`
	HoldExpiresAt *time.Time `json:"holdExpiresAt,omitempty"`
	Error         string     `json:"error,omitempty"`
}

// DayAvailability summarizes slot capacity and remaining inventory for a UTC day.
type DayAvailability struct {
	Day       string `json:"day"`
	Capacity  int    `json:"capacity"`
	Taken     int    `json:"taken"`
	Left      int    `json:"left"`
	Finalized bool   `json:"finalized"`
}

// SlotStore manages atomic daily slot reservations, confirmation, hold expiry,
// day finalization, and availability checks.
type SlotStore interface {
	Reserve(ctx context.Context, req SlotReservationRequest) (SlotReservation, error)
	Confirm(ctx context.Context, reservationID string, now time.Time) error
	ReleaseExpired(ctx context.Context, now time.Time) (int64, error)
	FinalizeDay(ctx context.Context, day string, now time.Time) error
	Availability(ctx context.Context, days []string, now time.Time) ([]DayAvailability, error)
}

type memDay struct {
	capacity    int
	finalizedAt *time.Time
}

type memReservation struct {
	id            string
	userID        string
	domain        string
	itemID        string
	day           string
	status        SlotStatus
	holdExpiresAt *time.Time
	createdAt     time.Time
}

func (r *memReservation) holdsSlot(now time.Time) bool {
	if r.status == SlotConfirmed {
		return true
	}
	return r.status == SlotReserved && r.holdExpiresAt != nil && r.holdExpiresAt.After(now)
}

// MemorySlotStore is a thread-safe in-memory SlotStore enforcing atomic daily
// capacities, hold TTL expiration, day finalization, and abuse rules.
type MemorySlotStore struct {
	mu          sync.Mutex
	slotsPerDay int
	abuse       AbusePolicy
	days        map[string]*memDay
	res         map[string]*memReservation
}

// NewMemorySlotStore creates an in-memory daily slot reservation store.
func NewMemorySlotStore(slotsPerDay int, abuse AbusePolicy) *MemorySlotStore {
	if slotsPerDay <= 0 {
		slotsPerDay = DefaultSlotsPerDay
	}
	return &MemorySlotStore{
		slotsPerDay: slotsPerDay,
		abuse:       abuse,
		days:        make(map[string]*memDay),
		res:         make(map[string]*memReservation),
	}
}

func (s *MemorySlotStore) Reserve(_ context.Context, req SlotReservationRequest) (SlotReservation, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if !IsValidUTCDay(req.Day) {
		return SlotReservation{OK: false, Day: req.Day, Error: "invalid day"}, nil
	}
	if req.Day < UTCDay(now) {
		return SlotReservation{OK: false, Day: req.Day, Error: "that day has passed"}, nil
	}
	holdTTL := req.HoldTTL
	if holdTTL <= 0 {
		holdTTL = DefaultHoldDuration
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	d, ok := s.days[req.Day]
	if !ok {
		d = &memDay{capacity: s.slotsPerDay}
		s.days[req.Day] = d
	}
	if d.finalizedAt != nil {
		return SlotReservation{OK: false, Day: req.Day, Error: "that day is finalized"}, nil
	}
	capVal := d.capacity
	if s.slotsPerDay > capVal {
		capVal = s.slotsPerDay
	}

	var prior []PriorReservation
	taken := 0
	for _, r := range s.res {
		if !r.holdsSlot(now) {
			continue
		}
		if r.day == req.Day {
			taken++
		}
		if !req.SkipAbuse {
			prior = append(prior, PriorReservation{
				UserID:    r.userID,
				Domain:    r.domain,
				Day:       r.day,
				CreatedAt: r.createdAt,
			})
		}
	}

	if !req.SkipAbuse {
		if err := CheckAbuse(req.UserID, req.Domain, req.Day, now, prior, s.abuse, true); err != nil {
			return SlotReservation{OK: false, Day: req.Day, Error: err.Error()}, nil
		}
	}
	if taken >= capVal {
		return SlotReservation{OK: false, Day: req.Day, Error: "sold out, pick another day"}, nil
	}

	holdExp := now.Add(holdTTL)
	id := newRandomID("slot")
	s.res[id] = &memReservation{
		id:            id,
		userID:        req.UserID,
		domain:        req.Domain,
		itemID:        req.ItemID,
		day:           req.Day,
		status:        SlotReserved,
		holdExpiresAt: &holdExp,
		createdAt:     now,
	}
	return SlotReservation{
		OK:            true,
		ID:            id,
		Day:           req.Day,
		Status:        SlotReserved,
		HoldExpiresAt: &holdExp,
	}, nil
}

func (s *MemorySlotStore) Confirm(_ context.Context, reservationID string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	r, ok := s.res[reservationID]
	if !ok {
		return errors.New("aijudge: reservation not found")
	}
	if r.status == SlotConfirmed {
		return nil
	}
	d := s.days[r.day]
	if d != nil && d.finalizedAt != nil {
		return errors.New("aijudge: day already finalized")
	}
	holdLive := r.status == SlotReserved && r.holdExpiresAt != nil && r.holdExpiresAt.After(now)
	if !holdLive {
		capVal := s.slotsPerDay
		if d != nil && d.capacity > capVal {
			capVal = d.capacity
		}
		taken := 0
		for _, other := range s.res {
			if other.id != r.id && other.day == r.day && other.holdsSlot(now) {
				taken++
			}
		}
		if taken >= capVal {
			return errors.New("aijudge: slot lost after hold expiry")
		}
	}
	r.status = SlotConfirmed
	r.holdExpiresAt = nil
	return nil
}

func (s *MemorySlotStore) ReleaseExpired(_ context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var released int64
	for _, r := range s.res {
		if r.status == SlotReserved && r.holdExpiresAt != nil && !r.holdExpiresAt.After(now) {
			r.status = SlotReleased
			released++
		}
	}
	return released, nil
}

func (s *MemorySlotStore) FinalizeDay(_ context.Context, day string, now time.Time) error {
	if !IsValidUTCDay(day) {
		return errors.New("aijudge: invalid day")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	t := now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.days[day]
	if !ok {
		d = &memDay{capacity: s.slotsPerDay}
		s.days[day] = d
	}
	d.finalizedAt = &t
	return nil
}

func (s *MemorySlotStore) Availability(_ context.Context, days []string, now time.Time) ([]DayAvailability, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]DayAvailability, 0, len(days))
	for _, day := range days {
		capVal := s.slotsPerDay
		finalized := false
		if d, ok := s.days[day]; ok {
			if d.capacity > capVal {
				capVal = d.capacity
			}
			finalized = d.finalizedAt != nil
		}
		taken := 0
		for _, r := range s.res {
			if r.day == day && r.holdsSlot(now) {
				taken++
			}
		}
		left := capVal - taken
		if left < 0 || finalized {
			left = 0
		}
		out = append(out, DayAvailability{
			Day:       day,
			Capacity:  capVal,
			Taken:     taken,
			Left:      left,
			Finalized: finalized,
		})
	}
	return out, nil
}

// PostgresSlotsSchemaSQL defines the PostgreSQL tables used by PostgresSlotStore.
const PostgresSlotsSchemaSQL = `
CREATE TABLE IF NOT EXISTS ai_judge_days (
	day DATE PRIMARY KEY,
	slot_capacity INTEGER NOT NULL DEFAULT 15,
	finalized_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS ai_judge_slot_reservations (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	domain TEXT NOT NULL,
	item_id TEXT NOT NULL,
	day DATE NOT NULL,
	status TEXT NOT NULL,
	hold_expires_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS ai_judge_slot_day_idx ON ai_judge_slot_reservations (day);
CREATE INDEX IF NOT EXISTS ai_judge_slot_user_domain_idx ON ai_judge_slot_reservations (user_id, domain);
`

// PostgresSlotStore is an atomic PostgreSQL SlotStore adapter using
// deterministic-order pg_advisory_xact_lock and SELECT ... FOR UPDATE on the
// day inventory row to prevent overselling under concurrent bookings.
type PostgresSlotStore struct {
	db          *sql.DB
	slotsPerDay int
	abuse       AbusePolicy
}

// NewPostgresSlotStore constructs a PostgresSlotStore backed by db.
func NewPostgresSlotStore(db *sql.DB, slotsPerDay int, abuse AbusePolicy) *PostgresSlotStore {
	if slotsPerDay <= 0 {
		slotsPerDay = DefaultSlotsPerDay
	}
	return &PostgresSlotStore{
		db:          db,
		slotsPerDay: slotsPerDay,
		abuse:       abuse,
	}
}

func (s *PostgresSlotStore) lockDay(ctx context.Context, tx *sql.Tx, day string) (capacity int, finalized bool, err error) {
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO ai_judge_days (day, slot_capacity) VALUES ($1::date, $2) ON CONFLICT (day) DO NOTHING
	`, day, s.slotsPerDay); err != nil {
		return 0, false, err
	}
	var capVal int
	var finAt sql.NullTime
	if err = tx.QueryRowContext(ctx, `
		SELECT slot_capacity, finalized_at FROM ai_judge_days WHERE day = $1::date FOR UPDATE
	`, day).Scan(&capVal, &finAt); err != nil {
		return 0, false, err
	}
	if s.slotsPerDay > capVal {
		capVal = s.slotsPerDay
	}
	return capVal, finAt.Valid, nil
}

func (s *PostgresSlotStore) Reserve(ctx context.Context, req SlotReservationRequest) (SlotReservation, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if !IsValidUTCDay(req.Day) {
		return SlotReservation{OK: false, Day: req.Day, Error: "invalid day"}, nil
	}
	if req.Day < UTCDay(now) {
		return SlotReservation{OK: false, Day: req.Day, Error: "that day has passed"}, nil
	}
	holdTTL := req.HoldTTL
	if holdTTL <= 0 {
		holdTTL = DefaultHoldDuration
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SlotReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock user + domain in deterministic order to avoid deadlocks under concurrency.
	k1 := advisoryLockKey("user", req.UserID)
	k2 := advisoryLockKey("domain", req.Domain)
	if k1 > k2 {
		k1, k2 = k2, k1
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1), pg_advisory_xact_lock($2)`, k1, k2); err != nil {
		return SlotReservation{}, err
	}

	capacity, finalized, err := s.lockDay(ctx, tx, req.Day)
	if err != nil {
		return SlotReservation{}, err
	}
	if finalized {
		return SlotReservation{OK: false, Day: req.Day, Error: "that day is finalized"}, nil
	}

	if !req.SkipAbuse {
		windowDay := AddDays(req.Day, -60)
		rows, err := tx.QueryContext(ctx, `
			SELECT user_id, domain, to_char(day, 'YYYY-MM-DD'), created_at
			FROM ai_judge_slot_reservations
			WHERE (status = 'confirmed' OR (status = 'reserved' AND hold_expires_at > $1))
			  AND (user_id = $2 OR lower(domain) = lower($3))
			  AND day >= $4::date
		`, now, req.UserID, req.Domain, windowDay)
		if err != nil {
			return SlotReservation{}, err
		}
		var prior []PriorReservation
		for rows.Next() {
			var p PriorReservation
			if err := rows.Scan(&p.UserID, &p.Domain, &p.Day, &p.CreatedAt); err != nil {
				_ = rows.Close()
				return SlotReservation{}, err
			}
			prior = append(prior, p)
		}
		if err := rows.Close(); err != nil {
			return SlotReservation{}, err
		}
		if err := CheckAbuse(req.UserID, req.Domain, req.Day, now, prior, s.abuse, true); err != nil {
			return SlotReservation{OK: false, Day: req.Day, Error: err.Error()}, nil
		}
	}

	var taken int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*)::int FROM ai_judge_slot_reservations
		WHERE day = $1::date AND (status = 'confirmed' OR (status = 'reserved' AND hold_expires_at > $2))
	`, req.Day, now).Scan(&taken); err != nil {
		return SlotReservation{}, err
	}
	if taken >= capacity {
		return SlotReservation{OK: false, Day: req.Day, Error: "sold out, pick another day"}, nil
	}

	holdExp := now.Add(holdTTL)
	id := newRandomID("slot")
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ai_judge_slot_reservations (id, user_id, domain, item_id, day, status, hold_expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5::date, 'reserved', $6, $7, $7)
	`, id, req.UserID, req.Domain, req.ItemID, req.Day, holdExp, now); err != nil {
		return SlotReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return SlotReservation{}, err
	}
	return SlotReservation{
		OK:            true,
		ID:            id,
		Day:           req.Day,
		Status:        SlotReserved,
		HoldExpiresAt: &holdExp,
	}, nil
}

func (s *PostgresSlotStore) Confirm(ctx context.Context, reservationID string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var day, status string
	var holdExp sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		SELECT to_char(day, 'YYYY-MM-DD'), status, hold_expires_at
		FROM ai_judge_slot_reservations WHERE id = $1 FOR UPDATE
	`, reservationID).Scan(&day, &status, &holdExp); err != nil {
		return err
	}
	if status == string(SlotConfirmed) {
		return nil
	}
	capacity, finalized, err := s.lockDay(ctx, tx, day)
	if err != nil {
		return err
	}
	if finalized {
		return errors.New("aijudge: day already finalized")
	}
	holdLive := status == string(SlotReserved) && holdExp.Valid && holdExp.Time.After(now)
	if !holdLive {
		var taken int
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*)::int FROM ai_judge_slot_reservations
			WHERE day = $1::date AND id <> $2 AND (status = 'confirmed' OR (status = 'reserved' AND hold_expires_at > $3))
		`, day, reservationID, now).Scan(&taken); err != nil {
			return err
		}
		if taken >= capacity {
			return errors.New("aijudge: slot lost after hold expiry")
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE ai_judge_slot_reservations
		SET status = 'confirmed', hold_expires_at = NULL, updated_at = $1
		WHERE id = $2
	`, now, reservationID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresSlotStore) ReleaseExpired(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE ai_judge_slot_reservations
		SET status = 'released', updated_at = $1
		WHERE status = 'reserved' AND hold_expires_at <= $1
	`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *PostgresSlotStore) FinalizeDay(ctx context.Context, day string, now time.Time) error {
	if !IsValidUTCDay(day) {
		return errors.New("aijudge: invalid day")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ai_judge_days (day, slot_capacity, finalized_at)
		VALUES ($1::date, $2, $3)
		ON CONFLICT (day) DO UPDATE SET finalized_at = COALESCE(ai_judge_days.finalized_at, EXCLUDED.finalized_at)
	`, day, s.slotsPerDay, now)
	return err
}

func (s *PostgresSlotStore) Availability(ctx context.Context, days []string, now time.Time) ([]DayAvailability, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	out := make([]DayAvailability, 0, len(days))
	for _, day := range days {
		var capVal int
		var finAt sql.NullTime
		err := s.db.QueryRowContext(ctx, `
			SELECT slot_capacity, finalized_at FROM ai_judge_days WHERE day = $1::date
		`, day).Scan(&capVal, &finAt)
		if errors.Is(err, sql.ErrNoRows) {
			capVal = s.slotsPerDay
		} else if err != nil {
			return nil, err
		}
		if s.slotsPerDay > capVal {
			capVal = s.slotsPerDay
		}
		var taken int
		if err := s.db.QueryRowContext(ctx, `
			SELECT count(*)::int FROM ai_judge_slot_reservations
			WHERE day = $1::date AND (status = 'confirmed' OR (status = 'reserved' AND hold_expires_at > $2))
		`, day, now).Scan(&taken); err != nil {
			return nil, err
		}
		left := capVal - taken
		if left < 0 || finAt.Valid {
			left = 0
		}
		out = append(out, DayAvailability{
			Day:       day,
			Capacity:  capVal,
			Taken:     taken,
			Left:      left,
			Finalized: finAt.Valid,
		})
	}
	return out, nil
}
