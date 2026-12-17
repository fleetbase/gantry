// Package upgrade moves an install between versions. Its journal states, in order:
//
//	check → pull → maintenance_on → backup → swap → migrate → verify → reopen → done
//	                       on failure before reopen ↓
//	rollback_images → restore_db (if migrate started) → verify_rollback → reopen_rollback → rolled_back
//	                       on failure during rollback ↓
//	                needs_attention, and the maintenance page stays on
//
// Down migrations are never run: going back means the previous images and the pre-upgrade dump.
package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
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
	"github.com/fleetbase/gantry/internal/verify"
)

// Journal states.
const (
	StateCheck          = "check"
	StatePull           = "pull"
	StateMaintenanceOn  = "maintenance_on"
	StateBackup         = "backup"
	StateSwap           = "swap"
	StateMigrate        = "migrate"
	StateVerify         = "verify"
	StateReopen         = "reopen"
	StateRollbackImages = "rollback_images"
	StateRestoreDB      = "restore_db"
	StateVerifyRollback = "verify_rollback"
	StateReopenRollback = "reopen_rollback"
)

// Forward is the normal path.
var Forward = []string{StateCheck, StatePull, StateMaintenanceOn, StateBackup, StateSwap, StateMigrate, StateVerify, StateReopen}

// Back is what a failure runs.
var Back = []string{StateRollbackImages, StateRestoreDB, StateVerifyRollback, StateReopenRollback}

// RolledBack is the final status of a run that went back safely.
const RolledBack journal.Status = "rolled_back"

// Values kept in the journal, so a restart knows what has happened.
const (
	valSwapped     = "swapped"
	valMigrating   = "migrate_started"
	valBackup      = "backup"
	valRollingBack = "rolling_back"
	valDevStack    = "dev_stack"
	valExtensions  = "extensions_snapshot"
	valSourceDir   = "source"
	yes            = "true"
)

// Source is the release to move to. A signed release sets Manifest, Raw and Sig. A local stack, only
// reachable from the command line, sets DevFS, DevVersion and DevImages.
type Source struct {
	Manifest *manifest.Manifest
	Raw, Sig []byte

	DevFS      fs.FS
	DevVersion string
	DevImages  stack.Images
}

func (s Source) version() string {
	if s.Manifest != nil {
		return s.Manifest.Version
	}
	return s.DevVersion
}

// Upgrader runs upgrades on one server.
type Upgrader struct {
	Stack         *stack.Stack
	Config        config.Config
	Events        *events.Stream
	Backups       *backup.Manager
	Fetcher       *manifest.Fetcher
	EngineVersion string

	// Replaced in tests.
	Health func(ctx context.Context) health.Report
	Closed func(ctx context.Context, version string) error
	Public func(ctx context.Context, version string) error
	Free   func(path string) (uint64, error)

	// How long Check waits for a service reading unhealthy. Tests shorten them.
	HealthWait  time.Duration
	HealthEvery time.Duration
}

// New makes an upgrader.
func New(s *stack.Stack, c config.Config, ev *events.Stream, b *backup.Manager, f *manifest.Fetcher, engine string) *Upgrader {
	u := &Upgrader{Stack: s, Config: c, Events: ev, Backups: b, Fetcher: f, EngineVersion: engine, Free: sys.FreeBytes, HealthWait: 2 * time.Minute, HealthEvery: 10 * time.Second}
	u.Health = func(ctx context.Context) health.Report { return health.Collect(ctx, s, c, b) }
	u.Closed = func(ctx context.Context, version string) error {
		return (&verify.Verifier{Stack: s, Config: c, Version: version, Events: ev}).Closed(ctx)
	}
	u.Public = func(ctx context.Context, version string) error {
		return (&verify.Verifier{Stack: s, Config: c, Version: version, Events: ev}).Public(ctx)
	}
	return u
}

// CheckResult is what U04 shows. Check changes nothing.
type CheckResult struct {
	From            string   `json:"from"`
	To              string   `json:"to"`
	Risk            string   `json:"risk,omitempty"`
	MissingAcks     []string `json:"missing_acks,omitempty"`
	DowntimeMinutes int      `json:"downtime_minutes"`
}

