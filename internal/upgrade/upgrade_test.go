package upgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/health"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/manifest"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
)

// world fakes a server: the database's contents, what's running, and where to inject a failure.
type world struct {
	t         *testing.T
	calls     []string
	db        string // what's in the database
	failOn    func(cmd string) error
	migration string
}

func (w *world) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	s := c.String()
	w.calls = append(w.calls, s)
	if w.failOn != nil {
		if err := w.failOn(s); err != nil {
			return sys.Result{Code: 1}, err
		}
	}
	last := c.Args[len(c.Args)-1]
	switch {
	case strings.Contains(s, " ps "):
		return sys.Result{Stdout: `{"Service":"application","State":"running","Health":"healthy"}`}, nil
	case last == "SHOW DATABASES":
		return sys.Result{Stdout: "fleetbase\n"}, nil
	case strings.Contains(s, "mysqldump"):
		_, err := c.Stdout.Write([]byte(w.db))
		return sys.Result{}, err
	case c.Stdin != nil:
		b := new(strings.Builder)
		buf := make([]byte, 4096)
		for {
			n, err := c.Stdin.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		w.db = b.String()
	case strings.Contains(s, "./deploy.sh"):
		w.db += "+migrated"
		if w.migration == "half" {
			return sys.Result{Code: 1}, errors.New("migration failed halfway")
		}
	}
	return sys.Result{}, nil
}

