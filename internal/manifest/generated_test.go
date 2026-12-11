package manifest

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
)

// What scripts/release-manifest.py prints in fleetbase/fleetbase: yaml.safe_dump with the steps empty.
const fromReleaseScript = `schema: 1
version: v0.7.76
min_from: v0.7.76
engine_min: 1.1.0
risk: safe
stop: false
migrations: true
downtime_minutes: 2
notes: First release with the production stack.
steps: []
images:
  api: fleetbase/fleetbase-api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  console: fleetbase/fleetbase-console@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  console_builder: fleetbase/fleetbase-console-builder@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
  socket: fleetbase/fleetbase-socket@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
stack:
  url: https://example.com/stack.tar.gz
  sha256: dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
`

func TestAcceptsWhatTheReleaseScriptMakes(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	m, err := Verify([]byte(fromReleaseScript), Sign([]byte(fromReleaseScript), priv), []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if m.Risk != RiskSafe || m.Stack.SHA256[0] != 'd' {
		t.Fatalf("%+v", m)
	}
}
