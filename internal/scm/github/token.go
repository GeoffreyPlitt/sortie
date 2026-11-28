package github

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sortie-ai/sortie/internal/redact"
)

// tokenFilePrefix marks an api_key that names a file holding the token,
// such as a GitHub App installation token a supervisor rewrites before
// it expires: "file:/abs/path".
const tokenFilePrefix = "file:"

// tokenFileMaxAge is the longest a token read from a file is reused
// without reading the file again, even when its modification time and
// size are unchanged.
const tokenFileMaxAge = 30 * time.Second

// tokenFilePath returns the path an api_key of the form "file:/abs/path"
// names, and false for any other api_key.
func tokenFilePath(apiKey string) (string, bool) {
	trimmed := strings.TrimSpace(apiKey)
	if !strings.HasPrefix(trimmed, tokenFilePrefix) {
		return "", false
	}
	return strings.TrimPrefix(trimmed, tokenFilePrefix), true
}

// readTokenFile reads and trims the token held at path, which must be
// absolute. An empty token is an error.
func readTokenFile(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("api_key file path %q is not absolute", path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: the operator configures the token file path
	if err != nil {
		return "", fmt.Errorf("api_key file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("api_key file %q is empty", path)
	}
	return token, nil
}

// tokenSource supplies the token for the Authorization header: the
// configured api_key itself, or, for "file:/abs/path", the file's
// trimmed contents, read again when the file's modification time or size
// changes, or once [tokenFileMaxAge] has passed. Safe for concurrent use.
type tokenSource struct {
	static string // the token, when api_key names no file
	path   string // the token file, when it does

	mu      sync.Mutex
	token   string
	modTime time.Time
	size    int64
	readAt  time.Time
	now     func() time.Time
}

// newTokenSource returns the token source for a configured api_key.
func newTokenSource(apiKey string) *tokenSource {
	if path, ok := tokenFilePath(apiKey); ok {
		return &tokenSource{path: path, now: time.Now}
	}
	return &tokenSource{static: apiKey, now: time.Now}
}

// get returns the current token. A token file that cannot be read keeps
// the last token read from it, if any.
func (s *tokenSource) get() (string, error) {
	if s.path == "" {
		return s.static, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info, statErr := os.Stat(s.path)
	if s.token != "" && statErr == nil && info.ModTime().Equal(s.modTime) && info.Size() == s.size &&
		s.now().Sub(s.readAt) < tokenFileMaxAge {
		return s.token, nil
	}
	return s.readLocked()
}

// refresh reads the token file again at once and returns its token. For
// a plain api_key it returns the api_key.
func (s *tokenSource) refresh() (string, error) {
	if s.path == "" {
		return s.static, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLocked()
}

func (s *tokenSource) readLocked() (string, error) {
	info, statErr := os.Stat(s.path)
	token, err := readTokenFile(s.path)
	if err != nil {
		if s.token != "" {
			return s.token, nil
		}
		return "", err
	}
	if token != s.token {
		if s.token != "" {
			redact.Remove(s.token)
		}
		redact.Add("tracker.api_key.file", token)
		s.token = token
	}
	s.readAt = s.now()
	if statErr == nil {
		s.modTime, s.size = info.ModTime(), info.Size()
	}
	return s.token, nil
}

// validateAPIKeyFile reports why an api_key of the form "file:/abs/path"
// cannot supply a token, and nil when it can or names no file.
func validateAPIKeyFile(apiKey string) error {
	path, ok := tokenFilePath(apiKey)
	if !ok {
		return nil
	}
	if path == "" {
		return errors.New(`api_key "file:" names no path; use file:/abs/path`)
	}
	_, err := readTokenFile(path)
	return err
}
