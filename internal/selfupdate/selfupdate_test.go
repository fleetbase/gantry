package selfupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func serve(t *testing.T, bin []byte, version, sig string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".sig"):
			w.Write([]byte(sig))
		case strings.HasSuffix(r.URL.Path, ".version"):
			w.Write([]byte(version))
		default:
			w.Write(bin)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUpdate(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	keys := []ed25519.PublicKey{pub}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	signed := func(version string, bin []byte) string {
		return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, Statement(version, platform, bin)))
	}
	bin := []byte("new engine")
	exe := filepath.Join(t.TempDir(), "gantry")
	os.WriteFile(exe, []byte("old engine"), 0o755)
	untouched := func() {
		t.Helper()
		if b, _ := os.ReadFile(exe); string(b) != "old engine" {
			t.Fatal("a bad download touched the binary")
		}
	}
	try := func(srv *httptest.Server, current string) error {
		return Update(context.Background(), srv.Client(), srv.URL, keys, exe, current)
	}

	if err := try(serve(t, []byte("tampered"), "1.2.0", signed("1.2.0", bin)), "1.0.0"); err == nil {
		t.Fatal("installed a tampered engine")
	}
	untouched()

	// A claim that an old signed build is new.
	if err := try(serve(t, bin, "9.9.9", signed("1.2.0", bin)), "1.0.0"); err == nil {
		t.Fatal("trusted a version the signature doesn't cover")
	}
	untouched()

	// A signed manifest served as the program: the signature is over the file, not a statement.
	file := []byte("schema: 1\n")
	if err := try(serve(t, file, "9.9.9", base64.StdEncoding.EncodeToString(ed25519.Sign(priv, file))), "1.0.0"); err == nil {
		t.Fatal("installed a signed manifest as the engine")
	}
	untouched()

	// An old signed engine served again.
	if err := try(serve(t, bin, "1.0.0", signed("1.0.0", bin)), "1.1.0"); err == nil {
		t.Fatal("went backwards")
	}
	untouched()

	if err := try(serve(t, bin, "1.2.0", signed("1.2.0", bin)), "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new engine" {
		t.Fatal(string(b))
	}
}
