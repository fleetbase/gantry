package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"testing"
)

func TestSigningNeedsTheKey(t *testing.T) {
	t.Setenv("GANTRY_SIGNING_KEY", "")
	if err := run([]string{"engine", "main.go", "1.0.0", "linux_amd64"}); err == nil {
		t.Fatal("signed with no key")
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	t.Setenv("GANTRY_SIGNING_KEY", hex.EncodeToString(priv))
	if err := run([]string{"engine", "main.go", "1.0.0", "linux_amd64"}); err != nil {
		t.Fatal(err)
	}
}