func setup(t *testing.T, w *world) *Upgrader {
	t.Helper()
	w.t = t
	home := t.TempDir()
	s := &stack.Stack{Home: home, Run: w}
	if err := s.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	c := config.Defaults("fleet.example.com")
	if err := config.Save(home, c); err != nil {
		t.Fatal(err)
	}
	if err := s.InstallFiles("v1.0.0", fstest.MapFS{"compose.yml": {Data: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RenderVersion(c, "v1.0.0", stack.Images{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCurrent("v1.0.0"); err != nil {
		t.Fatal(err)
	}
	ev := events.New("")
	b := &backup.Manager{Stack: s, Config: c, Events: ev}
	u := New(s, c, ev, b, &manifest.Fetcher{}, "dev")
	u.Health = func(context.Context) health.Report {
		return health.Report{Services: []health.Service{{Name: "application", State: "running", Health: "healthy"}}}
	}
	u.Closed = func(context.Context, string) error { return nil }
	u.Public = func(context.Context, string) error { return nil }
	u.Free = func(string) (uint64, error) { return 100 << 30, nil }
	u.HealthWait, u.HealthEvery = 0, time.Millisecond
	return u
}

func dev() Source {
	return Source{DevVersion: "v1.1.0", DevFS: fstest.MapFS{"compose.yml": {Data: []byte("y")}}}
}

func status(t *testing.T, u *Upgrader) *journal.Journal {
	t.Helper()
	j, err := journal.Load(u.Stack.Home)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestHappyPath(t *testing.T) {
	w := &world{db: "data"}
	u := setup(t, w)
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
	j := status(t, u)
	if j.Status != journal.Done {
		t.Fatal(j.Status)
	}
	if u.Stack.CurrentVersion() != "v1.1.0" || u.Stack.InMaintenance() {
		t.Fatal(u.Stack.CurrentVersion(), u.Stack.InMaintenance())
	}
	all, _ := u.Backups.List(context.Background())
	if len(all) != 1 || all[0].Reason != "pre-upgrade" {
		t.Fatalf("%+v", all)
	}
	// The console is built on the server, after pulling the rest and before anything stops.
	pulled, built := -1, -1
	for i, c := range w.calls {
		if strings.Contains(c, "pull --quiet --ignore-buildable") {
			pulled = i
		}
		if strings.Contains(c, "build console") {
			built = i
		}
	}
	if pulled < 0 || built < pulled {
		t.Fatalf("pull at %d, console build at %d: %v", pulled, built, w.calls)
	}
}

// Failure injection, as Phase 3 lists it.

func TestFullDiskStopsBeforeAnythingChanges(t *testing.T) {
	w := &world{db: "data"}
	u := setup(t, w)
	u.Free = func(string) (uint64, error) { return 1 << 30, nil }
	err := u.Start(context.Background(), dev(), nil)
	if failure.CodeOf(err) != failure.NotEnoughDisk {
		t.Fatal(err)
	}
	if j := status(t, u); j.Status != journal.Failed {
		t.Fatal(j.Status)
	}
	if u.Stack.CurrentVersion() != "v1.0.0" || u.Stack.InMaintenance() {
		t.Fatal("something changed")
	}
}

func TestUnhealthyInstallIsNotUpgraded(t *testing.T) {
	u := setup(t, &world{db: "data"})
	u.Health = func(context.Context) health.Report {
		return health.Report{Services: []health.Service{{Name: "queue", State: "exited"}}}
	}
	if err := u.Start(context.Background(), dev(), nil); failure.CodeOf(err) != failure.UnhealthyBefore {
		t.Fatal(err)
	}
	if u.Stack.InMaintenance() {
		t.Fatal("site closed for nothing")
	}
}

func TestFailingMigrationRestoresTheDatabase(t *testing.T) {
	w := &world{db: "original", migration: "half"}
	u := setup(t, w)
	err := u.Start(context.Background(), dev(), nil)
	if failure.CodeOf(err) != failure.DeployFailed {
		t.Fatal(err)
	}
	j := status(t, u)
	if j.Status != RolledBack {
		t.Fatal(j.Status)
	}
	if w.db != "original" {
		t.Fatalf("database is %q", w.db)
	}
	if u.Stack.CurrentVersion() != "v1.0.0" || u.Stack.InMaintenance() {
		t.Fatal(u.Stack.CurrentVersion(), u.Stack.InMaintenance())
	}
}

func TestFailingVerifyRollsBack(t *testing.T) {
	w := &world{db: "original"}
	u := setup(t, w)
	u.Closed = func(_ context.Context, v string) error {
		if v == "v1.1.0" {
			return failure.New(failure.VerifyFailed, "queue dead")
		}
		return nil
	}
	if err := u.Start(context.Background(), dev(), nil); failure.CodeOf(err) != failure.VerifyFailed {
		t.Fatal(err)
	}
	if j := status(t, u); j.Status != RolledBack {
		t.Fatal(j.Status)
	}
	if w.db != "original" || u.Stack.CurrentVersion() != "v1.0.0" {
		t.Fatal(w.db, u.Stack.CurrentVersion())
	}
}

func TestSiteStaysClosedUntilVerifyPasses(t *testing.T) {
	w := &world{db: "data"}
	u := setup(t, w)
	u.Closed = func(context.Context, string) error {
		if !u.Stack.InMaintenance() {
			t.Error("verify ran with the site open")
		}
		return nil
	}
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestPublicFailureAfterReopeningRollsBack(t *testing.T) {
	w := &world{db: "original"}
	u := setup(t, w)
	u.Public = func(_ context.Context, v string) error {
		if v == "v1.1.0" {
			return failure.New(failure.VerifyFailed, "proxy")
		}
		return nil
	}
	if err := u.Start(context.Background(), dev(), nil); err == nil {
		t.Fatal("expected failure")
	}
	if j := status(t, u); j.Status != RolledBack || u.Stack.CurrentVersion() != "v1.0.0" {
		t.Fatal(j.Status, u.Stack.CurrentVersion())
	}
}

func TestFailureDuringRollbackNeedsAttentionAndKeepsTheSiteClosed(t *testing.T) {
	w := &world{db: "original", migration: "half"}
	u := setup(t, w)
	u.Closed = func(context.Context, string) error { return failure.New(failure.VerifyFailed, "still broken") }
	if err := u.Start(context.Background(), dev(), nil); err == nil {
		t.Fatal("expected failure")
	}
	j := status(t, u)
	if j.Status != journal.Attention {
		t.Fatal(j.Status)
	}
	if !u.Stack.InMaintenance() {
		t.Fatal("a broken site was opened")
	}
	// The dump is still there, so nothing is lost, and the retry can finish the job.
	if w.db != "original" {
		t.Fatalf("db %q", w.db)
	}
	u.Closed = func(context.Context, string) error { return nil }
	if err := u.RetryAttention(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j := status(t, u); j.Status != RolledBack || u.Stack.InMaintenance() {
		t.Fatal(j.Status)
	}
}

func TestANewRunCantStartOverOneNeedingAttention(t *testing.T) {
	w := &world{db: "x", migration: "half"}
	u := setup(t, w)
	u.Closed = func(context.Context, string) error { return failure.New(failure.VerifyFailed, "no") }
	_ = u.Start(context.Background(), dev(), nil)
	if err := u.Start(context.Background(), dev(), nil); err == nil {
		t.Fatal("started on top of a broken run")
	}
}

// A restart at each state: stop the run right after a state, as a power cut would, then resume.
func TestRestartAtEveryStateFinishesWithNoDataLost(t *testing.T) {
	for _, state := range Forward {
		t.Run(state, func(t *testing.T) {
			w := &world{db: "original"}
			u := setup(t, w)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			u.Events.Add(events.Func(func(e events.Event) {
				if e.Kind == events.StepStart && e.Step == state {
					cancel()
				}
			}))
			// Steps here don't watch ctx in the fake, so make the state's own command observe it.
			w.failOn = func(string) error {
				if ctx.Err() != nil {
					return context.Canceled
				}
				return nil
			}
			u.Closed = func(ctx context.Context, _ string) error { return ctx.Err() }
			u.Public = func(ctx context.Context, _ string) error { return ctx.Err() }
			_ = u.Start(ctx, dev(), nil)

			// The machine comes back.
			w.failOn = nil
			u.Closed = func(context.Context, string) error { return nil }
			u.Public = func(context.Context, string) error { return nil }
			j, err := journal.Load(u.Stack.Home)
			if err != nil {
				t.Fatal(err)
			}
			if j.Status == journal.Running {
				if err := u.Resume(context.Background(), j); err != nil {
					// The journal says what happened; a failed run with nothing changed is fine.
					t.Logf("resume: %v", err)
				}
			}
			j = status(t, u)
			switch j.Status {
			case journal.Done:
				if !strings.HasPrefix(w.db, "original") {
					t.Fatalf("db %q", w.db)
				}
				if u.Stack.InMaintenance() {
					t.Fatal("left closed")
				}
			case RolledBack, journal.Failed:
				if w.db != "original" {
					t.Fatalf("db %q", w.db)
				}
				if u.Stack.CurrentVersion() != "v1.0.0" || u.Stack.InMaintenance() {
					t.Fatal(u.Stack.CurrentVersion(), u.Stack.InMaintenance())
				}
			default:
				t.Fatalf("ended as %s", j.Status)
			}
		})
	}
}

func TestManualRollbackAfterAFinishedUpgrade(t *testing.T) {
	w := &world{db: "original"}
	u := setup(t, w)
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.db, "migrated") {
		t.Fatal(w.db)
	}
	if err := u.RollbackDone(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.db != "original" || u.Stack.CurrentVersion() != "v1.0.0" {
		t.Fatal(w.db, u.Stack.CurrentVersion())
	}
}

func TestRequiredStepsMustBeAcknowledged(t *testing.T) {
	u := setup(t, &world{db: "x"})
	m := &manifest.Manifest{Version: "v1.1.0", MinFrom: "v1.0.0", EngineMin: "1.0.0", Risk: "action",
		Steps: []manifest.Step{{ID: "retention", Kind: "before-upgrade", Ack: "read", Text: "t"}, {ID: "later", Kind: "after-upgrade", Ack: "read", Text: "t"}}}
	res, err := u.Check(context.Background(), Source{Manifest: m}, nil)
	if failure.CodeOf(err) != failure.ActionNotAcked || len(res.MissingAcks) != 1 || res.MissingAcks[0] != "retention" {
		t.Fatal(err, res)
	}
	if _, err := u.Check(context.Background(), Source{Manifest: m}, []string{"retention"}); err != nil {
		t.Fatal(err)
	}
}

func TestDowntimeEstimateUsesThisInstallsBackupTime(t *testing.T) {
	u := setup(t, &world{db: "x"})
	u.Health = func(context.Context) health.Report {
		return health.Report{LastBackupSecs: 1500, Services: []health.Service{{Name: "a", State: "running"}}}
	}
	m := &manifest.Manifest{Version: "v1.1.0", MinFrom: "v1.0.0", EngineMin: "1.0.0", Risk: "safe", DowntimeMinutes: 2}
	res, err := u.Check(context.Background(), Source{Manifest: m}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.DowntimeMinutes != 27 {
		t.Fatal(res.DowntimeMinutes)
	}
}

func TestEngineTooOld(t *testing.T) {
	u := setup(t, &world{db: "x"})
	u.EngineVersion = "1.0.0"
	m := &manifest.Manifest{Version: "v1.1.0", MinFrom: "v1.0.0", EngineMin: "1.2.0", Risk: "safe"}
	if _, err := u.Check(context.Background(), Source{Manifest: m}, nil); failure.CodeOf(err) != failure.EngineTooOld {
		t.Fatal(err)
	}
}

func TestTamperedManifestOnDiskIsNotResumed(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "manifest.yml"), []byte("schema: 1"), 0o644)
	os.WriteFile(filepath.Join(dir, "manifest.yml.sig"), []byte("AAAA"), 0o644)
	if _, err := loadVerified(dir, nil); failure.CodeOf(err) != failure.SignatureInvalid {
		t.Fatal(err)
	}
}

func TestASlowHealthCheckDoesntStopAnUpgrade(t *testing.T) {
	u := setup(t, &world{db: "data"})
	calls := 0
	u.Health = func(context.Context) health.Report {
		calls++
		state := "unhealthy"
		if calls > 2 {
			state = "healthy"
		}
		return health.Report{Services: []health.Service{{Name: "scheduler", State: "running", Health: state}}}
	}
	u.HealthWait = time.Minute
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
}

// withExtensions gives the install an installed extension, and makes the API's extensions:sync rewrite
// its manifest the way a re-resolve against the new core would.
func withExtensions(t *testing.T, u *Upgrader) string {
	t.Helper()
	manifest := filepath.Join(u.Stack.ExtensionsDir(), "composer.json")
	if err := os.WriteFile(manifest, []byte(`{"require":{"fleetbase/core-platform":"*","acme/widgets-api":"1.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func indexOf(calls []string, part string) int {
	for i, c := range calls {
		if strings.Contains(c, part) {
			return i
		}
	}
	return -1
}

func TestInstalledExtensionsAreSyncedBeforeTheMigrations(t *testing.T) {
	w := &world{db: "data"}
	u := setup(t, w)
	withExtensions(t, u)
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
	sync, fetch, deploy := indexOf(w.calls, "extensions:sync --no-interaction"), indexOf(w.calls, "registry:fetch-engines"), indexOf(w.calls, "./deploy.sh")
	if sync < 0 || fetch < sync || deploy < fetch {
		t.Fatalf("sync at %d, fetch at %d, migrations at %d: %v", sync, fetch, deploy, w.calls)
	}
	if strings.Contains(w.calls[sync], "--force") {
		t.Fatal("an upgrade only re-resolves when core changed", w.calls[sync])
	}
	if status(t, u).Values[valExtensions] != yes {
		t.Fatal("the extensions are copied aside with the backup")
	}
}

func TestAnExtensionThatRefusesTheNewVersionRollsBackWithItsExtensions(t *testing.T) {
	w := &world{db: "original"}
	u := setup(t, w)
	manifest := withExtensions(t, u)
	w.failOn = func(cmd string) error {
		if strings.Contains(cmd, "extensions:sync") {
			// Composer had already rewritten the manifest when it hit the conflict.
			_ = os.WriteFile(manifest, []byte(`{"broken":true}`), 0o644)
			return errors.New("acme/widgets-api 1.0.0 requires fleetbase/core-api ^1.0")
		}
		return nil
	}
	err := u.Start(context.Background(), dev(), nil)
	if failure.CodeOf(err) != failure.ExtensionsFailed {
		t.Fatal(err)
	}
	if status(t, u).Status != RolledBack || u.Stack.CurrentVersion() != "v1.0.0" || u.Stack.InMaintenance() {
		t.Fatal(status(t, u).Status, u.Stack.CurrentVersion(), u.Stack.InMaintenance())
	}
	if b, _ := os.ReadFile(manifest); !strings.Contains(string(b), "acme/widgets-api") {
		t.Fatalf("the previous version's extensions are put back: %s", b)
	}
	if w.db != "original" || indexOf(w.calls, "./deploy.sh") >= 0 {
		t.Fatal("nothing reached the database, so it isn't restored", w.db)
	}
}

func TestManualRollbackPutsBackThePreviousExtensions(t *testing.T) {
	w := &world{db: "original"}
	u := setup(t, w)
	manifest := withExtensions(t, u)
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
	// Re-resolved by the new version, then updated by hand afterwards.
	_ = os.WriteFile(manifest, []byte(`{"require":{"acme/widgets-api":"2.0.0"}}`), 0o644)
	if err := u.RollbackDone(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(manifest); !strings.Contains(string(b), `"acme/widgets-api":"1.0.0"`) {
		t.Fatalf("%s", b)
	}
}

func TestAnInstallWithoutTheExtensionsFolderUpgradesAsBefore(t *testing.T) {
	w := &world{db: "data"}
	u := setup(t, w)
	os.RemoveAll(u.Stack.ExtensionsDir())
	if err := u.Start(context.Background(), dev(), nil); err != nil {
		t.Fatal(err)
	}
	if indexOf(w.calls, "extensions:sync") >= 0 || status(t, u).Values[valExtensions] == yes {
		t.Fatal(w.calls)
	}
}
