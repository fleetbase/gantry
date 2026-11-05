package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"testing"
)

func TestSigningNeedsTheKey(t *testing.T) {
	t.Setenv("GANTRY_SIGNING_KEY", "")
	if err := run([]string{"go.mod"}); err == nil {
		t.Fatal("signed with no key")
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	t.Setenv("GANTRY_SIGNING_KEY", hex.EncodeToString(priv))
	if err := run([]string{"main.go"}); err != nil {
		t.Fatal(err)
	}
}
