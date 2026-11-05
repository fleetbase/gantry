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
	"strings"
	"testing"
)

func serve(t *testing.T, bin []byte, sig string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sig") {
			w.Write([]byte(sig))
			return
		}
		w.Write(bin)
	}))
}

func TestUpdateChecksTheSignature(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	bin := []byte("new engine")
	exe := filepath.Join(t.TempDir(), "gantry")
	os.WriteFile(exe, []byte("old engine"), 0o755)

	bad := serve(t, []byte("tampered"), base64.StdEncoding.EncodeToString(ed25519.Sign(priv, bin)))
	defer bad.Close()
	if err := Update(context.Background(), bad.Client(), bad.URL, []ed25519.PublicKey{pub}, exe); err == nil {
		t.Fatal("installed a tampered engine")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old engine" {
		t.Fatal("a bad download touched the binary")
	}

	good := serve(t, bin, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, bin)))
	defer good.Close()
	if err := Update(context.Background(), good.Client(), good.URL, []ed25519.PublicKey{pub}, exe); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new engine" {
		t.Fatal(string(b))
	}
}