// Check verifies the version path, engine version, free disk, current health and acknowledgements.
// The signature was checked when the manifest was parsed. It reports the first thing that stops the
// upgrade, and also fills in the downtime estimate: the install's own last backup time plus the
// manifest figure, because a big telematics history can take far longer to dump than a release
// note suggests.
func (u *Upgrader) Check(ctx context.Context, src Source, acks []string) (CheckResult, error) {
	from := u.Stack.CurrentVersion()
	res := CheckResult{From: from, To: src.version()}
	if from == "" {
		return res, failure.New(failure.VersionPath, "nothing is installed here yet")
	}
	report := u.Health(ctx)
	if report.LastBackupSecs > 0 {
		res.DowntimeMinutes = (report.LastBackupSecs + 59) / 60
	}
	if m := src.Manifest; m != nil {
		res.Risk = m.Risk
		res.DowntimeMinutes += m.DowntimeMinutes
		if err := m.CheckPath(from); err != nil {
			return res, err
		}
		if err := u.checkEngine(m); err != nil {
			return res, err
		}
		have := map[string]bool{}
		for _, a := range acks {
			have[a] = true
		}
		for _, s := range m.Steps {
			if s.Kind == "before-upgrade" && !have[s.ID] {
				res.MissingAcks = append(res.MissingAcks, s.ID)
			}
		}
		if len(res.MissingAcks) > 0 {
			return res, failure.New(failure.ActionNotAcked, fmt.Sprintf("%d required step(s) aren't acknowledged", len(res.MissingAcks)))
		}
	} else if src.DevVersion == from {
		return res, failure.New(failure.VersionPath, "already on "+from)
	}
	if !u.healthyWithin(ctx, report) {
		return res, failure.New(failure.UnhealthyBefore, "Fleetbase isn't healthy, so upgrading now would make it hard to tell what went wrong")
	}
	if err := u.checkDisk(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// healthyWithin gives a service a moment, as one slow health check on a busy server shouldn't stop an upgrade.
func (u *Upgrader) healthyWithin(ctx context.Context, report health.Report) bool {
	deadline := time.Now().Add(u.HealthWait)
	for !report.Healthy() {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(u.HealthEvery):
		}
		report = u.Health(ctx)
	}
	return true
}

func (u *Upgrader) checkEngine(m *manifest.Manifest) error {
	if u.EngineVersion == "dev" {
		return nil
	}
	have, err := manifest.ParseVersion(u.EngineVersion)
	if err != nil {
		return failure.Wrap(failure.EngineTooOld, "can't read this engine's version", err)
	}
	want, _ := manifest.ParseVersion(m.EngineMin)
	if have.Compare(want) < 0 {
		return failure.New(failure.EngineTooOld, fmt.Sprintf("this release needs engine %s or later", m.EngineMin)).WithFix("Run: gantry self-update")
	}
	return nil
}

// checkDisk wants room for the new images and two copies of the last backup, plus a margin.
func (u *Upgrader) checkDisk(ctx context.Context) error {
	free, err := u.Free(u.Stack.Home)
	if err != nil {
		return failure.Wrap(failure.Internal, "can't read free disk", err)
	}
	need := uint64(5 << 30)
	if all, err := u.Backups.List(ctx); err == nil && len(all) > 0 {
		need += 2 * uint64(all[0].Size())
	}
	if free < need {
		return failure.New(failure.NotEnoughDisk, fmt.Sprintf("%.1f GB free, and this upgrade needs about %.1f GB", float64(free)/(1<<30), float64(need)/(1<<30))).WithFix("Free up disk space, or remove old backups.")
	}
	return nil
}

// Start begins an upgrade.
func (u *Upgrader) Start(ctx context.Context, src Source, acks []string) error {
	from := u.Stack.CurrentVersion()
	run := "upgrade-" + time.Now().UTC().Format("20060102-150405")
	j, err := journal.Create(u.Stack.Home, run, "upgrade", from, src.version(), Forward)
	if err != nil {
		return err
	}
	j.Append(Back...)
	if src.Manifest == nil {
		j.Values[valDevStack] = yes
	}
	if err := j.Save(); err != nil {
		return err
	}
	u.Events.SetRun(run)
	u.Events.Emit(events.Event{Kind: events.RunStart, Message: fmt.Sprintf("upgrade %s to %s", from, src.version())})
	return u.run(ctx, j, src, acks)
}

// Resume carries on after a restart. It's what gantry-resume runs at boot.
func (u *Upgrader) Resume(ctx context.Context, j *journal.Journal) error {
	u.Events.SetRun(j.Run)
	u.Events.Logf("resume", "carrying on %s from %s", j.Run, currentStep(j))
	if j.Values[valRollingBack] == yes || anyFailed(j) {
		return u.rollback(ctx, j)
	}
	// A crash before the release's files were saved has nothing to resume against, and nothing has
	// changed yet, so that run just ends.
	src, err := u.reloadSource(j)
	if err != nil {
		if j.Step(StateMaintenanceOn).Status == journal.Done {
			return u.rollback(ctx, j)
		}
		j.Status = journal.Failed
		_ = j.Save()
		u.Events.Failed(events.RunFailed, "", err)
		return err
	}
	return u.run(ctx, j, src, nil)
}

func anyFailed(j *journal.Journal) bool {
	for _, s := range j.Steps {
		if s.Status == journal.Failed {
			return true
		}
	}
	return false
}

func currentStep(j *journal.Journal) string {
	for _, s := range j.Steps {
		if s.Status != journal.Done {
			return s.ID
		}
	}
	return "the end"
}

func (u *Upgrader) reloadSource(j *journal.Journal) (Source, error) {
	if j.Values[valDevStack] == yes {
		return Source{DevVersion: j.To}, nil
	}
	dir := u.Stack.VersionDir(j.To)
	m, err := loadVerified(dir, u.Fetcher.Keys)
	if err != nil {
		return Source{}, err
	}
	return Source{Manifest: m}, nil
}

func (u *Upgrader) run(ctx context.Context, j *journal.Journal, src Source, acks []string) error {
	to := j.To
	forward := []journal.Action{
		{ID: StateCheck, Message: "Checking this upgrade is safe", Run: func(ctx context.Context) error {
			_, err := u.Check(ctx, src, acks)
			return err
		}},
		{ID: StatePull, Message: "Downloading the new version", Run: func(ctx context.Context) error { return u.pull(ctx, src, to) }},
		{ID: StateMaintenanceOn, Message: "Showing the maintenance page", Run: func(context.Context) error { return u.Stack.Maintenance(true) }},
		{ID: StateBackup, Message: "Backing up", Run: func(ctx context.Context) error {
			meta, err := u.Backups.Run(ctx, j.From, "pre-upgrade")
			if err != nil {
				return err
			}
			j.Values[valBackup] = meta.ID
			// The installed extensions too: the new version re-resolves them against its core, and a
			// rollback needs the ones the previous version ran with.
			taken, err := u.Stack.SnapshotExtensions()
			if err != nil {
				return failure.Wrap(failure.BackupFailed, "couldn't copy the installed extensions aside", err)
			}
			if taken {
				j.Values[valExtensions] = yes
			}
			return j.Save()
		}},
		{ID: StateSwap, Message: "Starting the new version", Run: func(ctx context.Context) error {
			j.Values[valSwapped] = yes
			if err := j.Save(); err != nil {
				return err
			}
			if err := u.Stack.SetCurrent(to); err != nil {
				return err
			}
			if err := u.Stack.Up(ctx, to); err != nil {
				return failure.Wrap(failure.StartFailed, "the new version didn't start", err)
			}
			return nil
		}},
		{ID: StateMigrate, Message: "Updating extensions and the database", Run: func(ctx context.Context) error {
			// The installed extensions first, so their migrations run with core's. Neither touches the database.
			if err := u.Stack.SyncExtensions(ctx, to, false); err != nil {
				return err
			}
			if err := u.Stack.FetchExtensionEngines(ctx, to); err != nil {
				return err
			}
			// Recorded first, so a crash during migrations still restores the database.
			j.Values[valMigrating] = yes
			if err := j.Save(); err != nil {
				return err
			}
			if _, err := u.Stack.Compose(ctx, to, "exec", "-T", "application", "./deploy.sh"); err != nil {
				return failure.Wrap(failure.DeployFailed, "updating the database failed", err)
			}
			return nil
		}},
		{ID: StateVerify, Message: "Testing everything", Run: func(ctx context.Context) error { return u.Closed(ctx, to) }},
		{ID: StateReopen, Message: "Reopening", Run: func(ctx context.Context) error {
			if err := u.Stack.Maintenance(false); err != nil {
				return err
			}
			if err := u.Public(ctx, to); err != nil {
				_ = u.Stack.Maintenance(true)
				return err
			}
			return nil
		}},
	}
	err := j.RunSteps(ctx, u.Events, forward)
	if err == nil {
		j.Status = journal.Done
		if err := j.Save(); err != nil {
			return err
		}
		u.Events.Emit(events.Event{Kind: events.RunDone, Message: "Upgraded to " + to})
		return nil
	}
	// A cancelled context means we're being stopped, not that the upgrade failed: the step stays
	// recorded, and resume decides at the next boot.
	if errors.Is(err, context.Canceled) {
		return err
	}
	// Nothing changed yet, so there's nothing to undo.
	if j.Step(StateMaintenanceOn).Status != journal.Done {
		j.Status = journal.Failed
		if serr := j.Save(); serr != nil {
			return errors.Join(err, serr)
		}
		u.Events.Failed(events.RunFailed, "", err)
		return err
	}
	if rerr := u.rollback(ctx, j); rerr != nil {
		return rerr
	}
	return err
}

func (u *Upgrader) pull(ctx context.Context, src Source, to string) error {
	if src.Manifest != nil {
		dir := u.Stack.VersionDir(to)
		if len(src.Raw) > 0 {
			if err := u.Fetcher.FetchStack(ctx, src.Manifest, dir); err != nil {
				return err
			}
			if err := sys.WriteFile(filepath.Join(dir, "manifest.yml"), src.Raw, 0o644); err != nil {
				return err
			}
			if err := sys.WriteFile(filepath.Join(dir, "manifest.yml.sig"), src.Sig, 0o644); err != nil {
				return err
			}
		}
		m := src.Manifest
		if err := u.Stack.RenderVersion(u.Config, to, stack.Images{API: m.Images.API, Console: m.Images.Console, ConsoleBuilder: m.Images.ConsoleBuilder, Socket: m.Images.Socket}); err != nil {
			return err
		}
	} else if src.DevFS != nil {
		if err := u.Stack.InstallFiles(to, src.DevFS); err != nil {
			return err
		}
		if err := u.Stack.RenderVersion(u.Config, to, src.DevImages); err != nil {
			return err
		}
	}
	if src.DevImages.API != "" {
		return nil
	}
	if _, err := u.Stack.Compose(ctx, to, "pull", "--quiet", "--ignore-buildable"); err != nil {
		if src.Manifest == nil {
			u.Events.Logf(StatePull, "pull failed, carrying on with local images: %v", err)
			return nil
		}
		return failure.Wrap(failure.PullFailed, "couldn't download the new version", err)
	}
	// Built before the site closes, so it adds nothing to the downtime.
	u.Events.Logf(StatePull, "building the console for %s", u.Config.Domain.API)
	return u.Stack.BuildConsole(ctx, to)
}

// rollback puts the previous version back. It keeps the maintenance page on until that version has
// passed its tests, and leaves it on if anything here fails.
func (u *Upgrader) rollback(ctx context.Context, j *journal.Journal) error {
	j.Values[valRollingBack] = yes
	if err := j.Save(); err != nil {
		return err
	}
	if err := u.Stack.Maintenance(true); err != nil {
		return u.attention(j, err)
	}
	from := j.From
	back := []journal.Action{
		{ID: StateRollbackImages, Message: "Going back to " + from, Run: func(ctx context.Context) error {
			if j.Values[valSwapped] != yes {
				return nil
			}
			if j.Values[valExtensions] == yes {
				if err := u.Stack.RestoreExtensionsSnapshot(); err != nil {
					return failure.Wrap(failure.RollbackFailed, "couldn't put the installed extensions back", err)
				}
			}
			if err := u.Stack.SetCurrent(from); err != nil {
				return err
			}
			if err := u.Stack.Up(ctx, from); err != nil {
				return failure.Wrap(failure.RollbackFailed, "the previous version didn't start", err)
			}
			return nil
		}},
		{ID: StateRestoreDB, Message: "Restoring the database", Run: func(ctx context.Context) error {
			if j.Values[valMigrating] != yes {
				return nil
			}
			dir, meta, err := u.Backups.Fetch(ctx, j.Values[valBackup])
			if err != nil {
				return failure.Wrap(failure.RollbackFailed, "the pre-upgrade backup can't be read", err)
			}
			if err := u.Backups.RestoreDatabases(ctx, from, dir, meta); err != nil {
				return failure.Wrap(failure.RollbackFailed, "couldn't restore the database", err)
			}
			return nil
		}},
		{ID: StateVerifyRollback, Message: "Testing everything", Run: func(ctx context.Context) error { return u.Closed(ctx, from) }},
		{ID: StateReopenRollback, Message: "Reopening", Run: func(ctx context.Context) error {
			if err := u.Stack.Maintenance(false); err != nil {
				return err
			}
			if err := u.Public(ctx, from); err != nil {
				_ = u.Stack.Maintenance(true)
				return err
			}
			return nil
		}},
	}
	if err := j.RunSteps(ctx, u.Events, back); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return u.attention(j, err)
	}
	j.Status = RolledBack
	if err := j.Save(); err != nil {
		return err
	}
	message := "Went back to " + from + ". Your data is as it was before the upgrade."
	if j.Kind == "rollback" {
		// Asked for by hand, some time after the upgrade, so it undoes what's changed since.
		message = "Went back to " + from + ". Anything changed since the upgrade is gone."
	}
	u.Events.Emit(events.Event{Kind: events.RunDone, Message: message, Data: map[string]any{"status": string(RolledBack)}})
	return nil
}

