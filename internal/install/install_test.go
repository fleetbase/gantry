package install

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/sys"
)

type fakeRunner struct {
	calls []string
	stdin []string
	fail  func(string) error
}

func (f *fakeRunner) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	s := c.String()
	f.calls = append(f.calls, s)
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		f.stdin = append(f.stdin, string(b))
	}
	if f.fail != nil {
		if err := f.fail(s); err != nil {
			return sys.Result{Code: 1}, err
		}
	}
	if strings.Contains(s, " ps ") {
		return sys.Result{Stdout: `{"Service":"database","State":"running","Health":"healthy"}
{"Service":"cache","State":"running","Health":"healthy"}
{"Service":"application","State":"running","Health":"healthy"}`}, nil
	}
	return sys.Result{Stdout: "ok"}, nil
}

func (f *fakeRunner) count(sub string) int {
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func setup(t *testing.T, r *fakeRunner) (*Installer, *[]events.Event) {
	t.Helper()
	c := config.Defaults("fleet.example.com")
	c.Domain.TLS = "internal"
	var seen []events.Event
	s := events.New("", events.Func(func(e events.Event) { seen = append(seen, e) }))
	in := New(Options{
		Home: t.TempDir(), Config: c, Version: "v0.7.76",
		StackFS: fstest.MapFS{"compose.yml": {Data: []byte("services: {}\n")}},
	}, r, s)
	in.Verify = func(context.Context, config.Config, string) error { return nil }
	in.Stack.ReadyEvery = time.Millisecond
	return in, &seen
}

func TestFreshInstallRunsEveryStepInOrderAndOpens(t *testing.T) {
	r := &fakeRunner{}
	in, seen := setup(t, r)
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	var started []string
	for _, e := range *seen {
		if e.Kind == events.StepStart {
			started = append(started, e.Step)
		}
	}
	if strings.Join(started, ",") != strings.Join(Steps, ",") {
		t.Fatalf("steps: %v", started)
	}
	if in.Stack.InMaintenance() {
		t.Fatal("site left closed")
	}
	if in.Stack.CurrentVersion() != "v0.7.76" {
		t.Fatal(in.Stack.CurrentVersion())
	}
	if r.count("./deploy.sh") != 1 || r.count("build console") != 1 {
		t.Fatal(r.calls)
	}
	if last := (*seen)[len(*seen)-1]; last.Kind != events.RunDone {
		t.Fatalf("%+v", last)
	}
	// No first account in the settings: the sign-up page is where it gets made.
	if in.SetupLink() != "https://fleet.example.com/onboard" || r.count("fleetbase:create-admin") != 0 {
		t.Fatal(in.SetupLink(), r.calls)
	}
}

func TestFailedStepRetriesFromThatStepAndKeepsSecrets(t *testing.T) {
	broken := true
	r := &fakeRunner{fail: func(s string) error {
		if broken && strings.Contains(s, "./deploy.sh") {
			return errors.New("migration failed")
		}
		return nil
	}}
	in, seen := setup(t, r)
	err := in.Execute(context.Background())
	if failure.CodeOf(err) != failure.DeployFailed {
		t.Fatal(err)
	}
	if !in.Stack.InMaintenance() {
		t.Fatal("site must stay closed until tested")
	}
	key := func() string { g, _ := in.Stack.Generated(); return g["app_key"] }
	before := key()
	j, _ := journal.Load(in.Opts.Home)
	if j.Step(StepDatabase).Status != journal.Failed || j.Step(StepStart).Status != journal.Done {
		t.Fatalf("%+v", j.Step(StepDatabase))
	}
	pulls := r.count(" pull ")

	broken = false
	*seen = nil
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.count(" pull ") != pulls {
		t.Fatal("finished steps ran again")
	}
	if key() != before {
		t.Fatal("app key changed on retry")
	}
	skipped := 0
	for _, e := range *seen {
		if e.Kind == events.StepSkip {
			skipped++
		}
	}
	if skipped != 4 {
		t.Fatalf("skipped %d", skipped)
	}
}

func TestFailedTestLeavesTheSiteClosed(t *testing.T) {
	in, _ := setup(t, &fakeRunner{})
	in.Verify = func(context.Context, config.Config, string) error {
		_ = in.Stack.Maintenance(false)
		return failure.New(failure.VerifyFailed, "queue")
	}
	if err := in.Execute(context.Background()); failure.CodeOf(err) != failure.VerifyFailed {
		t.Fatal(err)
	}
	if !in.Stack.InMaintenance() {
		t.Fatal("an untested site was opened")
	}
}

func TestSecondInstallIsRefused(t *testing.T) {
	in, _ := setup(t, &fakeRunner{})
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := in.Execute(context.Background()); err == nil {
		t.Fatal("reinstalled over a live server")
	}
}

func TestSecretsStayOutOfEvents(t *testing.T) {
	r := &fakeRunner{}
	in, seen := setup(t, r)
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	g, _ := in.Stack.Generated()
	for _, e := range *seen {
		for _, v := range g {
			if strings.Contains(e.Message, v) {
				t.Fatalf("secret in event %+v", e)
			}
		}
	}
	cfg, _ := os.ReadFile(filepath.Join(in.Opts.Home, "config.yml"))
	for _, v := range g {
		if strings.Contains(string(cfg), v) {
			t.Fatal("secret in config.yml")
		}
	}
}

func TestAServiceThatNeverComesUpFailsWithItsName(t *testing.T) {
	r := &fakeRunner{}
	in, _ := setup(t, r)
	r.fail = func(s string) error {
		if strings.Contains(s, " ps ") {
			return errors.New("docker isn't answering")
		}
		return nil
	}
	in.Stack.ReadyTimeout = 5 * time.Millisecond
	err := in.Execute(context.Background())
	if failure.CodeOf(err) != failure.StartFailed {
		t.Fatal(err)
	}
}

// Settings from the hosted app arrive without ports. The proxy must still go on 80 and 443, or no certificate.
func TestSettingsWithoutPortsStillPublish80And443(t *testing.T) {
	r := &fakeRunner{}
	c := config.Config{Schema: 1, Domain: config.Domain{Console: "fleet.example.com", TLS: "internal"}}
	c.Database.Mode, c.Storage.Mode, c.Email.Mode, c.Maps.Mode = "bundled", "local", "none", "public"
	c.Backups = config.Defaults("fleet.example.com").Backups
	in := New(Options{
		Home: t.TempDir(), Config: c, Version: "v0.7.76",
		StackFS: fstest.MapFS{"compose.yml": {Data: []byte("services: {}\n")}},
	}, r, events.New("", events.Func(func(events.Event) {})))
	in.Verify = func(context.Context, config.Config, string) error { return nil }
	in.Stack.ReadyEvery = time.Millisecond
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(in.Stack.VersionDir("v0.7.76"), "stack.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HTTP_PORT=80\n", "HTTPS_PORT=443\n", "API_DOMAIN=api.fleet.example.com\n"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("stack.env lacks %q:\n%s", want, b)
		}
	}
}

