package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/httpkit"
	"github.com/sortie-ai/sortie/internal/registry"
)

// writeToken writes token to path and sets its modification time.
func writeToken(t *testing.T, path, token string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("chtimes token file: %v", err)
	}
}

func TestTokenSource_FileReReadOnModTimeChange(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "token")
	mtime := time.Unix(1_800_000_000, 0)
	writeToken(t, path, "  tok-1\n", mtime)

	now := time.Unix(1_900_000_000, 0)
	src := newTokenSource("file:" + path)
	src.now = func() time.Time { return now }

	mustGet := func(want string) {
		t.Helper()
		got, err := src.get()
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got != want {
			t.Errorf("get = %q, want %q", got, want)
		}
	}
	mustGet("tok-1")

	// Same size and modification time: the cached token is reused.
	writeToken(t, path, "  tok-X\n", mtime)
	mustGet("tok-1")

	// A new modification time is read at once.
	writeToken(t, path, "tok-2\n", mtime.Add(time.Second))
	mustGet("tok-2")

	// An unchanged-looking file is read again once the cache ages out.
	writeToken(t, path, "tok-3\n", mtime.Add(time.Second))
	mustGet("tok-2")
	now = now.Add(tokenFileMaxAge)
	mustGet("tok-3")

	// A file that cannot be read keeps the last token.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	now = now.Add(tokenFileMaxAge)
	mustGet("tok-3")
}

func TestTokenSource_PlainTokenUnchanged(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"ghp_plain", " spaced-token ", "file-like-but-not:x"} {
		src := newTokenSource(key)
		if got, err := src.get(); err != nil || got != key {
			t.Errorf("get(%q) = %q, %v; want the api_key unchanged", key, got, err)
		}
		if got, err := src.refresh(); err != nil || got != key {
			t.Errorf("refresh(%q) = %q, %v; want the api_key unchanged", key, got, err)
		}
	}
}

func TestClient_PlainTokenSentAsBefore(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := newGitHubClient(srv.URL, "ghp_plain", "sortie/test")
	_, _, err := client.Get(context.Background(), "/user", nil)
	assertClientError(t, err, domain.ErrTrackerAuth)
	if gotAuth != "Bearer ghp_plain" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer ghp_plain")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server hits = %d, want 1 (a plain token is not retried on 401)", got)
	}
}

func TestClient_TokenFile401ReReadsAndRetriesOnce(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "old", time.Unix(1_800_000_000, 0))

	var hits atomic.Int32
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer new" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{}`)) //nolint:errcheck // test helper
			return
		}
		// The rotation lands while the request is in flight.
		if n == 1 {
			writeToken(t, path, "new", time.Unix(1_800_000_100, 0))
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := newGitHubClient(srv.URL, "file:"+path, "sortie/test")
	if _, err := client.Send(context.Background(), http.MethodPost, "/repos/o/r/issues/1/labels", strings.NewReader(`{"labels":["x"]}`)); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if want := "Bearer old|Bearer new"; strings.Join(auths, "|") != want {
		t.Errorf("Authorization sent = %q, want %q", auths, want)
	}
}

func TestClient_TokenFile401RetriesAtMostOnce(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "tok-0", time.Unix(1_800_000_000, 0))

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		// Every refusal comes with a fresh token on disk.
		writeToken(t, path, "tok-"+strconv.Itoa(int(n)), time.Unix(1_800_000_000+int64(n), 0))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := newGitHubClient(srv.URL, "file:"+path, "sortie/test")
	_, _, err := client.Get(context.Background(), "/user", nil)
	assertClientError(t, err, domain.ErrTrackerAuth)
	if got := hits.Load(); got != 2 {
		t.Errorf("server hits = %d, want 2 (one retry)", got)
	}
}

func TestClient_TokenFileMissingFailsWithoutRequest(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newGitHubClient(srv.URL, "file:"+filepath.Join(t.TempDir(), "absent"), "sortie/test")
	_, _, err := client.Get(context.Background(), "/user", nil)
	assertClientError(t, err, domain.ErrTrackerAuth)
	if got := hits.Load(); got != 0 {
		t.Errorf("server hits = %d, want 0", got)
	}
}

func TestClient_RateLimitGateKeyStableAcrossRotation(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "before", time.Unix(1_800_000_000, 0))
	reset := time.Now().Add(time.Hour)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("X-Ratelimit-Remaining", "0")
		w.Header().Set("X-Ratelimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	apiKey := "file:" + path
	client := newGitHubClient(srv.URL, apiKey, "sortie/test")
	if _, _, err := client.Get(context.Background(), "/repos/o/r/issues", nil); !domain.IsRateLimited(err) {
		t.Fatalf("first Get: %v, want rate limited", err)
	}

	writeToken(t, path, "after", time.Unix(1_800_000_100, 0))
	for _, c := range []*httpkit.Client{client, newGitHubClient(srv.URL, apiKey, "sortie/test")} {
		if _, _, err := c.Get(context.Background(), "/repos/o/r/issues", nil); !domain.IsRateLimited(err) {
			t.Errorf("Get after rotation: %v, want rate limited", err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server hits = %d, want 1 (the limit outlives the rotated token)", got)
	}
}

func TestValidateAPIKeyFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	writeToken(t, good, "tok\n", time.Now())
	empty := filepath.Join(dir, "empty")
	writeToken(t, empty, " \n", time.Now())

	tests := []struct {
		name    string
		apiKey  string
		wantErr string
	}{
		{"plain token", "ghp_x", ""},
		{"readable file", "file:" + good, ""},
		{"missing file", "file:" + filepath.Join(dir, "absent"), "no such file"},
		{"empty file", "file:" + empty, "is empty"},
		{"relative path", "file:token", "not absolute"},
		{"no path", "file:", "names no path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateAPIKeyFile(tt.apiKey)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("validateAPIKeyFile(%q) = %v, want nil", tt.apiKey, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("validateAPIKeyFile(%q) = %v, want error containing %q", tt.apiKey, err, tt.wantErr)
			}
		})
	}

	diags := validateConfig(registry.TrackerConfigFields{
		Kind:    "github",
		Project: "o/r",
		APIKey:  "file:" + filepath.Join(dir, "absent"),
	})
	found := false
	for _, d := range diags {
		if d.Check == "tracker.api_key.file" && d.Severity == "error" {
			found = true
		}
	}
	if !found {
		t.Errorf("validateConfig diags = %+v, want a tracker.api_key.file error", diags)
	}
}
