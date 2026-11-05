// Package selfupdate replaces the engine binary with a newer signed release.
package selfupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/manifest"
)

// DefaultBaseURL is where engine releases are published.
const DefaultBaseURL = "https://github.com/fleetbase/gantry/releases/latest/download"

// Statement is what an engine release's signature covers. Signing the file alone would let an old signed engine be
// served again, or a signed manifest be installed as the program, since the same key signs both.
func Statement(version, platform string, binary []byte) []byte {
	sum := sha256.Sum256(binary)
	return []byte("gantry-engine\n" + version + "\n" + platform + "\n" + hex.EncodeToString(sum[:]))
}

// Update downloads the binary for this machine, checks its signature and swaps it into place. A bad download, or one
// that isn't newer than current, leaves the binary alone. current is "dev" in a development build, which takes any.
func Update(ctx context.Context, client *http.Client, baseURL string, keys []ed25519.PublicKey, exe, current string) error {
	if len(keys) == 0 {
		return failure.New(failure.SignatureInvalid, "this engine has no release keys")
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	name := "gantry_" + platform
	bin, err := get(ctx, client, baseURL+"/"+name, 256<<20)
	if err != nil {
		return failure.Wrap(failure.Internal, "can't download the engine", err)
	}
	versionRaw, err := get(ctx, client, baseURL+"/"+name+".version", 64)
	if err != nil {
		return failure.Wrap(failure.SignatureInvalid, "can't download the engine's version", err)
	}
	version := strings.TrimSpace(string(versionRaw))
	sig, err := get(ctx, client, baseURL+"/"+name+".sig", 4096)
	if err != nil {
		return failure.Wrap(failure.SignatureInvalid, "can't download the engine's signature", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil {
		return failure.Wrap(failure.SignatureInvalid, "the signature isn't valid base64", err)
	}
	statement := Statement(version, platform, bin)
	ok := false
	for _, k := range keys {
		ok = ok || ed25519.Verify(k, statement, raw)
	}
	if !ok {
		return failure.New(failure.SignatureInvalid, "the engine download doesn't match its signature")
	}
	if current != "dev" {
		have, err := manifest.ParseVersion(current)
		if err != nil {
			return failure.Wrap(failure.Internal, "can't read this engine's version", err)
		}
		next, err := manifest.ParseVersion(version)
		if err != nil {
			return failure.Wrap(failure.SignatureInvalid, "can't read the download's version", err)
		}
		if next.Compare(have) <= 0 {
			return failure.New(failure.VersionPath, fmt.Sprintf("%s isn't newer than this engine's %s", version, current))
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".gantry-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), exe)
}

func get(ctx context.Context, c *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}