func withAdmin(in *Installer, password string) {
	in.Opts.Config.Admin = &config.Admin{Name: "Ada Lovelace", Email: "ada@example.com", Organization: "Parcel Co"}
	in.Opts.AdminPassword = password
}

func TestFirstAccountIsCreatedWithThePasswordOnStdinThenForgotten(t *testing.T) {
	r := &fakeRunner{}
	in, _ := setup(t, r)
	withAdmin(in, "Str0ng!Pass")
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	var create string
	for _, c := range r.calls {
		if strings.Contains(c, "fleetbase:create-admin") {
			create = c
		}
		if strings.Contains(c, "Str0ng!Pass") {
			t.Fatalf("password in a command line: %s", c)
		}
	}
	for _, want := range []string{"--name=Ada Lovelace", "--email=ada@example.com", "--organization=Parcel Co", "--password-stdin"} {
		if !strings.Contains(create, want) {
			t.Fatalf("%q missing from %s", want, create)
		}
	}
	if strings.Contains(create, "--notify") {
		t.Fatal("asked for an email with email off:", create)
	}
	if len(r.stdin) != 1 || r.stdin[0] != "Str0ng!Pass\n" {
		t.Fatalf("%q", r.stdin)
	}
	if p, _ := in.Stack.Provided(); p["admin_password"] != "" {
		t.Fatal("the password was kept after the account existed")
	}
	if in.SetupLink() != "https://fleet.example.com" {
		t.Fatal(in.SetupLink())
	}
}

