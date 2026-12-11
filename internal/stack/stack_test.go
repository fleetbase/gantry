package stack

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/sys"
)

func TestGeneratedSecretsSurviveARender(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	c := config.Defaults("fleet.example.com")
	if err := s.RenderConfig(c); err != nil {
		t.Fatal(err)
	}
	a, err := s.Generated()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RenderConfig(c); err != nil {
		t.Fatal(err)
	}
	b, _ := s.Generated()
	if a["app_key"] == "" || a["app_key"] != b["app_key"] || a["database_password"] != b["database_password"] {
		t.Fatal("generated secrets changed on re-render")
	}
}

func TestSecretFilesArePrivate(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	if err := s.RenderConfig(config.Defaults("fleet.example.com")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"generated.env", "app.env", "database.env", "socket.env"} {
		st, err := os.Stat(filepath.Join(s.Home, "secrets", f))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("%s is %o", f, st.Mode().Perm())
		}
	}
	st, _ := os.Stat(filepath.Join(s.Home, "secrets"))
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("secrets/ is %o", st.Mode().Perm())
	}
}

func TestEnvRoundTripsAwkwardValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.env")
	in := Secrets{"A": `pa$$w'or"d#\1`, "B": "plain", "C": ""}
	if err := WriteEnv(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := ReadEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range in {
		if out[k] != v {
			t.Fatalf("%s = %q, want %q", k, out[k], v)
		}
	}
	if err := WriteEnv(path, Secrets{"A": "line\nbreak"}); err == nil {
		t.Fatal("a line break could add another variable")
	}
	if err := WriteEnv(path, Secrets{"A": `end\`}); err == nil {
		t.Fatal("a trailing backslash would end the value in the wrong place")
	}
}

func TestExternalPasswordIsEscapedInTheDatabaseURL(t *testing.T) {
	c := config.Defaults("fleet.example.com")
	c.Database = config.Database{Mode: "external", Host: "db.example.com", Port: 3306, Name: "fb", User: "u"}
	got := DatabaseURL(c, Secrets{}, Secrets{"database_password": "a/b@c:d"})
	if !strings.Contains(got, "a%2Fb%40c%3Ad@db.example.com:3306/fb") {
		t.Fatal(got)
	}
}

func TestConfigRendersTelemetryOffByDefault(t *testing.T) {
	env := appEnv(config.Defaults("fleet.example.com"), Secrets{}, Secrets{"admin_password": "Str0ng!Pass"})
	if env["TELEMETRY_DISABLED"] != "true" {
		t.Fatal(env["TELEMETRY_DISABLED"])
	}
	// The first account's password goes to one command on stdin, never into the app's environment.
	for k, v := range env {
		if strings.HasPrefix(k, "ONBOARD_") || v == "Str0ng!Pass" {
			t.Fatalf("%s=%s", k, v)
		}
	}
}

func TestStackEnvHoldsNoSecrets(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	c := config.Defaults("fleet.example.com")
	if err := s.RenderConfig(c); err != nil {
		t.Fatal(err)
	}
	if err := s.RenderVersion(c, "v1.0.0", Images{API: "a@sha256:1"}); err != nil {
		t.Fatal(err)
	}
	g, _ := s.Generated()
	b, _ := os.ReadFile(filepath.Join(s.VersionDir("v1.0.0"), "stack.env"))
	for _, v := range g {
		if strings.Contains(string(b), v) {
			t.Fatal("stack.env holds a secret")
		}
	}
	if !strings.Contains(string(b), "FLEETBASE_API_IMAGE=a@sha256:1") {
		t.Fatal(string(b))
	}
}

// A settings change re-renders stack.env from the images already pinned there.
func TestVersionImagesReadsBackWhatWasRendered(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	c := config.Defaults("fleet.example.com")
	want := Images{API: "a@sha256:1", Console: "c@sha256:2", ConsoleBuilder: "b@sha256:3", Socket: "s@sha256:4"}
	if err := s.RenderVersion(c, "v1.0.0", want); err != nil {
		t.Fatal(err)
	}
	got, err := s.VersionImages("v1.0.0")
	if err != nil || got != want {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestSealRoundTrip(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	pub, err := s.SealPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	blob, err := Seal(pub, Secrets{"database_password": "hunter2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Unseal(blob); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Provided()
	if p["database_password"] != "hunter2" {
		t.Fatal(p)
	}
}

func TestUnsealRefusesUnknownNamesAndOtherKeys(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	pub, _ := s.SealPublicKey()
	blob, _ := Seal(pub, Secrets{"APP_KEY": "x"})
	if err := s.Unseal(blob); err == nil {
		t.Fatal("a blob set an arbitrary name")
	}
	other := &Stack{Home: t.TempDir()}
	otherPub, _ := other.SealPublicKey()
	blob, _ = Seal(otherPub, Secrets{"database_password": "x"})
	if err := s.Unseal(blob); err == nil {
		t.Fatal("opened a blob sealed to another server")
	}
}

func TestMaintenanceFlag(t *testing.T) {
	s := &Stack{Home: t.TempDir()}
	if err := s.Maintenance(true); err != nil {
		t.Fatal(err)
	}
	if !s.InMaintenance() {
		t.Fatal("flag not set")
	}
	if err := s.Maintenance(false); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintenance(false); err != nil {
		t.Fatal("clearing twice must be safe:", err)
	}
	if s.InMaintenance() {
		t.Fatal("flag still set")
	}
}

// slowStack reads unhealthy a few times on the way to healthy, which compose up --wait wouldn't wait for.
type slowStack struct{ polls int }

func (r *slowStack) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	if !strings.Contains(c.String(), " ps ") {
		return sys.Result{}, nil
	}
	r.polls++
	if r.polls < 3 {
		return sys.Result{Stdout: `{"Service":"application","State":"running","Health":"unhealthy"}`}, nil
	}
	return sys.Result{Stdout: `{"Service":"application","State":"running","Health":"healthy"}`}, nil
}

func TestUpWaitsThroughASlowStart(t *testing.T) {
	r := &slowStack{}
	s := &Stack{Home: t.TempDir(), Run: r, ReadyEvery: time.Millisecond, ReadyTimeout: time.Minute}
	if err := s.Up(context.Background(), "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if r.polls != 3 {
		t.Fatal(r.polls)
	}
}

func TestUpNamesWhatItGaveUpOn(t *testing.T) {
	r := &slowStack{polls: -1000}
	s := &Stack{Home: t.TempDir(), Run: r, ReadyEvery: time.Millisecond, ReadyTimeout: 5 * time.Millisecond}
	err := s.Up(context.Background(), "v1.0.0")
	if err == nil || !strings.Contains(err.Error(), "application (unhealthy)") {
		t.Fatal(err)
	}
}

func TestNotReady(t *testing.T) {
	ps := `{"Service":"queue","State":"exited","Health":""}
{"Service":"console","State":"running","Health":""}
{"Service":"cache","State":"running","Health":"starting"}
`
	if got := strings.Join(NotReady(ps, nil), ","); got != "cache (starting),queue (exited)" {
		t.Fatal(got)
	}
	if got := NotReady(ps, []string{"console"}); got != nil {
		t.Fatal(got)
	}
	if got := NotReady("", nil); got == nil {
		t.Fatal("no containers can't be ready")
	}
}
