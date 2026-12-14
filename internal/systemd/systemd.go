// Package systemd writes the units that keep things running without us: the agent, resuming a run
// after a restart, and the backup timer.
package systemd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/sys"
)

// UnitDir is where units go.
var UnitDir = "/etc/systemd/system"

// Available says whether this machine runs systemd.
func Available() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

// OnCalendar turns F06's answer into a timer schedule, in the server's local time.
func OnCalendar(b config.Backups) string {
	switch b.Every {
	case "6h":
		return "*-*-* 00/6:00:00"
	case "168h":
		return "Sun *-*-* " + b.At + ":00"
	default:
		return "*-*-* " + b.At + ":00"
	}
}

// Units returns each unit file's name and contents.
func Units(bin, home string, c config.Config) map[string]string {
	return map[string]string{
		"gantry-agent.service": fmt.Sprintf(`[Unit]
Description=Gantry agent: outbound connection to the hosted app
After=network-online.target docker.service
Wants=network-online.target

[Service]
ExecStart=%s agent run --home %s
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
`, bin, home),
		"gantry-resume.service": fmt.Sprintf(`[Unit]
Description=Gantry: carry on an upgrade or install interrupted by a restart
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=%s resume --home %s
RemainAfterExit=no

[Install]
WantedBy=multi-user.target
`, bin, home),
		"gantry-backup.service": fmt.Sprintf(`[Unit]
Description=Gantry: scheduled backup
After=docker.service

[Service]
Type=oneshot
ExecStart=%s backup run --home %s
`, bin, home),
		"gantry-backup.timer": fmt.Sprintf(`[Unit]
Description=Gantry: backup schedule

[Timer]
OnCalendar=%s
Persistent=true
RandomizedDelaySec=300

[Install]
WantedBy=timers.target
`, OnCalendar(c.Backups)),
	}
}

// Install writes the units and turns on resume and the backup timer. The agent only starts once
// it's enrolled.
func Install(ctx context.Context, run sys.Runner, bin, home string, c config.Config) error {
	for name, body := range Units(bin, home, c) {
		if err := sys.WriteFile(filepath.Join(UnitDir, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "gantry-resume.service"},
		{"enable", "--now", "gantry-backup.timer"},
	} {
		if _, err := run.Run(ctx, sys.Cmd{Name: "systemctl", Args: args}); err != nil {
			return err
		}
	}
	return nil
}

// EnableAgent starts the agent once it's enrolled.
func EnableAgent(ctx context.Context, run sys.Runner) error {
	_, err := run.Run(ctx, sys.Cmd{Name: "systemctl", Args: []string{"enable", "--now", "gantry-agent.service"}})
	return err
}

// DisableAgent stops the agent.
func DisableAgent(ctx context.Context, run sys.Runner) error {
	_, err := run.Run(ctx, sys.Cmd{Name: "systemctl", Args: []string{"disable", "--now", "gantry-agent.service"}})
	return err
}

// unitNames are every unit Install writes.
var unitNames = []string{"gantry-agent.service", "gantry-resume.service", "gantry-backup.service", "gantry-backup.timer"}

// RemoveUnits turns off and deletes the units, for leaving Gantry. It doesn't stop the agent, because the agent may be
// the one running this and still has a result to send: whoever calls this stops it last. Units already gone are
// skipped, so running it again is safe.
func RemoveUnits(ctx context.Context, run sys.Runner) error {
	var present []string
	for _, name := range unitNames {
		if _, err := os.Stat(filepath.Join(UnitDir, name)); err == nil {
			present = append(present, name)
		}
	}
	if len(present) == 0 {
		return nil
	}
	if _, err := run.Run(ctx, sys.Cmd{Name: "systemctl", Args: append([]string{"disable"}, present...)}); err != nil {
		return err
	}
	for _, name := range present {
		if name == "gantry-backup.timer" {
			if _, err := run.Run(ctx, sys.Cmd{Name: "systemctl", Args: []string{"stop", name}}); err != nil {
				return err
			}
		}
	}
	for _, name := range present {
		if err := os.Remove(filepath.Join(UnitDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	_, err := run.Run(ctx, sys.Cmd{Name: "systemctl", Args: []string{"daemon-reload"}})
	return err
}
