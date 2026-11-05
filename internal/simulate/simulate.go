// Package simulate plays back events from fixtures, so the hosted app can be built and browser-tested
// through every state of every screen with no real server: gantry agent simulate.
package simulate

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/fleetbase/gantry/internal/agent"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/health"
	"github.com/fleetbase/gantry/internal/install"
	"github.com/fleetbase/gantry/internal/preflight"
	"github.com/fleetbase/gantry/internal/upgrade"
)

// failAt describes a step that fails.
type failAt struct {
	step string
	code failure.Code
	msg  string
	fix  string
}

func runEvents(run string, steps []string, f *failAt, doneMsg string) []events.Event {
	out := []events.Event{{Run: run, Kind: events.RunStart, Message: run}}
	for _, s := range steps {
		out = append(out, events.Event{Run: run, Kind: events.StepStart, Step: s})
		if f != nil && f.step == s {
			out = append(out, events.Event{Run: run, Kind: events.StepFailed, Step: s, Code: f.code, Owner: failure.OwnerOf(f.code), Message: f.msg, Fix: f.fix})
			out = append(out, events.Event{Run: run, Kind: events.RunFailed, Code: f.code, Owner: failure.OwnerOf(f.code), Message: f.msg, Fix: f.fix})
			return out
		}
		out = append(out, events.Event{Run: run, Kind: events.StepDone, Step: s})
	}
	if doneMsg != "" {
		out = append(out, events.Event{Run: run, Kind: events.RunDone, Message: doneMsg})
	}
	return out
}

// Fixtures are named scenarios: the same event shapes the real engine sends.
func Fixtures() map[string][]events.Event {
	certFail := &failAt{install.StepCertificate, failure.CertificateFailed, "couldn't get a certificate", "Check that port 80 is open to the internet, on your server and in your provider's firewall."}
	ourFail := &failAt{install.StepDatabase, failure.DeployFailed, "setting up the database failed", ""}
	migrate := &failAt{upgrade.StateMigrate, failure.DeployFailed, "updating the database failed", ""}

	rollback := runEvents("upgrade-sim", upgrade.Forward[:6], migrate, "")
	rollback = rollback[:len(rollback)-1] // the run hasn't ended: it goes back
	rollback = append(rollback, runEvents("upgrade-sim", upgrade.Back, nil, "Went back to v0.7.76. Your data is as it was before the upgrade.")[1:]...)
	rollback[len(rollback)-1].Data = map[string]any{"status": string(upgrade.RolledBack)}

	attention := runEvents("upgrade-sim", upgrade.Forward[:6], migrate, "")
	attention = attention[:len(attention)-1]
	attention = append(attention, runEvents("upgrade-sim", upgrade.Back[:3], &failAt{upgrade.StateVerifyRollback, failure.VerifyFailed, "the previous version didn't pass its tests", ""}, "")[1:]...)
	attention[len(attention)-1].Data = map[string]any{"status": "needs_attention"}

	return map[string][]events.Event{
		"install-ok":          runEvents("install-sim", install.Steps, nil, "Fleetbase is running"),
		"install-fail-yours":  runEvents("install-sim", install.Steps, certFail, ""),
		"install-fail-ours":   runEvents("install-sim", install.Steps, ourFail, ""),
		"upgrade-ok":          runEvents("upgrade-sim", upgrade.Forward, nil, "Upgraded to v0.7.77"),
		"upgrade-rolled-back": rollback,
		"upgrade-attention":   attention,
		"backup-ok":           runEvents("backup-sim", []string{"backup"}, nil, "Backup finished"),
		"restore-ok":          runEvents("restore-sim", []string{"fetch", "maintenance_on", "safety_backup", "stop", "restore_db", "restore_files", "start", "verify", "reopen"}, nil, "Restored"),
	}
}

// Names lists the fixtures.
func Names() []string {
	var out []string
	for k := range Fixtures() {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// SampleReport is what a healthy simulated server reports.
func SampleReport() health.Report {
	now := time.Now().UTC()
	cert := now.Add(60 * 24 * time.Hour)
	backup := now.Add(-3 * time.Hour)
	var svcs []health.Service
	for _, n := range []string{"proxy", "console", "application", "queue", "scheduler", "socket", "database", "cache"} {
		svcs = append(svcs, health.Service{Name: n, State: "running", Health: "healthy"})
	}
	return health.Report{Version: "v0.7.76", Services: svcs, DiskFreeBytes: 120 << 30, MemoryFreeGB: 9.5, CertExpires: &cert, LastBackup: &backup, LastBackupSecs: 240}
}

// Scenario maps actions to the fixtures they play. An action not listed answers ok at once.
type Scenario map[string]string

// DefaultScenario succeeds at everything.
func DefaultScenario() Scenario {
	return Scenario{
		"install.start": "install-ok", "install.retry": "install-ok",
		"upgrade.start": "upgrade-ok", "upgrade.rollback": "upgrade-rolled-back",
		"backup.run": "backup-ok", "restore.start": "restore-ok",
	}
}

// ParseScenario reads "action=fixture,action=fixture" onto the defaults.
func ParseScenario(pairs map[string]string) (Scenario, error) {
	s := DefaultScenario()
	all := Fixtures()
	for action, fixture := range pairs {
		if _, ok := all[fixture]; !ok {
			return nil, fmt.Errorf("no fixture %q", fixture)
		}
		s[action] = fixture
	}
	return s, nil
}

// Run connects to a gateway and plays the scenario's fixtures as commands arrive. It uses the real
// client, signing and spool, so the gateway can't tell it from a real agent.
func Run(ctx context.Context, c *agent.Client, spool *agent.Spool, sc Scenario, step time.Duration) error {
	if err := c.Report(ctx, "full", SampleReport()); err != nil {
		return err
	}
	fixtures := Fixtures()
	for ctx.Err() == nil {
		cmds, err := c.Poll(ctx, 25)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			time.Sleep(time.Second)
			continue
		}
		for _, cmd := range cmds {
			if name, ok := sc[cmd.Action]; ok {
				for _, e := range fixtures[name] {
					e.Time = time.Now().UTC()
					spool.Emit(e)
					if err := spool.Flush(ctx, c); err != nil {
						return err
					}
					select {
					case <-ctx.Done():
						return nil
					case <-time.After(step):
					}
				}
			}
			var result any = map[string]any{"simulated": true}
			if cmd.Action == "preflight.run" {
				result = preflight.Report{Checks: []preflight.Check{{ID: "os", Status: preflight.Pass, Message: "ubuntu 24.04"}, {ID: "memory", Status: preflight.Pass, Message: "16.0 GB of memory"}}}
			}
			ev := agent.Result(cmd.ID, result, nil)
			ev.Time = time.Now().UTC()
			spool.Emit(ev)
			if err := spool.Flush(ctx, c); err != nil {
				return err
			}
		}
		if err := c.Report(ctx, "heartbeat", nil); err != nil && ctx.Err() == nil {
			continue
		}
	}
	return nil
}

// Dump returns a fixture as JSON, for tests in the hosted app.
func Dump(name string) ([]byte, error) {
	f, ok := Fixtures()[name]
	if !ok {
		return nil, fmt.Errorf("no fixture %q", name)
	}
	return json.MarshalIndent(f, "", "  ")
}
