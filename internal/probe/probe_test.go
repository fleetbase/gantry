package probe

import (
	"context"
	"testing"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/failure"
)

func TestDatabaseUnreachableIsTheCustomersToFixAndHidesThePassword(t *testing.T) {
	_, err := Database(context.Background(), config.Database{Host: "127.0.0.1", Port: 1, Name: "x", User: "u"}, "s3cret-value")
	if failure.CodeOf(err) != failure.DatabaseUnreached || failure.OwnerOf(failure.CodeOf(err)) != failure.Yours {
		t.Fatalf("%v", err)
	}
	if contains(err.Error(), "s3cret-value") {
		t.Fatal("password in the error")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestRestrictsForeignKeys(t *testing.T) {
	for v, want := range map[string]bool{"1": true, "ON": true, "on": true, "0": false, "OFF": false, "": false} {
		if RestrictsForeignKeys(v) != want {
			t.Fatalf("%q", v)
		}
	}
}

func TestDNS(t *testing.T) {
	if err := DNS(context.Background(), "localhost", []string{"127.0.0.1", "::1"}); err != nil {
		t.Fatal(err)
	}
	if err := DNS(context.Background(), "localhost", []string{"203.0.113.24"}); failure.CodeOf(err) != failure.DNSNotPointing {
		t.Fatal(err)
	}
}

func TestSMTPRefusesHeaderInjection(t *testing.T) {
	err := SMTP(context.Background(), config.Email{Host: "127.0.0.1", Port: 1, From: "a@b.c"}, "", "x@y.z\r\nBcc: evil@example.com")
	if failure.CodeOf(err) != failure.SMTPFailed {
		t.Fatal(err)
	}
}
