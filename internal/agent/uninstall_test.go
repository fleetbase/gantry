package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/engine"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/sys"
	"github.com/fleetbase/gantry/internal/systemd"
)

// recorder records commands and runs none.
type recorder struct{ calls []string }

func (r *recorder) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	r.calls = append(r.calls, c.String())
	return sys.Result{}, nil
}

func (r *recorder) ran(sub string) bool {
	for _, c := range r.calls {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

// installed is a server folder with Fleetbase v1.0.0 installed, the systemd units in place and the agent enrolled.
func installed(t *testing.T) (*Handler, *recorder, string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "fleetbase")
	units := t.TempDir()
	old := systemd.UnitDir
	systemd.UnitDir = units
	t.Cleanup(func() { systemd.UnitDir = old })

	if err := config.Save(home, config.Defaults("fleet.example.com")); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"stack/v1.0.0/compose.yml":   "services: {}\n",
		"stack/v1.0.0/stack.env":     "COMPOSE_PROJECT_NAME=fleetbase\n",
		"data/mysql/ibdata1":         "rows",
		"backups/20260101-000000/db": "dump",
		"secrets/generated.env":      "app_key='x'\n",
		"secrets/agent.key":          "key",
		"state/agent.json":           `{"id":"a1","gateway":"https://gateway.example.com"}`,
	} {
		if err := sys.WriteFile(filepath.Join(home, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("stack", "v1.0.0"), filepath.Join(home, "current")); err != nil {
		t.Fatal(err)
	}
	for name, body := range systemd.Units("/usr/local/bin/gantry", home, config.Defaults("fleet.example.com")) {
		if err := os.WriteFile(filepath.Join(units, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := &recorder{}
	e := engine.New(home, events.New(""))
	e.Run = r
	return &Handler{Engine: e, Home: home}, r, units
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func uninstall(t *testing.T, h *Handler, removeData bool) (engine.UninstallResult, func()) {
	t.Helper()
	raw, _ := json.Marshal(map[string]bool{"removeData": removeData})
	result, then, err := h.Exec(context.Background(), Command{ID: "u1", Action: "fleetbase.uninstall", Params: raw})
	if err != nil {
		t.Fatal(err)
	}
	if then == nil {
		t.Fatal("no step after the result, so nothing would stop the agent")
	}
	return result.(engine.UninstallResult), then
}

func checkServicesAndIdentityGone(t *testing.T, h *Handler, r *recorder, units string) {
	t.Helper()
	if !r.ran("systemctl disable gantry-agent.service") || !r.ran("gantry-resume.service") {
		t.Fatalf("units not disabled: %v", r.calls)
	}
	if !r.ran("systemctl daemon-reload") {
		t.Fatalf("no daemon-reload: %v", r.calls)
	}
	if r.ran("stop gantry-agent.service") || r.ran("--now gantry-agent") {
		t.Fatalf("stopped the agent before its result was sent: %v", r.calls)
	}
	if left, _ := os.ReadDir(units); len(left) != 0 {
		t.Fatalf("unit files left: %v", left)
	}
	if exists(keyPath(h.Home)) || exists(identPath(h.Home)) {
		t.Fatal("the agent's identity is still there")
	}
}

func TestUninstallKeepingData(t *testing.T) {
	h, r, units := installed(t)
	res, then := uninstall(t, h, false)

	if !r.ran("compose -f "+filepath.Join(h.Home, "stack", "v1.0.0", "compose.yml")) || !r.ran(" down --remove-orphans") {
		t.Fatalf("Fleetbase wasn't stopped: %v", r.calls)
	}
	if r.ran("--volumes") {
		t.Fatalf("removed volumes while keeping data: %v", r.calls)
	}
	checkServicesAndIdentityGone(t, h, r, units)
	then()
	for _, p := range []string{"config.yml", "data/mysql/ibdata1", "backups/20260101-000000/db", "secrets/generated.env", "current"} {
		if !exists(filepath.Join(h.Home, p)) {
			t.Fatalf("%s was deleted", p)
		}
	}
	if res.RemovedData || res.Home != h.Home {
		t.Fatalf("%+v", res)
	}
	j, err := journal.Load(h.Home)
	if err != nil || j.Kind != "uninstall" || j.Status != journal.Done || j.Step(engine.UninstallData) != nil {
		t.Fatalf("%+v %v", j, err)
	}
}

func TestUninstallRemovingData(t *testing.T) {
	h, r, units := installed(t)
	spool, err := OpenSpool(h.Home)
	if err != nil {
		t.Fatal(err)
	}
	res, then := uninstall(t, h, true)

	if !r.ran(" down --remove-orphans --volumes") {
		t.Fatalf("volumes kept: %v", r.calls)
	}
	checkServicesAndIdentityGone(t, h, r, units)
	// Until the result is delivered, only state/ is left: the journal and the unsent events.
	left, _ := os.ReadDir(h.Home)
	if len(left) != 1 || left[0].Name() != "state" {
		t.Fatalf("left before the result went: %v", left)
	}
	spool.Emit(events.Event{Kind: events.CommandResult})
	if evs, _ := spool.Pending(10); len(evs) != 1 {
		t.Fatal("the result couldn't be queued")
	}
	then()
	if exists(h.Home) {
		t.Fatal("the server folder is still there")
	}
	if !res.RemovedData {
		t.Fatalf("%+v", res)
	}
}

func TestUninstallAgainAfterItStoppedPartway(t *testing.T) {
	h, r, _ := installed(t)
	_, _ = uninstall(t, h, true)
	// Say the result was lost and the hosted app asks again: the stack's files are gone, so the project's name finds it.
	r.calls = nil
	raw, _ := json.Marshal(map[string]bool{"removeData": true})
	if _, _, err := h.Exec(context.Background(), Command{ID: "u2", Action: "fleetbase.uninstall", Params: raw}); err != nil {
		t.Fatal(err)
	}
	if !r.ran("docker compose -p fleetbase down --remove-orphans --volumes") {
		t.Fatalf("%v", r.calls)
	}
}

func TestUninstallIsRefusedWhileAnotherRunIsGoing(t *testing.T) {
	for _, kind := range []string{"upgrade", "restore", "install"} {
		t.Run(kind, func(t *testing.T) {
			h, _, units := installed(t)
			h.Engine.Run = noCommands{t}
			if _, err := journal.Create(h.Home, kind+"-1", kind, "v1.0.0", "v1.1.0", []string{"a"}); err != nil {
				t.Fatal(err)
			}
			_, then, err := h.Exec(context.Background(), Command{ID: "u", Action: "fleetbase.uninstall", Params: json.RawMessage(`{"removeData":true}`)})
			if failure.CodeOf(err) != failure.ActionRefused || then != nil {
				t.Fatalf("%v", err)
			}
			for _, p := range []string{"data/mysql/ibdata1", "secrets/agent.key", "state/agent.json"} {
				if !exists(filepath.Join(h.Home, p)) {
					t.Fatalf("%s was deleted", p)
				}
			}
			if left, _ := os.ReadDir(units); len(left) == 0 {
				t.Fatal("units removed")
			}
			if j, _ := journal.Load(h.Home); j.Kind != kind || j.Status != journal.Running {
				t.Fatalf("the %s's journal changed: %+v", kind, j)
			}
		})
	}
}

func TestUninstallRefusesBadParams(t *testing.T) {
	h, _, _ := installed(t)
	h.Engine.Run = noCommands{t}
	_, _, err := h.Exec(context.Background(), Command{ID: "u", Action: "fleetbase.uninstall", Params: json.RawMessage(`{"removeData":"yes"}`)})
	if failure.CodeOf(err) != failure.ActionRefused {
		t.Fatal(err)
	}
}
