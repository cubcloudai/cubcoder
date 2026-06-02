package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func TestPostWithRetryRecoversFromDroppedConnection(t *testing.T) {
	// First request: server kills the TCP connection mid-request (what a stale
	// keep-alive socket looks like to the client — POST returns EOF). The retry
	// must replay the request and succeed.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("server does not support hijacking")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("hijack: %v", err)
			}
			conn.Close() // abrupt close → client sees EOF
			return
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"ping":1}` {
			t.Errorf("retried body = %q, want original", body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := postWithRetry(context.Background(), srv.Client(), srv.URL, []byte(`{"ping":1}`), http.Header{})
	if err != nil {
		t.Fatalf("postWithRetry: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("server hit %d times, want 2 (drop + retry)", got)
	}
}

func TestPostWithRetryGivesUpOnPersistent5xx(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := postWithRetry(context.Background(), srv.Client(), srv.URL, []byte(`{}`), http.Header{})
	if err == nil {
		t.Fatal("want error after exhausting retries")
	}
	if got := hits.Load(); got != retryAttempts {
		t.Fatalf("server hit %d times, want %d", got, retryAttempts)
	}
}

func TestPostWithRetryDoesNotRetryClientErrors(t *testing.T) {
	// A 400 (e.g. ContextWindowExceededError) is the caller's problem; replaying
	// it would just triple the latency of a doomed request.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer srv.Close()

	resp, err := postWithRetry(context.Background(), srv.Client(), srv.URL, []byte(`{}`), http.Header{})
	if err != nil {
		t.Fatalf("postWithRetry: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 passed through", resp.StatusCode)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("server hit %d times, want 1 (no retry on 4xx)", got)
	}
}

func TestPostWithRetryRespectsCancelledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := postWithRetry(ctx, srv.Client(), srv.URL, []byte(`{}`), http.Header{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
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
