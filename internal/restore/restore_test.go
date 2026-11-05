package restore

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
)

type fake struct{}

func (fake) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	if strings.Contains(c.String(), " ps ") {
		return sys.Result{Stdout: `{"Service":"application","State":"running","Health":"healthy"}`}, nil
	}
	if c.Args[len(c.Args)-1] == "SHOW DATABASES" {
		return sys.Result{Stdout: "fleetbase\n"}, nil
	}
	if c.Stdin != nil {
		buf := make([]byte, 4096)
		for {
			if _, err := c.Stdin.Read(buf); err != nil {
				break
			}
		}
	}
	return sys.Result{}, nil
}

func setup(t *testing.T) (*Restorer, backup.Meta) {
	t.Helper()
	s := &stack.Stack{Home: t.TempDir(), Run: fake{}}
	s.EnsureLayout()
	c := config.Defaults("fleet.example.com")
	config.Save(s.Home, c)
	s.InstallFiles("v1.0.0", fstest.MapFS{"compose.yml": {Data: []byte("x")}})
	s.RenderVersion(c, "v1.0.0", stack.Images{})
	s.SetCurrent("v1.0.0")
	ev := events.New("")
	b := &backup.Manager{Stack: s, Config: c, Events: ev}
	meta, err := b.Run(context.Background(), "v1.0.0", "manual")
	if err != nil {
		t.Fatal(err)
	}
	r := New(s, c, ev, b)
	r.Closed = func(context.Context, string) error { return nil }
	return r, meta
}

func TestRestoreReopensOnlyAfterTests(t *testing.T) {
	r, meta := setup(t)
	r.Closed = func(context.Context, string) error {
		if !r.Stack.InMaintenance() {
			t.Error("tested with the site open")
		}
		return nil
	}
	// A second backup can't have the same one-second ID as the safety backup.
	if err := r.Run(context.Background(), meta.ID); err != nil {
		t.Fatal(err)
	}
	if r.Stack.InMaintenance() {
		t.Fatal("left closed")
	}
}

func TestFailedRestoreKeepsTheSiteClosed(t *testing.T) {
	r, meta := setup(t)
	r.Closed = func(context.Context, string) error { return failure.New(failure.VerifyFailed, "no") }
	if err := r.Run(context.Background(), meta.ID); err == nil {
		t.Fatal("expected failure")
	}
	if !r.Stack.InMaintenance() {
		t.Fatal("part-restored data was opened")
	}
	j, _ := journal.Load(r.Stack.Home)
	if j.Status != journal.Attention {
		t.Fatal(j.Status)
	}
}

func TestBackupFromAnotherVersionIsRefused(t *testing.T) {
	r, meta := setup(t)
	r.Stack.InstallFiles("v2.0.0", fstest.MapFS{"compose.yml": {Data: []byte("x")}})
	r.Stack.SetCurrent("v2.0.0")
	if err := r.Run(context.Background(), meta.ID); failure.CodeOf(err) != failure.RestoreFailed {
		t.Fatal(err)
	}
}

func TestAFailedRestoreCanBeRunAgain(t *testing.T) {
	r, meta := setup(t)
	r.Closed = func(context.Context, string) error { return failure.New(failure.VerifyFailed, "no") }
	if err := r.Run(context.Background(), meta.ID); err == nil {
		t.Fatal("expected failure")
	}
	r.Closed = func(context.Context, string) error { return nil }
	if err := r.Run(context.Background(), meta.ID); err != nil {
		t.Fatal(err)
	}
	if r.Stack.InMaintenance() {
		t.Fatal("left closed")
	}
}
