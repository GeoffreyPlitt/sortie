package github

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
)

func TestRateLimitResetAt(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	tests := []struct {
		name    string
		headers map[string]string
		want    time.Time
	}{
		{"primary uses reset header", map[string]string{"X-Ratelimit-Remaining": "0", "X-Ratelimit-Reset": "1800003600"}, time.Unix(1_800_003_600, 0)},
		{"secondary uses retry-after", map[string]string{"Retry-After": "120"}, now.Add(120 * time.Second)},
		{"no headers waits a minute", nil, now.Add(time.Minute)},
		{"unparsable reset falls back", map[string]string{"X-Ratelimit-Remaining": "0", "X-Ratelimit-Reset": "soon"}, now.Add(time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := make(http.Header)
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			if got := rateLimitResetAt(h, now); !got.Equal(tt.want) {
				t.Errorf("rateLimitResetAt = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClient_PrimaryRateLimitFailsFastUntilReset(t *testing.T) {
	t.Parallel()

	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == rateLimitPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("X-Ratelimit-Remaining", "0")
		w.Header().Set("X-Ratelimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"API rate limit exceeded"}`)) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL)
	_, _, err := client.Get(context.Background(), "/repos/o/r/issues/1", nil)
	assertClientError(t, err, domain.ErrTrackerAPI)
	if !domain.IsRateLimited(err) {
		t.Fatalf("IsRateLimited(%v) = false, want true", err)
	}

	// A second client for the same endpoint and token shares the limit.
	other := newTestClient(t, srv.URL)
	_, _, err = other.Get(context.Background(), "/repos/o/r/pulls/2", nil)
	assertClientError(t, err, domain.ErrTrackerAPI)
	if !domain.IsRateLimited(err) {
		t.Errorf("IsRateLimited(%v) = false, want true", err)
	}
	if want := formatReset(reset); !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not name reset time %q", err, want)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server hits = %d, want 1 (held request must not be sent)", got)
	}

	// The rate-limit status endpoint is never held.
	if _, _, err := client.Get(context.Background(), rateLimitPath, nil); err != nil {
		t.Errorf("GET %s: %v, want nil", rateLimitPath, err)
	}
}

func TestClient_SecondaryRateLimitHoldsForRetryAfter(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"You have exceeded a secondary rate limit"}`)) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL)
	before := time.Now()
	_, _, err := client.Get(context.Background(), "/repos/o/r/issues", nil)
	var te *domain.TrackerError
	if !errors.As(err, &te) || te.RateLimitReset.IsZero() {
		t.Fatalf("err = %v, want a rate-limited TrackerError", err)
	}
	if d := te.RateLimitReset.Sub(before); d < 119*time.Second || d > 125*time.Second {
		t.Errorf("reset in %v, want about 120s", d)
	}

	_, _, err = client.Get(context.Background(), "/repos/o/r/issues", nil)
	if !domain.IsRateLimited(err) {
		t.Errorf("second Get: %v, want rate limited", err)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server hits = %d, want 1", got)
	}
}

func TestClient_PermissionDenied403DoesNotHold(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"Resource not accessible"}`)) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL)
	for range 2 {
		_, _, err := client.Get(context.Background(), "/repos/o/r/issues", nil)
		assertClientError(t, err, domain.ErrTrackerAuth)
		if domain.IsRateLimited(err) {
			t.Errorf("IsRateLimited(%v) = true, want false", err)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("server hits = %d, want 2", got)
	}
}

// TestRateLimitGate_LogsOnceEachWay is not parallel: it swaps the default
// logger, and sequential tests run while parallel ones wait.
func TestRateLimitGate_LogsOnceEachWay(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	now := time.Unix(1_800_000_000, 0)
	gate := &rateLimitGate{now: func() time.Time { return now }}
	limited := &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: http.StatusForbidden, RateLimitReset: now.Add(time.Minute)}

	gate.record(limited, http.MethodGet, "/a")
	gate.record(limited, http.MethodGet, "/b")
	for range 3 {
		if err := gate.check(http.MethodGet, "/c"); !domain.IsRateLimited(err) {
			t.Fatalf("check while limited = %v, want rate limited", err)
		}
	}

	now = now.Add(time.Minute)
	for range 3 {
		if err := gate.check(http.MethodGet, "/c"); err != nil {
			t.Fatalf("check after reset = %v, want nil", err)
		}
	}

	out := buf.String()
	if got := strings.Count(out, "github rate limit reached"); got != 1 {
		t.Errorf("entering logs = %d, want 1\n%s", got, out)
	}
	if got := strings.Count(out, "github rate limit lifted"); got != 1 {
		t.Errorf("leaving logs = %d, want 1\n%s", got, out)
	}

	// An error that is not a rate limit leaves the gate open.
	gate.record(&domain.TrackerError{Kind: domain.ErrTrackerAuth, Status: http.StatusForbidden}, http.MethodGet, "/d")
	if err := gate.check(http.MethodGet, "/d"); err != nil {
		t.Errorf("check after non-rate-limit error = %v, want nil", err)
	}
}
