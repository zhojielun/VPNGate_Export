package backoff

import (
	"testing"
	"time"
)

func TestDelayGrowsAndCaps(t *testing.T) {
	mid := func() float64 { return 0.5 } // 抖动系数 1.0
	base, max := 30*time.Second, 10*time.Minute
	want := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second, 600 * time.Second, 600 * time.Second}
	for i, w := range want {
		if got := Delay(i, base, max, mid); got != w {
			t.Fatalf("attempt %d: got %v, want %v", i, got, w)
		}
	}
}

func TestDelayJitterBounds(t *testing.T) {
	base, max := 30*time.Second, 10*time.Minute
	lo := Delay(2, base, max, func() float64 { return 0 })
	hi := Delay(2, base, max, func() float64 { return 0.9999 })
	if lo != 90*time.Second {
		t.Fatalf("下界 = %v, want 90s", lo)
	}
	// attempt 2 的基数是 30*2^2 = 120s，抖动上界 120*1.25 = 150s。
	if hi < 149*time.Second || hi > 151*time.Second {
		t.Fatalf("上界 = %v, want ~150s", hi)
	}
}

func TestDelayLargeAttemptDoesNotOverflow(t *testing.T) {
	d := Delay(1000, time.Second, time.Hour, func() float64 { return 0.5 })
	if d != time.Hour {
		t.Fatalf("got %v, want 1h", d)
	}
}
