// Package manifest reads and verifies signed release manifests. The signature covers the exact
// bytes of the file, and the file pins image digests and the stack archive's hash, so one
// signature covers everything that runs.
package manifest

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/fleetbase/gantry/internal/failure"
)

// CurrentKey and NextKey are the release public keys, hex encoded, set with -ldflags when a
// release is built. An engine with neither refuses every manifest.
var (
	CurrentKey = ""
	NextKey    = ""
)

// DefaultBaseURL is where releases publish manifest.yml, manifest.yml.sig and the stack archive.
const DefaultBaseURL = "https://github.com/fleetbase/fleetbase/releases"

// Risk levels.
const (
	RiskSafe   = "safe"
	RiskReview = "review"
	RiskAction = "action"
)

// Step is something the customer has to know or do around an upgrade.
type Step struct {
	ID      string `yaml:"id" json:"id"`
	Kind    string `yaml:"kind" json:"kind"` // before-upgrade, after-upgrade
	Ack     string `yaml:"ack" json:"ack"`   // read, setting
	Text    string `yaml:"text" json:"text"`
	Setting string `yaml:"setting,omitempty" json:"setting,omitempty"`
}

// Images are pinned by digest. ConsoleBuilder is the console's source with its dependencies installed:
// the console takes its API address at build time, so each server builds its own from it.
type Images struct {
	API            string `yaml:"api" json:"api"`
	Console        string `yaml:"console" json:"console"`
	ConsoleBuilder string `yaml:"console_builder" json:"console_builder"`
	Socket         string `yaml:"socket" json:"socket"`
}

// Stack is the compose stack's archive.
type Stack struct {
	URL    string `yaml:"url" json:"url"`
	SHA256 string `yaml:"sha256" json:"sha256"`
}

// Manifest is manifest.yml.
type Manifest struct {
	Schema          int    `yaml:"schema" json:"schema"`
	Version         string `yaml:"version" json:"version"`
	MinFrom         string `yaml:"min_from" json:"min_from"`
	EngineMin       string `yaml:"engine_min" json:"engine_min"`
	Risk            string `yaml:"risk" json:"risk"`
	Stop            bool   `yaml:"stop" json:"stop"`
	Migrations      bool   `yaml:"migrations" json:"migrations"`
	DowntimeMinutes int    `yaml:"downtime_minutes" json:"downtime_minutes"`
	Notes           string `yaml:"notes" json:"notes"`
	Steps           []Step `yaml:"steps,omitempty" json:"steps,omitempty"`
	Images          Images `yaml:"images" json:"images"`
	Stack           Stack  `yaml:"stack" json:"stack"`
}

var digestRef = regexp.MustCompile(`^[a-z0-9./_-]+@sha256:[0-9a-f]{64}$`)

// Parse reads a manifest without trusting it.
func Parse(data []byte) (*Manifest, error) {
	var m Manifest
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, failure.Wrap(failure.ManifestInvalid, "can't read the manifest", err)
	}
	return &m, m.Validate()
}

// Validate checks a complete manifest. Everything the engine will act on has to be pinned.
func (m *Manifest) Validate() error {
	bad := func(msg string) error { return failure.New(failure.ManifestInvalid, msg) }
	if m.Schema != 1 {
		return bad(fmt.Sprintf("unknown manifest schema %d", m.Schema))
	}
	for name, v := range map[string]string{"version": m.Version, "min_from": m.MinFrom} {
		if _, err := ParseVersion(v); err != nil {
			return bad(name + ": " + err.Error())
		}
	}
	if _, err := ParseVersion(m.EngineMin); err != nil {
		return bad("engine_min: " + err.Error())
	}
	switch m.Risk {
	case RiskSafe, RiskReview, RiskAction:
	default:
		return bad("risk must be safe, review or action")
	}
	seen := map[string]bool{}
	for _, s := range m.Steps {
		if s.ID == "" || s.Text == "" || seen[s.ID] {
			return bad("every step needs a unique id and text")
		}
		seen[s.ID] = true
		if s.Kind != "before-upgrade" && s.Kind != "after-upgrade" {
			return bad("step " + s.ID + ": kind must be before-upgrade or after-upgrade")
		}
		if s.Ack != "read" && s.Ack != "setting" {
			return bad("step " + s.ID + ": ack must be read or setting")
		}
		if s.Ack == "setting" && s.Setting == "" {
			return bad("step " + s.ID + ": ack setting needs a setting")
		}
	}
	for name, ref := range map[string]string{"api": m.Images.API, "console": m.Images.Console, "console_builder": m.Images.ConsoleBuilder, "socket": m.Images.Socket} {
		if !digestRef.MatchString(ref) {
			return bad("image " + name + " must be pinned by digest")
		}
	}
	if !strings.HasPrefix(m.Stack.URL, "https://") {
		return bad("stack url must be https")
	}
	if len(m.Stack.SHA256) != 64 {
		return bad("stack sha256 must be 64 hex characters")
	}
	if _, err := hex.DecodeString(m.Stack.SHA256); err != nil {
		return bad("stack sha256 must be hex")
	}
	return nil
}

