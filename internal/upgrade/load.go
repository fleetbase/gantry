package upgrade

import (
	"crypto/ed25519"
	"os"
	"path/filepath"

	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/manifest"
)

// loadVerified rereads a saved manifest and checks its signature again, so a file changed on disk
// while the server was down isn't trusted.
func loadVerified(dir string, keys []ed25519.PublicKey) (*manifest.Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.yml"))
	if err != nil {
		return nil, failure.Wrap(failure.ManifestInvalid, "the saved manifest is missing", err)
	}
	sig, err := os.ReadFile(filepath.Join(dir, "manifest.yml.sig"))
	if err != nil {
		return nil, failure.Wrap(failure.SignatureInvalid, "the saved signature is missing", err)
	}
	return manifest.Verify(raw, sig, keys)
}
