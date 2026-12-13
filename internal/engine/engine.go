// Package engine connects the commands to the work. The terminal and the agent both go through it,
// so every action behaves the same wherever it starts. Every command works with no hosted app.
package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/health"
	"github.com/fleetbase/gantry/internal/install"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/manifest"
	"github.com/fleetbase/gantry/internal/preflight"
	"github.com/fleetbase/gantry/internal/restore"
	"github.com/fleetbase/gantry/internal/selfupdate"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/support"
	"github.com/fleetbase/gantry/internal/sys"
	"github.com/fleetbase/gantry/internal/upgrade"
)

// Version is set with -ldflags at release. "dev" skips the engine version check.
var Version = "dev"

// Engine works on one server folder.
type Engine struct {
	Home   string
	Run    sys.Runner
	Events *events.Stream
	Client *http.Client
	// Where releases come from. Empty means the public release pages.
	ReleaseURL string
}

// New makes an engine.
func New(home string, ev *events.Stream) *Engine {
	return &Engine{Home: home, Run: sys.Exec{}, Events: ev, Client: http.DefaultClient}
}

func (e *Engine) stack() *stack.Stack { return &stack.Stack{Home: e.Home, Run: e.Run} }

func (e *Engine) fetcher() *manifest.Fetcher {
	return &manifest.Fetcher{Client: e.Client, BaseURL: e.ReleaseURL, Keys: manifest.Keys()}
}

func (e *Engine) config() (config.Config, error) {
	c, err := config.Load(e.Home)
	if errors.Is(err, os.ErrNotExist) {
		return c, errors.New("nothing is set up in " + e.Home)
	}
	return c, err
}

func (e *Engine) backups(c config.Config) *backup.Manager {
	return &backup.Manager{Stack: e.stack(), Config: c, Events: e.Events}
}

func (e *Engine) upgrader(c config.Config) *upgrade.Upgrader {
	return upgrade.New(e.stack(), c, e.Events, e.backups(c), e.fetcher(), Version)
}

// Preflight runs P01's checks.
func (e *Engine) Preflight(ctx context.Context) preflight.Report {
	var cp *config.Config
	if c, err := config.Load(e.Home); err == nil {
		cp = &c
	}
	return install.Preflight(ctx, e.Run, e.Home, cp)
}

// Install runs a fresh install and returns the link for creating the first account.
func (e *Engine) Install(ctx context.Context, o install.Options) (string, error) {
	o.Home = e.Home
	if o.Fetcher == nil {
		o.Fetcher = e.fetcher()
	}
	if o.Bin == "" {
		o.Bin, _ = os.Executable()
	}
	in := install.New(o, e.Run, e.Events)
	if err := in.Execute(ctx); err != nil {
		return "", err
	}
	return in.SetupLink(), nil
}

// SetupLink is the link for creating the first account. It only reads this server, so it never crosses to the hosted
// app. The token stops working once the first company exists.
func (e *Engine) SetupLink() (string, error) {
	c, err := e.config()
	if err != nil {
		return "", err
	}
	return install.New(install.Options{Home: e.Home, Config: c}, e.Run, e.Events).SetupLink(), nil
}

// RetryInstall carries on from the step that failed. It's the Retry button on I02.
func (e *Engine) RetryInstall(ctx context.Context) (string, error) {
	c, err := e.config()
	if err != nil {
		return "", err
	}
	j, err := journal.Load(e.Home)
	if err != nil {
		return "", errors.New("there's no install to retry")
	}
	return e.Install(ctx, install.Options{Config: c, Version: j.Values["version"]})
}

// Status reads the server.
func (e *Engine) Status(ctx context.Context) (health.Report, error) {
	c, err := e.config()
	if err != nil {
		return health.Report{}, err
	}
	return health.Collect(ctx, e.stack(), c, e.backups(c)), nil
}

// LoadRelease gets a signed release: the latest when version is empty.
func (e *Engine) LoadRelease(ctx context.Context, version string) (upgrade.Source, error) {
	m, raw, sig, err := e.fetcher().Fetch(ctx, version)
	if err != nil {
		return upgrade.Source{}, err
	}
	return upgrade.Source{Manifest: m, Raw: raw, Sig: sig}, nil
}

// VerifiedRelease checks a manifest the agent was handed. The hosted app can't get past this: it
// relays the file, and it doesn't hold the signing key.
func (e *Engine) VerifiedRelease(raw, sig []byte) (upgrade.Source, error) {
	m, err := manifest.Verify(raw, sig, manifest.Keys())
	if err != nil {
		return upgrade.Source{}, err
	}
	return upgrade.Source{Manifest: m, Raw: raw, Sig: sig}, nil
}

// CheckUpgrade changes nothing.
func (e *Engine) CheckUpgrade(ctx context.Context, src upgrade.Source, acks []string) (upgrade.CheckResult, error) {
	c, err := e.config()
	if err != nil {
		return upgrade.CheckResult{}, err
	}
	return e.upgrader(c).Check(ctx, src, acks)
}

// Upgrade runs an upgrade.
func (e *Engine) Upgrade(ctx context.Context, src upgrade.Source, acks []string) error {
	c, err := e.config()
	if err != nil {
		return err
	}
	return e.upgrader(c).Start(ctx, src, acks)
}