func TestFirstAccountWithoutAPasswordGetsALinkByEmail(t *testing.T) {
	r := &fakeRunner{}
	in, _ := setup(t, r)
	withAdmin(in, "")
	in.Opts.Config.Email = config.Email{Mode: "smtp", Host: "smtp.example.com", Port: 587, From: "fleet@example.com"}
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.count("--notify") != 1 || r.count("--password-stdin") != 0 {
		t.Fatal(r.calls)
	}
}

func TestFirstAccountNobodyCouldSignInToStopsBeforeAnythingRuns(t *testing.T) {
	for name, pw := range map[string]string{"no password and no email": "", "weak password": "password"} {
		r := &fakeRunner{}
		in, _ := setup(t, r)
		withAdmin(in, pw)
		err := in.Execute(context.Background())
		var fe *failure.Error
		if !errors.As(err, &fe) || fe.Code != failure.AdminCreate {
			t.Fatalf("%s: %v", name, err)
		}
		if r.count("docker") != 0 {
			t.Fatalf("%s: ran %v", name, r.calls)
		}
	}
}

func TestAnOlderFleetbaseSaysWhichVersionCanCreateTheAccount(t *testing.T) {
	r := &fakeRunner{fail: func(c string) error {
		if strings.Contains(c, "fleetbase:create-admin") {
			return errors.New(`Command "fleetbase:create-admin" is not defined.`)
		}
		return nil
	}}
	in, _ := setup(t, r)
	withAdmin(in, "Str0ng!Pass")
	err := in.Execute(context.Background())
	var fe *failure.Error
	if !errors.As(err, &fe) || fe.Code != failure.AdminCreate || !strings.Contains(fe.Fix, "v0.9.6") {
		t.Fatalf("%+v", err)
	}
}

func TestFirstAccountGetsTheFreeHostedRoutingKey(t *testing.T) {
	r := &fakeRunner{}
	in, _ := setup(t, r)
	withAdmin(in, "Str0ng!Pass")
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	var register string
	for _, c := range r.calls {
		if strings.Contains(c, "routing:register") {
			register = c
		}
	}
	for _, want := range []string{"--email=ada@example.com", "--domain=https://fleet.example.com"} {
		if !strings.Contains(register, want) {
			t.Fatalf("%q missing from %q", want, register)
		}
	}
}

func TestHostedRoutingThatCantRegisterDoesntFailTheInstall(t *testing.T) {
	r := &fakeRunner{fail: func(c string) error {
		if strings.Contains(c, "routing:register") {
			return errors.New("exit status 1")
		}
		return nil
	}}
	in, _ := setup(t, r)
	withAdmin(in, "Str0ng!Pass")
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal("a failed routing registration failed the install:", err)
	}
}

func TestOwnRoutingServersSkipHostedRouting(t *testing.T) {
	r := &fakeRunner{}
	in, _ := setup(t, r)
	withAdmin(in, "Str0ng!Pass")
	in.Opts.Config.Maps = config.Maps{Mode: "google", Service: "own", Valhalla: "https://valhalla.internal", Vroom: "https://vroom.internal"}
	if err := in.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.count("routing:register") != 0 {
		t.Fatal("registered for hosted routing with own servers")
	}
}
