// Package restore puts a backup back on the same server. The site stays closed until the restored
// install has passed its tests. A new server goes through gantry install --from-backup instead.
package restore

import (
	"context"
	"errors"
	"time"

	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/verify"
)

// Steps, in order.
var Steps = []string{"fetch", "maintenance_on", "safety_backup", "stop", "restore_db", "restore_files", "start", "verify", "reopen"}

// Restorer runs a restore.
type Restorer struct {
	Stack   *stack.Stack
	Config  config.Config
	Events  *events.Stream
	Backups *backup.Manager
	// Replaced in tests.
	Closed func(ctx context.Context, version string) error
}

// New makes a restorer.
func New(s *stack.Stack, c config.Config, ev *events.Stream, b *backup.Manager) *Restorer {
	return &Restorer{Stack: s, Config: c, Events: ev, Backups: b, Closed: func(ctx context.Context, version string) error {
		return (&verify.Verifier{Stack: s, Config: c, Version: version, Events: ev}).Closed(ctx)
	}}
}

// Run restores a backup. The caller has already checked the customer's typed confirmation.
func (r *Restorer) Run(ctx context.Context, id string) error {
	version := r.Stack.CurrentVersion()
	if version == "" {
		return errors.New("nothing is installed here. On a new server use: gantry install --from-backup")
	}
	// A restore that stopped halfway can only be finished by restoring again, so it doesn't block this one.
	if last, err := journal.Load(r.Stack.Home); err == nil && last.Kind == "restore" && last.Status == journal.Attention {
		if err := last.Archive(r.Stack.Home); err != nil {
			return err
		}
	}
	run := "restore-" + time.Now().UTC().Format("20060102-150405")
	j, err := journal.Create(r.Stack.Home, run, "restore", version, version, Steps)
	if err != nil {
		return err
	}
	r.Events.SetRun(run)
	r.Events.Emit(events.Event{Kind: events.RunStart, Message: "restore " + id})
	var dir string
	var meta backup.Meta
	apiServices := []string{"application", "queue", "scheduler"}
	actions := []journal.Action{
		{ID: "fetch", Message: "Getting the backup", Run: func(ctx context.Context) (err error) {
			dir, meta, err = r.Backups.Fetch(ctx, id)
			if err != nil {
				return err
			}
			if meta.Version != version {
				return failure.New(failure.RestoreFailed, "this backup is from "+meta.Version+" and this server runs "+version).WithFix("Roll back to " + meta.Version + " first, or restore on a new server.")
			}
			return nil
		}},
		{ID: "maintenance_on", Message: "Showing the maintenance page", Run: func(context.Context) error { return r.Stack.Maintenance(true) }},
		{ID: "safety_backup", Message: "Backing up what's there now", Run: func(ctx context.Context) error {
			_, err := r.Backups.Run(ctx, version, "pre-restore")
			return err
		}},
		{ID: "stop", Message: "Stopping Fleetbase", Run: func(ctx context.Context) error {
			if _, err := r.Stack.Compose(ctx, version, append([]string{"stop"}, apiServices...)...); err != nil {
				return failure.Wrap(failure.RestoreFailed, "couldn't stop Fleetbase", err)
			}
			return nil
		}},
		{ID: "restore_db", Message: "Restoring the database", Run: func(ctx context.Context) error {
			return r.Backups.RestoreDatabases(ctx, version, dir, meta)
		}},
		{ID: "restore_files", Message: "Restoring files", Run: func(context.Context) error { return r.Backups.RestoreFiles(dir) }},
		{ID: "start", Message: "Starting Fleetbase", Run: func(ctx context.Context) error {
			if err := r.Stack.Up(ctx, version); err != nil {
				return failure.Wrap(failure.StartFailed, "Fleetbase didn't start", err)
			}
			// The backup's extensions list is back in place: install exactly what it holds.
			return r.Stack.SyncExtensions(ctx, version, true)
		}},
		{ID: "verify", Message: "Testing everything", Run: func(ctx context.Context) error { return r.Closed(ctx, version) }},
		{ID: "reopen", Message: "Reopening", Run: func(context.Context) error { return r.Stack.Maintenance(false) }},
	}
	if err := j.RunSteps(ctx, r.Events, actions); err != nil {
		// The site stays closed: part-restored data must not take new orders.
		j.Status = journal.Attention
		_ = j.Save()
		r.Events.FailedWith(events.RunFailed, "", err, map[string]any{"status": string(journal.Attention)})
		return err
	}
	j.Status = journal.Done
	if err := j.Save(); err != nil {
		return err
	}
	r.Events.Emit(events.Event{Kind: events.RunDone, Message: "Restored backup " + id})
	return nil
}
