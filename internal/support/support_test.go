package support

import (
	"context"
	"strings"
	"testing"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/health"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
)

// logsWithSecrets is a stack whose logs leak every kind of value a real one might.
type logsWithSecrets struct{ s *stack.Stack }

func (l logsWithSecrets) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	g, _ := l.s.Generated()
	p, _ := l.s.Provided()
	return sys.Result{Stdout: strings.Join([]string{
		"connecting with app key " + g["app_key"],
		"db pw " + g["database_password"] + " root " + g["database_root_password"],
		"socket " + g["socket_key"],
		"customer " + p["storage_secret_key"] + " mail " + p["email_password"] + " " + p["admin_password"],
		"mysql://user:another-secret@db.example.com/fleetbase",
		"MAIL_PASSWORD=unlisted-pass",
		`{"api_key":"unlisted-key"}`,
		"Authorization: Bearer unlisted-bearer",
		"AKIAABCDEFGHIJKLMNOP",
		"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----",
		"an ordinary line that should survive",
	}, "\n")}, nil
}

func TestBundleHoldsNoSecret(t *testing.T) {
	s := &stack.Stack{Home: t.TempDir()}
	s.Run = logsWithSecrets{s}
	c := config.Defaults("fleet.example.com")
	if err := config.Save(s.Home, c); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProvided(stack.Secrets{"storage_secret_key": "known-storage-secret", "email_password": "known-mail-pass", "admin_password": "known-admin-password"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RenderConfig(c); err != nil {
		t.Fatal(err)
	}
	if err := s.InstallFiles("v1.0.0", emptyFS()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCurrent("v1.0.0"); err != nil {
		t.Fatal(err)
	}
	items, err := Collect(context.Background(), s, c, health.Report{Version: "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := s.Generated()
	secrets := []string{"known-storage-secret", "known-mail-pass", "known-admin-password", "another-secret", "unlisted-pass", "unlisted-key", "unlisted-bearer", "AKIAABCDEFGHIJKLMNOP", "BEGIN PRIVATE KEY"}
	for _, v := range g {
		secrets = append(secrets, v)
	}
	sawLogs := false
	for _, it := range items {
		for _, secret := range secrets {
			if strings.Contains(it.Body, secret) {
				t.Errorf("%s holds %q", it.Name, secret)
			}
		}
		if strings.HasPrefix(it.Name, "logs/") {
			sawLogs = true
			if !strings.Contains(it.Body, "an ordinary line that should survive") {
				t.Errorf("%s lost ordinary text", it.Name)
			}
		}
	}
	if !sawLogs {
		t.Fatal("bundle has no logs, so the test proved nothing")
	}
	path, err := Write(s.Home, items)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, ".tar.gz") {
		t.Fatal(path)
	}
}