func (u *Upgrader) attention(j *journal.Journal, err error) error {
	_ = u.Stack.Maintenance(true)
	j.Status = journal.Attention
	if serr := j.Save(); serr != nil {
		err = errors.Join(err, serr)
	}
	u.Events.FailedWith(events.RunFailed, "", err, map[string]any{"status": string(journal.Attention)})
	return err
}

// RetryAttention tries the rollback again after someone has fixed what stopped it.
func (u *Upgrader) RetryAttention(ctx context.Context, j *journal.Journal) error {
	if j.Status != journal.Attention {
		return fmt.Errorf("%s doesn't need attention", j.Run)
	}
	j.Status = journal.Running
	u.Events.SetRun(j.Run)
	return u.rollback(ctx, j)
}

// RollbackDone goes back after a finished upgrade, for when a problem turns up later. Unlike an
// automatic rollback, this loses anything changed since the upgrade, which is why the caller needs
// a typed confirmation.
func (u *Upgrader) RollbackDone(ctx context.Context) error {
	last, err := journal.Load(u.Stack.Home)
	if err != nil {
		return fmt.Errorf("no upgrade to roll back: %w", err)
	}
	if last.Kind != "upgrade" || last.Status != journal.Done {
		return fmt.Errorf("the last run, %s, isn't a finished upgrade", last.Run)
	}
	if last.Values[valBackup] == "" {
		return errors.New("that upgrade has no pre-upgrade backup")
	}
	run := "rollback-" + time.Now().UTC().Format("20060102-150405")
	j, err := journal.Create(u.Stack.Home, run, "rollback", last.To, last.From, Back)
	if err != nil {
		return err
	}
	// In this journal, From is where to go back to.
	j.From = last.From
	j.To = last.To
	j.Values[valBackup] = last.Values[valBackup]
	j.Values[valSwapped] = yes
	j.Values[valMigrating] = yes
	j.Values[valExtensions] = last.Values[valExtensions]
	if err := j.Save(); err != nil {
		return err
	}
	u.Events.SetRun(run)
	u.Events.Emit(events.Event{Kind: events.RunStart, Message: "rollback to " + last.From})
	return u.rollback(ctx, j)
}
