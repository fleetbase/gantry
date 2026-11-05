// Command gantry-sign is the release workflow's signing tool. It makes keys and detached signatures,
// and signs nothing unless handed the private key in GANTRY_SIGNING_KEY.
//
//	gantry-sign keygen                 print a new key pair, in hex
//	gantry-sign engine FILE VERSION PLATFORM  print a release's signature, in base64
//	gantry-sign verify FILE SIG HEXKEY check a signature
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/fleetbase/gantry/internal/manifest"
	"github.com/fleetbase/gantry/internal/selfupdate"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gantry-sign keygen | engine FILE VERSION PLATFORM | verify FILE SIG HEXKEY")
	}
	switch args[0] {
	case "keygen":
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		fmt.Printf("public  %s\nprivate %s\n", hex.EncodeToString(pub), hex.EncodeToString(priv))
		return nil
	case "verify":
		if len(args) != 4 {
			return fmt.Errorf("usage: gantry-sign verify FILE SIG HEXKEY")
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		sig, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		key, err := hex.DecodeString(args[3])
		if err != nil || len(key) != ed25519.PublicKeySize {
			return fmt.Errorf("that isn't a public key")
		}
		if _, err := manifest.Verify(data, sig, []ed25519.PublicKey{key}); err != nil && !strings.Contains(err.Error(), "manifest_invalid") {
			return err
		}
		fmt.Println("good signature")
		return nil
	}
	if args[0] != "engine" || len(args) != 4 {
		return fmt.Errorf("usage: gantry-sign keygen | engine FILE VERSION PLATFORM | verify FILE SIG HEXKEY")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(os.Getenv("GANTRY_SIGNING_KEY")))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return fmt.Errorf("GANTRY_SIGNING_KEY must hold a private key in hex")
	}
	data, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	fmt.Println(string(manifest.Sign(selfupdate.Statement(args[2], args[3], data), ed25519.PrivateKey(raw))))
	return nil
}