// AutomaticUpgrade is what an automated start from the hosted app has to pass as well. The customer's
// switch is on the server, so the hosted app can't change it.
func (e *Engine) AutomaticUpgrade(c config.Config, src upgrade.Source) error {
	if !c.Agent.Automation {
		return failure.New(failure.AutomationOff, "changes from the hosted app are turned off on this server").WithFix("Run: gantry automation on")
	}
	// A review release only gets here after staff cleared it, for an install on the third policy. Action never does.
	if src.Manifest == nil || src.Manifest.Risk == manifest.RiskAction {
		return failure.New(failure.ActionRefused, "a release that needs action can't upgrade automatically")
	}
	return nil
}

// Confirm checks what the customer typed against the install's address.
func (e *Engine) Confirm(c config.Config, typed string) error {
	if strings.TrimSpace(typed) != c.Domain.Console {
		return failure.New(failure.ConfirmationNeeded, "type this install's address to confirm: "+c.Domain.Console)
	}
	return nil
}

// Rollback goes back after a finished upgrade, or retries one that needs attention.
func (e *Engine) Rollback(ctx context.Context, typed string) error {
	c, err := e.config()
	if err != nil {
		return err
	}
	if err := e.Confirm(c, typed); err != nil {
		return err
	}
	u := e.upgrader(c)
	if j, err := journal.Load(e.Home); err == nil && j.Status == journal.Attention && j.Kind != "restore" {
		return u.RetryAttention(ctx, j)
	}
	return u.RollbackDone(ctx)
}

// Resume carries on an interrupted run. It does nothing when there's nothing to do, and it won't
// retry something needing attention at boot: a person should look at that first.
func (e *Engine) Resume(ctx context.Context) error {
	j, err := journal.Load(e.Home)
	if errors.Is(err, journal.ErrNone) {
		return nil
	}
	if err != nil {
		return err
	}
	if j.Status != journal.Running {
		return nil
	}
	c, err := e.config()
	if err != nil {
		// An install that died before writing config.yml has changed nothing worth resuming.
		return nil
	}
	e.Events.SetRun(j.Run)
	switch j.Kind {
	case "upgrade", "rollback":
		return e.upgrader(c).Resume(ctx, j)
	case "install":
		_, err := e.RetryInstall(ctx)
		return err
	case "uninstall":
		// Nothing to carry on at boot: the hosted app asks again, and a new uninstall picks up from here.
		return nil
	default:
		// A restore stopped partway has data in an unknown state. It stays closed for a person.
		_ = e.stack().Maintenance(true)
		j.Status = journal.Attention
		return j.Save()
	}
}

// Backup makes a backup now.
func (e *Engine) Backup(ctx context.Context, reason string) (backup.Meta, error) {
	c, err := e.config()
	if err != nil {
		return backup.Meta{}, err
	}
	s := e.stack()
	v := s.CurrentVersion()
	if v == "" {
		return backup.Meta{}, errors.New("nothing is installed here yet")
	}
	return e.backups(c).Run(ctx, v, reason)
}

// Backups lists backups.
func (e *Engine) Backups(ctx context.Context) ([]backup.Meta, error) {
	c, err := e.config()
	if err != nil {
		return nil, err
	}
	return e.backups(c).List(ctx)
}

// Restore restores a backup here.
func (e *Engine) Restore(ctx context.Context, id, typed string) error {
	c, err := e.config()
	if err != nil {
		return err
	}
	if err := e.Confirm(c, typed); err != nil {
		return err
	}
	return restore.New(e.stack(), c, e.Events, e.backups(c)).Run(ctx, id)
}

// Support gathers a bundle's contents, already cleaned.
func (e *Engine) Support(ctx context.Context) ([]support.Item, error) {
	c, err := e.config()
	if err != nil {
		return nil, err
	}
	report := health.Collect(ctx, e.stack(), c, e.backups(c))
	return support.Collect(ctx, e.stack(), c, report)
}

// SetAutomation is gantry automation on|off.
func (e *Engine) SetAutomation(on bool) error {
	c, err := e.config()
	if err != nil {
		return err
	}
	c.Agent.Automation = on
	return config.Save(e.Home, c)
}

// ApplyConfig saves new settings, and re-renders and restarts if Fleetbase is installed.
func (e *Engine) ApplyConfig(ctx context.Context, c config.Config, sealed string) error {
	s := e.stack()
	if err := s.EnsureLayout(); err != nil {
		return err
	}
	if sealed != "" {
		if err := s.Unseal(sealed); err != nil {
			return fmt.Errorf("sealed settings: %w", err)
		}
	}
	// The server decides this one, not whoever is sending settings.
	if old, err := config.Load(e.Home); err == nil {
		c.Agent = old.Agent
	} else {
		c.Agent = config.Agent{Automation: true}
	}
	c.Fill()
	if err := config.Save(e.Home, c); err != nil {
		return err
	}
	if err := s.RenderConfig(c); err != nil {
		return err
	}
	v := s.CurrentVersion()
	if v == "" {
		return nil
	}
	// The addresses are in stack.env and built into the console, so both follow the new settings.
	img, err := s.VersionImages(v)
	if err != nil {
		return err
	}
	if err := s.RenderVersion(c, v, img); err != nil {
		return err
	}
	if err := s.BuildConsole(ctx, v); err != nil {
		return err
	}
	if err := s.Up(ctx, v); err != nil {
		return failure.Wrap(failure.StartFailed, "Fleetbase didn't restart with the new settings", err)
	}
	return nil
}

// SelfUpdate replaces this binary with the latest signed one.
func (e *Engine) SelfUpdate(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return selfupdate.Update(ctx, e.Client, "", manifest.Keys(), exe, Version)
}
