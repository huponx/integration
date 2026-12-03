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
