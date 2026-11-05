// Package selfupdate replaces the engine binary with a newer signed release.
package selfupdate

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fleetbase/gantry/internal/failure"
)

// DefaultBaseURL is where engine releases are published.
const DefaultBaseURL = "https://github.com/fleetbase/gantry/releases/latest/download"

// Update downloads the binary for this machine, checks its signature and swaps it into place. A bad
// download leaves the current binary alone.
func Update(ctx context.Context, client *http.Client, baseURL string, keys []ed25519.PublicKey, exe string) error {
	if len(keys) == 0 {
		return failure.New(failure.SignatureInvalid, "this engine has no release keys")
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	name := fmt.Sprintf("gantry_%s_%s", runtime.GOOS, runtime.GOARCH)
	bin, err := get(ctx, client, baseURL+"/"+name, 256<<20)
	if err != nil {
		return failure.Wrap(failure.Internal, "can't download the engine", err)
	}
	sig, err := get(ctx, client, baseURL+"/"+name+".sig", 4096)
	if err != nil {
		return failure.Wrap(failure.SignatureInvalid, "can't download the engine's signature", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil {
		return failure.Wrap(failure.SignatureInvalid, "the signature isn't valid base64", err)
	}
	ok := false
	for _, k := range keys {
		ok = ok || ed25519.Verify(k, bin, raw)
	}
	if !ok {
		return failure.New(failure.SignatureInvalid, "the engine download doesn't match its signature")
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
