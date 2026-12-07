package store

import (
	"testing"
	"time"
)

func TestBackoffGrowsAndCaps(t *testing.T) {
	prev := time.Duration(0)
	for n := 1; n <= 5; n++ {
		d := Backoff(n)
		base := time.Minute << (n - 1)
		if d < base || d > base+base/5 {
			t.Fatalf("n=%d: %v not in [%v, %v]", n, d, base, base+base/5)
		}
		if d <= prev/2 {
			t.Fatal("must grow")
		}
		prev = d
	}
	if d := Backoff(50); d < 6*time.Hour || d > 6*time.Hour+72*time.Minute {
		t.Fatalf("cap: %v", d)
	}
}

func TestKeepFirstKeepsTheStoredValues(t *testing.T) {
	payload := map[string]any{"issuedOn": "2026-12-09", "dueOn": "2026-12-19", "amountMinor": int64(5)}
	keepFirst(payload, map[string]any{"issuedOn": "2026-11-02", "dueOn": "2026-11-12", "amountMinor": int64(4)}, []string{"issuedOn", "dueOn"})
	if payload["issuedOn"] != "2026-11-02" || payload["dueOn"] != "2026-11-12" || payload["amountMinor"] != int64(5) {
		t.Fatalf("%v", payload)
	}
	// nothing stored yet: the new values stand
	fresh := map[string]any{"issuedOn": "2026-12-09"}
	keepFirst(fresh, map[string]any{}, []string{"issuedOn"})
	if fresh["issuedOn"] != "2026-12-09" {
		t.Fatalf("%v", fresh)
	}
}
