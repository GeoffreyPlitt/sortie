package github

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/httpkit"
)

// newGitHubClient builds a client authorized by apiKey: a token, or
// "file:/abs/path" for a token read from that file (see [tokenSource]).
// The rate-limit gate is keyed by apiKey as configured, so a rotated
// token keeps the limit of the token it replaced.
func newGitHubClient(baseURL, apiKey, userAgent string) *httpkit.Client {
	trimmedBaseURL := strings.TrimRight(baseURL, "/")
	tokens := newTokenSource(apiKey)
	gate := sharedRateLimitGate(trimmedBaseURL, apiKey)

	return httpkit.NewClient(httpkit.ClientOptions{
		BaseURL: trimmedBaseURL,
		Timeout: 30 * time.Second,
		Authorize: func(req *http.Request) {
			if token, err := tokens.get(); err == nil {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			req.Header.Set("Accept", "application/vnd.github+json")
			req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
			req.Header.Set("User-Agent", userAgent)
		},
		ClassifyError: func(resp *http.Response, method, path string) error {
			err := classifyHTTPError(resp, method, path)
			gate.record(err, method, path)
			return err
		},
		ClassifyTransport: httpkit.ClassifyTransport,
		Gate: func(method, path string) error {
			if err := gate.check(method, path); err != nil {
				return err
			}
			if _, err := tokens.get(); err != nil {
				return &domain.TrackerError{
					Kind:    domain.ErrTrackerAuth,
					Message: fmt.Sprintf("%s %s: no token: %v", method, path, err),
				}
			}
			return nil
		},
		// A 401 re-reads a token file at once and retries when the token
		// it holds is not the one refused, as when it rotated mid-flight.
		Reauthorize: func(refused *http.Request) bool {
			token, err := tokens.refresh()
			return err == nil && refused.Header.Get("Authorization") != "Bearer "+token
		},
	})
}

const maxErrorBody = 512

func classifyHTTPError(resp *http.Response, method, path string) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	_, _ = io.Copy(io.Discard, resp.Body)
	detail := string(snippet)

	switch {
	case resp.StatusCode == http.StatusBadRequest:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerPayload,
			Message: fmt.Sprintf("%s %s: bad request: %s", method, path, detail),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusUnauthorized:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerAuth,
			Message: fmt.Sprintf("%s %s: bad credentials", method, path),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusForbidden:
		if resp.Header.Get("X-Ratelimit-Remaining") == "0" {
			reset := rateLimitResetAt(resp.Header, time.Now())
			return &domain.TrackerError{
				Kind:           domain.ErrTrackerAPI,
				Message:        fmt.Sprintf("%s %s: rate limited (primary) until %s", method, path, formatReset(reset)),
				Status:         resp.StatusCode,
				RateLimitReset: reset,
			}
		}
		if strings.Contains(strings.ToLower(detail), "rate limit") {
			reset := rateLimitResetAt(resp.Header, time.Now())
			message := fmt.Sprintf("%s %s: rate limited (secondary)", method, path)
			if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
				message += fmt.Sprintf(" (retry after %s seconds)", retryAfter)
			}
			return &domain.TrackerError{
				Kind:           domain.ErrTrackerAPI,
				Message:        message + " until " + formatReset(reset),
				Status:         resp.StatusCode,
				RateLimitReset: reset,
			}
		}
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerAuth,
			Message: fmt.Sprintf("%s %s: insufficient permissions", method, path),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusNotFound:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerNotFound,
			Message: fmt.Sprintf("%s %s: not found", method, path),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusGone:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerAPI,
			Message: fmt.Sprintf("%s %s: gone (410): %s", method, path, detail),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusMethodNotAllowed:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerAPI,
			Message: fmt.Sprintf("%s %s: method not allowed: %s", method, path, detail),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusConflict:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerAPI,
			Message: fmt.Sprintf("%s %s: conflict: %s", method, path, detail),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusUnprocessableEntity:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerPayload,
			Message: fmt.Sprintf("%s %s: validation failed: %s", method, path, detail),
			Status:  resp.StatusCode,
		}

	case resp.StatusCode == http.StatusTooManyRequests:
		reset := rateLimitResetAt(resp.Header, time.Now())
		message := fmt.Sprintf("%s %s: rate limited", method, path)
		if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
			message += fmt.Sprintf(" (retry after %s seconds)", retryAfter)
		}
		return &domain.TrackerError{
			Kind:           domain.ErrTrackerAPI,
			Message:        message + " until " + formatReset(reset),
			Status:         resp.StatusCode,
			RateLimitReset: reset,
		}

	case resp.StatusCode >= 500:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerTransport,
			Message: fmt.Sprintf("%s %s: server error %d: %s", method, path, resp.StatusCode, detail),
			Status:  resp.StatusCode,
		}

	default:
		return &domain.TrackerError{
			Kind:    domain.ErrTrackerAPI,
			Message: fmt.Sprintf("%s %s: unexpected status %d: %s", method, path, resp.StatusCode, detail),
			Status:  resp.StatusCode,
		}
	}
}
