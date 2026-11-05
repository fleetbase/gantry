// Package support builds the support bundle I02 and M10 offer: enough for us to see what went wrong,
// with every secret removed. The customer can read it first with --preview.
package support

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/health"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/stack"
)

// Redactor removes known secret values, then anything shaped like a secret.
type Redactor struct{ known []string }

// LoadRedactor reads every value in secrets/, so a secret is removed wherever it turns up.
func LoadRedactor(home string) (*Redactor, error) {
	dir := filepath.Join(home, "secrets")
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".env") {
			continue
		}
		vals, err := stack.ReadEnv(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		for k, v := range vals {
			if isSecretName(k) && len(v) >= 4 {
				seen[v] = true
			}
		}
	}
	r := &Redactor{}
	for v := range seen {
		r.known = append(r.known, v)
	}
	// Longest first, so one secret containing another can't leave a tail behind.
	sort.Slice(r.known, func(i, j int) bool { return len(r.known[i]) > len(r.known[j]) })
	return r, nil
}

var secretName = regexp.MustCompile(`(?i)(key|secret|password|passwd|pwd|token|database_url|auth)`)

func isSecretName(name string) bool { return secretName.MatchString(name) }

var patterns = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://[^\s:/@]*:)[^\s@/]+(@)`), `${1}[removed]${2}`},
	{regexp.MustCompile(`base64:[A-Za-z0-9+/=]{16,}`), `[removed]`},
	{regexp.MustCompile(`(?i)\b((?:[a-z0-9_.-]*)(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|auth[_-]?key)[a-z0-9_.-]*["']?\s*[:=]\s*["']?)[^\s"',}]+`), `${1}[removed]`},
	{regexp.MustCompile(`(?i)(authorization:\s*)[^\r\n]+`), `${1}[removed]`},
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), `[removed]`},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), `[removed]`},
}

// Clean removes secrets from text.
func (r *Redactor) Clean(s string) string {
	for _, v := range r.known {
		s = strings.ReplaceAll(s, v, "[removed]")
	}
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.with)
	}
	return s
}

// Item is one file in a bundle.
type Item struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

// Collect gathers the bundle's contents, already cleaned. secrets/ is never read for its contents
// except to learn what to remove.
func Collect(ctx context.Context, s *stack.Stack, c config.Config, report health.Report) ([]Item, error) {
	red, err := LoadRedactor(s.Home)
	if err != nil {
		return nil, err
	}
	var items []Item
	add := func(name, body string) { items = append(items, Item{Name: name, Body: red.Clean(body)}) }

	if b, err := json.MarshalIndent(report, "", "  "); err == nil {
		add("status.json", string(b))
	}
	if b, err := os.ReadFile(config.Path(s.Home)); err == nil {
		add("config.yml", string(b))
	}
	if b, err := os.ReadFile(journal.Path(s.Home)); err == nil {
		add("journal.json", string(b))
	}
	if v := s.CurrentVersion(); v != "" {
		if res, err := s.Compose(ctx, v, "ps", "--all"); err == nil {
			add("containers.txt", res.Stdout)
		}
		for _, svc := range []string{"application", "queue", "scheduler", "socket", "console", "proxy", "database", "cache"} {
			if res, err := s.Compose(ctx, v, "logs", "--tail", "500", "--no-color", svc); err == nil {
				add("logs/"+svc+".txt", res.Stdout+res.Stderr)
			}
		}
	}
	return items, nil
}

// Write saves a bundle as a .tar.gz in logs/ and returns its path.
func Write(home string, items []Item) (string, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, it := range items {
		if err := tw.WriteHeader(&tar.Header{Name: it.Name, Mode: 0o600, Size: int64(len(it.Body)), ModTime: time.Now()}); err != nil {
			return "", err
		}
		if _, err := tw.Write([]byte(it.Body)); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	path := filepath.Join(home, "logs", fmt.Sprintf("support-%s.tar.gz", time.Now().UTC().Format("20060102-150405")))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, buf.Bytes(), 0o600)
}
