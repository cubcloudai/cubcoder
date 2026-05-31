package provider

import (
	"strings"
	"testing"
)

func TestCapOutputTokens(t *testing.T) {
	const limit = 262144
	cases := []struct {
		name       string
		configured int
		input      int
		wantMax    int
		wantOK     bool
	}{
		{"plenty of room passes configured through", 32768, 1000, 32768, true},
		{"unknown limit passes configured through", 32768, 9_000_000, 32768, true /*limit 0*/},
		{"input squeezes output below the ceiling", 32768, limit - 20000, limit - (limit - 20000) - budgetMargin, true},
		{"nearly full fails", 32768, limit - 1000, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lim := limit
			if strings.Contains(c.name, "unknown") {
				lim = 0
			}
			max, ok := CapOutputTokens(c.configured, lim, c.input)
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (max=%d)", ok, c.wantOK, max)
			}
			if c.wantOK && max != c.wantMax {
				t.Fatalf("max = %d, want %d", max, c.wantMax)
			}
			if ok && max < budgetFloor {
				t.Fatalf("ok but max %d below floor %d", max, budgetFloor)
			}
		})
	}
}

func TestCapNeverExceedsConfigured(t *testing.T) {
	// A roomy window must not inflate output above the configured ceiling.
	max, ok := CapOutputTokens(8192, 262144, 0)
	if !ok || max != 8192 {
		t.Fatalf("got (%d, %v), want (8192, true)", max, ok)
	}
}

func TestEstimateInputTokensGrowsWithContent(t *testing.T) {
	small := EstimateInputTokens([]Message{{Role: "user", Content: "hi"}}, nil)
	big := EstimateInputTokens([]Message{{Role: "user", Content: strings.Repeat("x", 30000)}}, nil)
	if big <= small {
		t.Fatalf("estimate did not grow with content: small=%d big=%d", small, big)
	}
	// 30000 bytes at ~3 bytes/token should land near 10k tokens, not wildly off.
	if big < 8000 || big > 12000 {
		t.Fatalf("estimate %d outside expected range for 30k bytes", big)
	}
}
