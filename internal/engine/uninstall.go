package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/systemd"
)

// Uninstall steps, in order. Data only runs when the data is being removed.
const (
	UninstallStop     = "stop"
	UninstallData     = "data"
	UninstallServices = "services"
	UninstallIdentity = "identity"
)

// UninstallOptions says what to take away.
type UninstallOptions struct {
	// RemoveData deletes the database, uploaded files, backups, settings and secrets as well. Without it they stay in
	// the server folder, and an install there can be started again from them.
	RemoveData bool
	// Forget deletes the agent's identity. The agent package owns that file, so it hands this in.
	Forget func() error
}

// UninstallResult is what the hosted app is told.
type UninstallResult struct {
	RemovedData bool   `json:"removed_data"`
	Home        string `json:"home"`
	// Binary is the gantry program, which stays: it's what's running this. Delete it by hand if you want it gone.
	Binary string `json:"binary,omitempty"`
}

// Uninstall stops Fleetbase and removes what Gantry set up on this server. It refuses while another run is in
// progress, because an upgrade or restore stopped halfway leaves data in an unknown state. The returned func finishes
// the job: with RemoveData it deletes what's left of the server folder, which holds the journal and the agent's unsent
// events, so call it once the result has been delivered.
func (e *Engine) Uninstall(ctx context.Context, o UninstallOptions) (UninstallResult, func() error, error) {
	home, err := filepath.Abs(e.Home)
	if err != nil {
		return UninstallResult{}, nil, err
	}
	if home == "/" || filepath.Dir(home) == "/" {
		return UninstallResult{}, nil, failure.New(failure.ActionRefused, "the server folder "+home+" is too close to / to delete")
	}
	if old, err := journal.Load(home); err == nil {
		if old.Status == journal.Running && old.Kind != "uninstall" {
			return UninstallResult{}, nil, failure.New(failure.ActionRefused, fmt.Sprintf("%s %s is still running, and stopping it now could leave your data half changed", old.Kind, old.Run)).WithFix("Wait for it to finish, then delete the install again.")
		}
		// A finished run goes to the history as usual. One needing attention, or an uninstall that stopped partway,
		// goes too: removing everything is how this one ends.
		if old.Status == journal.Running || old.Status == journal.Attention {
			if err := old.Archive(home); err != nil {
				return UninstallResult{}, nil, err
			}
		}
	} else if !errors.Is(err, journal.ErrNone) {
		return UninstallResult{}, nil, err
	}

	steps := []string{UninstallStop}
	if o.RemoveData {
		steps = append(steps, UninstallData)
	}
	steps = append(steps, UninstallServices, UninstallIdentity)
	run := "uninstall-" + time.Now().UTC().Format("20060102-150405")
	j, err := journal.Create(home, run, "uninstall", e.stack().CurrentVersion(), "", steps)
	if err != nil {
		return UninstallResult{}, nil, err
	}
	e.Events.SetRun(run)
	msg := "uninstall, keeping your data in " + home
	if o.RemoveData {
		msg = "uninstall, removing your data"
	}
	e.Events.Emit(events.Event{Kind: events.RunStart, Message: msg})

	exe, _ := os.Executable()
	keep := keepWhileRunning(home, exe)
	actions := []journal.Action{
		{ID: UninstallStop, Message: "Stopping Fleetbase", Run: func(ctx context.Context) error {
			if err := e.stack().Down(ctx, o.RemoveData); err != nil {
				return failure.Wrap(failure.Internal, "Fleetbase's containers didn't stop", err)
			}
			return nil
		}},
		{ID: UninstallData, Message: "Deleting the database, uploaded files, backups and settings", Run: func(context.Context) error {
			return removeAllExcept(home, keep)
		}},
		{ID: UninstallServices, Message: "Removing Gantry's background services", Run: func(ctx context.Context) error {
			return systemd.RemoveUnits(ctx, e.Run)
		}},
		{ID: UninstallIdentity, Message: "Disconnecting from the hosted app", Run: func(context.Context) error {
			if o.Forget == nil {
				return nil
			}
			return o.Forget()
		}},
	}
	if !o.RemoveData {
		actions = append(actions[:1], actions[2:]...)
	}
	if err := j.RunSteps(ctx, e.Events, actions); err != nil {
		j.Status = journal.Failed
		_ = j.Save()
		e.Events.Failed(events.RunFailed, "", err)
		return UninstallResult{}, nil, err
	}
	j.Status = journal.Done
	if err := j.Save(); err != nil {
		return UninstallResult{}, nil, err
	}
	e.Events.Emit(events.Event{Kind: events.RunDone, Message: "Fleetbase is uninstalled"})

	res := UninstallResult{RemovedData: o.RemoveData, Home: home}
	if exe != "" {
		res.Binary = exe
	}
	finish := func() error { return nil }
	if o.RemoveData {
		finish = func() error {
			if err := removeAllExcept(home, keepExe(home, exe)); err != nil {
				return err
			}
			// Gone unless the program itself is inside it.
			if err := os.Remove(home); err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) {
				return err
			}
			return nil
		}
	}
	return res, finish, nil
}

// keepWhileRunning is what the data step leaves: state/, with the journal and the agent's unsent events, and the
// program if it lives in the server folder.
func keepWhileRunning(home, exe string) map[string]bool {
	k := keepExe(home, exe)
	k["state"] = true
	return k
}

// keepExe names the top-level entry of home that holds the running program, if any.
func keepExe(home, exe string) map[string]bool {
	k := map[string]bool{}
	if exe == "" {
		return k
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if realHome, err := filepath.EvalSymlinks(home); err == nil {
		home = realHome
	}
	rel, err := filepath.Rel(home, exe)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return k
	}
	k[strings.Split(rel, string(filepath.Separator))[0]] = true
	return k
}

// removeAllExcept deletes everything in dir except the named top-level entries.
func removeAllExcept(dir string, keep map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, en := range entries {
		if keep[en.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, en.Name())); err != nil {
			return err
		}
	}
	return nil
}
