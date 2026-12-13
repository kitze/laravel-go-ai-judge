package aijudge

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTruncateTextPreservesValidUTF8(t *testing.T) {
	t.Parallel()

	samples := []string{
		strings.Repeat("é", 40),
		strings.Repeat("漢", 40),
		strings.Repeat("🚀", 40),
		"prefix \xff\xfe bad bytes café 🚀",
	}
	for _, s := range samples {
		for maxBytes := 1; maxBytes <= 25; maxBytes++ {
			got := truncateText(s, maxBytes)
			if !utf8.ValidString(got) {
				t.Fatalf("truncateText(%q, %d) produced invalid UTF-8: %q", s, maxBytes, got)
			}
			if len(got) > maxBytes {
				t.Fatalf("truncateText(%q, %d) exceeded byte limit: len=%d", s, maxBytes, len(got))
			}
		}
	}
}

func TestInMemoryStoresCompactAcrossMonths(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	// 1. MemorySpendLedger multi-month simulation (12 months * 30 days = 360 calls)
	ledger := NewMemorySpendLedger(SpendPolicy{
		DailyCapUSD:   100,
		MonthlyCapUSD: 1000,
		PerItemCapUSD: 10,
	})
	for d := 0; d < 360; d++ {
		now := start.AddDate(0, 0, d)
		res, err := ledger.Reserve(context.Background(), ReserveSpendRequest{
			ItemID:      fmt.Sprintf("item_%d", d),
			Spec:        DefaultPanel[0],
			ReservedUSD: 0.01,
			Now:         now,
		})
		if err != nil || res.Refused {
			t.Fatalf("day %d Reserve failed: %+v err=%v", d, res, err)
		}
		if err := ledger.Settle(context.Background(), res.CallID, SpendSettlement{
			Status:  "ok",
			CostUSD: 0.005,
		}); err != nil {
			t.Fatalf("day %d Settle failed: %v", d, err)
		}
	}

	ledger.mu.Lock()
	recCount := len(ledger.records)
	dayCount := len(ledger.dayNanos)
	itemCount := len(ledger.itemNanos)
	ledger.mu.Unlock()

	if recCount > 45 {
		t.Fatalf("MemorySpendLedger retained %d settled records after 360 days; expected bounded compaction", recCount)
	}
	if dayCount > 75 || itemCount > 75 {
		t.Fatalf("MemorySpendLedger counters grew unboundedly: days=%d items=%d", dayCount, itemCount)
	}

	// 2. MemorySlotStore multi-month simulation (12 months * 30 days)
	store := NewMemorySlotStore(5, DefaultAbusePolicy())
	for d := 0; d < 360; d++ {
		now := start.AddDate(0, 0, d)
		day := UTCDay(now)
		// 1 confirmed + 1 expired reservation per day
		r1, err := store.Reserve(context.Background(), SlotReservationRequest{
			UserID:  fmt.Sprintf("u_conf_%d", d),
			Domain:  fmt.Sprintf("conf%d.example.com", d),
			ItemID:  fmt.Sprintf("i_conf_%d", d),
			Day:     day,
			HoldTTL: 15 * time.Minute,
			Now:     now,
		})
		if err != nil || !r1.OK {
			t.Fatalf("day %d confirm-reserve failed: %+v err=%v", d, r1, err)
		}
		if err := store.Confirm(context.Background(), r1.ID, now.Add(time.Minute)); err != nil {
			t.Fatalf("day %d Confirm failed: %v", d, err)
		}
		r2, err := store.Reserve(context.Background(), SlotReservationRequest{
			UserID:  fmt.Sprintf("u_exp_%d", d),
			Domain:  fmt.Sprintf("exp%d.example.com", d),
			ItemID:  fmt.Sprintf("i_exp_%d", d),
			Day:     day,
			HoldTTL: 15 * time.Minute,
			Now:     now,
		})
		if err != nil || !r2.OK {
			t.Fatalf("day %d expire-reserve failed: %+v err=%v", d, r2, err)
		}
		if _, err := store.ReleaseExpired(context.Background(), now.Add(20*time.Minute)); err != nil {
			t.Fatalf("day %d ReleaseExpired failed: %v", d, err)
		}
	}

	store.mu.Lock()
	resCount := len(store.res)
	daysCount := len(store.days)
	store.mu.Unlock()

	if resCount > 80 {
		t.Fatalf("MemorySlotStore retained %d reservations after 360 days; expected bounded compaction", resCount)
	}
	if daysCount > 45 {
		t.Fatalf("MemorySlotStore retained %d day entries after 360 days; expected bounded compaction", daysCount)
	}
}