// Keys returns the public keys this engine trusts.
func Keys() []ed25519.PublicKey {
	var keys []ed25519.PublicKey
	for _, h := range []string{CurrentKey, NextKey} {
		if b, err := hex.DecodeString(h); err == nil && len(b) == ed25519.PublicKeySize {
			keys = append(keys, ed25519.PublicKey(b))
		}
	}
	return keys
}

// Verify checks a base64 detached signature over the manifest bytes, then parses them. Nothing
// is parsed until the signature is good.
func Verify(data, sig []byte, keys []ed25519.PublicKey) (*Manifest, error) {
	if len(keys) == 0 {
		return nil, failure.New(failure.SignatureInvalid, "this engine has no release keys")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil {
		return nil, failure.Wrap(failure.SignatureInvalid, "the signature isn't valid base64", err)
	}
	for _, k := range keys {
		if ed25519.Verify(k, data, raw) {
			return Parse(data)
		}
	}
	return nil, failure.New(failure.SignatureInvalid, "the manifest's signature doesn't match")
}

// Sign makes the base64 signature for a manifest. Only the release workflow holds a private key.
func Sign(data []byte, key ed25519.PrivateKey) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)))
}

// Version is vMAJOR.MINOR.PATCH.
type Version struct{ Major, Minor, Patch int }

var versionRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// ParseVersion reads a version.
func ParseVersion(s string) (Version, error) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("%q isn't a version", s)
	}
	var v Version
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	v.Patch, _ = strconv.Atoi(m[3])
	return v, nil
}

// Compare returns -1, 0 or 1.
func (v Version) Compare(o Version) int {
	for _, p := range [][2]int{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}} {
		if p[0] != p[1] {
			if p[0] < p[1] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// CheckPath says whether an install on from can move straight to this release. It refuses going
// backwards: going back is a rollback, which restores data too.
func (m *Manifest) CheckPath(from string) error {
	f, err := ParseVersion(from)
	if err != nil {
		return failure.Wrap(failure.VersionPath, "current version", err)
	}
	to, _ := ParseVersion(m.Version)
	floor, _ := ParseVersion(m.MinFrom)
	if f.Compare(to) >= 0 {
		return failure.New(failure.VersionPath, fmt.Sprintf("already on %s, which isn't older than %s", from, m.Version))
	}
	if f.Compare(floor) < 0 {
		return failure.New(failure.VersionPath, fmt.Sprintf("%s can only be reached from %s or later", m.Version, m.MinFrom))
	}
	return nil
}

// Fetcher downloads releases.
type Fetcher struct {
	Client  *http.Client
	BaseURL string
	Keys    []ed25519.PublicKey
}

func (f *Fetcher) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := f.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}

// Fetch downloads and verifies a release's manifest. An empty version means the latest. It also
// returns the raw bytes and signature, which are kept next to the stack.
func (f *Fetcher) Fetch(ctx context.Context, version string) (*Manifest, []byte, []byte, error) {
	base := f.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	prefix := base + "/latest/download"
	if version != "" {
		prefix = base + "/download/" + version
	}
	data, err := f.get(ctx, prefix+"/manifest.yml", 1<<20)
	if err != nil {
		return nil, nil, nil, failure.Wrap(failure.ManifestInvalid, "can't download the manifest", err)
	}
	sig, err := f.get(ctx, prefix+"/manifest.yml.sig", 4096)
	if err != nil {
		return nil, nil, nil, failure.Wrap(failure.SignatureInvalid, "can't download the signature", err)
	}
	m, err := Verify(data, sig, f.Keys)
	if err != nil {
		return nil, nil, nil, err
	}
	return m, data, sig, nil
}

// FetchStack downloads the stack archive named by a verified manifest, checks its hash and
// unpacks it into dir.
func (f *Fetcher) FetchStack(ctx context.Context, m *Manifest, dir string) error {
	data, err := f.get(ctx, m.Stack.URL, 32<<20)
	if err != nil {
		return failure.Wrap(failure.ManifestInvalid, "can't download the stack", err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != m.Stack.SHA256 {
		return failure.New(failure.SignatureInvalid, "the stack archive doesn't match the signed hash")
	}
	return Unpack(strings.NewReader(string(data)), dir)
}

// Unpack extracts a .tar.gz into dir, refusing anything that would land outside it.
func Unpack(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(root, h.Name)
		if target != root && !strings.HasPrefix(target, root+string(os.PathSeparator)) {
			return fmt.Errorf("archive path %q escapes the stack folder", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(h.Mode)&0o755|0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, io.LimitReader(tr, 16<<20)); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q isn't a file or folder", h.Name)
		}
	}
}
