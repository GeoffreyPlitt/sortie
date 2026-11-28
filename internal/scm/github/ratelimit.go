package github

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
)

// defaultRateLimitWait is how long requests are held after a rate limit
// whose response names no reset time; GitHub asks for at least a minute.
const defaultRateLimitWait = time.Minute

// rateLimitPath is GitHub's rate-limit status endpoint, which no rate
// limit counts or refuses, so the gate never holds it.
const rateLimitPath = "/rate_limit"

// rateLimitResetAt returns the instant a rate-limited response says the
// limit lifts: X-RateLimit-Reset for a primary limit, Retry-After for a
// secondary one, else now plus [defaultRateLimitWait].
func rateLimitResetAt(h http.Header, now time.Time) time.Time {
	if h.Get("X-Ratelimit-Remaining") == "0" {
		if epoch, err := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64); err == nil && epoch > 0 {
			return time.Unix(epoch, 0)
		}
	}
	if secs, err := strconv.Atoi(h.Get("Retry-After")); err == nil && secs >= 0 {
		return now.Add(time.Duration(secs) * time.Second)
	}
	return now.Add(defaultRateLimitWait)
}

// formatReset renders a reset instant for error messages and logs.
func formatReset(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// rateLimitGate remembers a rate limit GitHub reported for one token and
// endpoint, and fails requests locally until it lifts, so a limited token
// is not spent on requests GitHub would refuse. Safe for concurrent use.
type rateLimitGate struct {
	mu     sync.Mutex
	until  time.Time // zero when not limited
	status int       // HTTP status of the response that set until
	now    func() time.Time
}

// rateLimitGates holds one gate per endpoint and token, shared by every
// client built for them: GitHub counts the limit per token.
var rateLimitGates sync.Map // map[string]*rateLimitGate

// sharedRateLimitGate returns the gate for baseURL and token.
func sharedRateLimitGate(baseURL, token string) *rateLimitGate {
	stored, _ := rateLimitGates.LoadOrStore(baseURL+"\x00"+token, &rateLimitGate{now: time.Now})
	gate, _ := stored.(*rateLimitGate)
	return gate
}

// check returns a rate-limited [*domain.TrackerError] while a recorded
// limit holds, and nil otherwise. It logs once when a limit has lifted.
func (g *rateLimitGate) check(method, path string) error {
	if path == rateLimitPath {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.until.IsZero() {
		return nil
	}
	if !g.now().Before(g.until) {
		slog.Info("github rate limit lifted, resuming requests", slog.String("reset", formatReset(g.until)))
		g.until = time.Time{}
		return nil
	}
	return &domain.TrackerError{
		Kind:           domain.ErrTrackerAPI,
		Message:        fmt.Sprintf("%s %s: rate limited until %s (request not sent)", method, path, formatReset(g.until)),
		Status:         g.status,
		RateLimitReset: g.until,
	}
}

// record notes the reset time of a rate-limited error, logging once when
// the gate starts holding requests. Any other error is ignored.
func (g *rateLimitGate) record(err error, method, path string) {
	var te *domain.TrackerError
	if !errors.As(err, &te) || te.RateLimitReset.IsZero() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !te.RateLimitReset.After(now) {
		return
	}
	entering := g.until.IsZero() || !now.Before(g.until)
	if entering || te.RateLimitReset.After(g.until) {
		g.until = te.RateLimitReset
		g.status = te.Status
	}
	if entering {
		slog.Warn("github rate limit reached, holding requests until reset",
			slog.String("reset", formatReset(g.until)),
			slog.Int("status", te.Status),
			slog.String("request", method+" "+path),
		)
	}
}
