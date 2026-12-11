package manifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/fleetbase/gantry/internal/failure"
)

const good = `schema: 1
version: v0.7.77
min_from: v0.7.76
engine_min: 1.0.0
risk: safe
stop: false
migrations: true
downtime_minutes: 2
notes: Fixes.
steps:
  - id: retention
    kind: before-upgrade
    ack: setting
    text: Retention starts.
    setting: fleetops.telematics.retention
images:
  api: fleetbase/fleetbase-api@sha256:` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `
  console: fleetbase/fleetbase-console@sha256:` + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" + `
  console_builder: fleetbase/fleetbase-console-builder@sha256:` + "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" + `
  socket: fleetbase/fleetbase-socket@sha256:` + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" + `
stack: { url: "https://example.com/stack.tar.gz", sha256: ` + "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd" + ` }
`

func keys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func wantCode(t *testing.T, err error, c failure.Code) {
	t.Helper()
	if failure.CodeOf(err) != c || err == nil {
		t.Fatalf("got %v, want code %s", err, c)
	}
}

func TestVerifyGood(t *testing.T) {
	pub, priv := keys(t)
	m, err := Verify([]byte(good), Sign([]byte(good), priv), []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "v0.7.77" || len(m.Steps) != 1 {
		t.Fatalf("%+v", m)
	}
}

func TestVerifyAcceptsTheNextKey(t *testing.T) {
	cur, _ := keys(t)
	next, priv := keys(t)
	if _, err := Verify([]byte(good), Sign([]byte(good), priv), []ed25519.PublicKey{cur, next}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRefusesTampering(t *testing.T) {
	pub, priv := keys(t)
	sig := Sign([]byte(good), priv)
	tampered := strings.Replace(good, "aaaaaaaa", "eeeeeeee", 1)
	_, err := Verify([]byte(tampered), sig, []ed25519.PublicKey{pub})
	wantCode(t, err, failure.SignatureInvalid)
}

func TestVerifyRefusesAnotherKey(t *testing.T) {
	pub, _ := keys(t)
	_, other := keys(t)
	_, err := Verify([]byte(good), Sign([]byte(good), other), []ed25519.PublicKey{pub})
	wantCode(t, err, failure.SignatureInvalid)
}

func TestVerifyRefusesAMissingSignatureAndNoKeys(t *testing.T) {
	pub, priv := keys(t)
	_, err := Verify([]byte(good), nil, []ed25519.PublicKey{pub})
	wantCode(t, err, failure.SignatureInvalid)
	_, err = Verify([]byte(good), Sign([]byte(good), priv), nil)
	wantCode(t, err, failure.SignatureInvalid)
}

func TestParseRefusesUnpinnedImagesAndUnknownFields(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(good, "fleetbase/fleetbase-api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "fleetbase/fleetbase-api:latest", 1)))
	wantCode(t, err, failure.ManifestInvalid)
	_, err = Parse([]byte(good + "exec: rm -rf /\n"))
	wantCode(t, err, failure.ManifestInvalid)
}

func TestCheckPath(t *testing.T) {
	m, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CheckPath("v0.7.76"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, m.CheckPath("v0.7.75"), failure.VersionPath)
	wantCode(t, m.CheckPath("v0.7.77"), failure.VersionPath)
	wantCode(t, m.CheckPath("v0.8.0"), failure.VersionPath)
}

func TestUnpackRefusesEscapes(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("x")
	if err := tw.WriteHeader(&tar.Header{Name: "../../evil", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write(body)
	tw.Close()
	gz.Close()
	if err := Unpack(&buf, t.TempDir()); err == nil {
		t.Fatal("archive escaped")
	}
}
