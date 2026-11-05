// Package health builds the report: exactly what F07 lists and nothing more.
package health

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
	"github.com/fleetbase/gantry/internal/verify"
)

// Service is one row of M03.
type Service struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Health string `json:"health,omitempty"`
}

// Report is what the agent sends and what gantry status shows. The test in this package fails if a
// field is added, because F07 tells customers exactly what's sent.
type Report struct {
	Version        string     `json:"version"`
	Services       []Service  `json:"services"`
	DiskFreeBytes  uint64     `json:"disk_free_bytes"`
	MemoryFreeGB   float64    `json:"memory_free_gb"`
	CertExpires    *time.Time `json:"cert_expires,omitempty"`
	LastBackup     *time.Time `json:"last_backup,omitempty"`
	LastBackupSecs int        `json:"last_backup_seconds,omitempty"`
	Maintenance    bool       `json:"maintenance"`
	Run            string     `json:"run,omitempty"`
	RunStatus      string     `json:"run_status,omitempty"`
}

// Healthy says whether every service is up and passing its check.
func (r Report) Healthy() bool {
	if len(r.Services) == 0 {
		return false
	}
	for _, s := range r.Services {
		if s.State != "running" || (s.Health != "" && s.Health != "healthy") {
			return false
		}
	}
	return true
}

// ParseServices reads docker compose ps --format json, which prints one object per line.
func ParseServices(out string) []Service {
	var services []Service
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row struct{ Service, State, Health string }
		if json.Unmarshal([]byte(line), &row) == nil && row.Service != "" {
			services = append(services, Service{Name: row.Service, State: row.State, Health: row.Health})
		}
	}
	return services
}

// Collect reads the server.
func Collect(ctx context.Context, s *stack.Stack, c config.Config, m *backup.Manager) Report {
	r := Report{Version: s.CurrentVersion(), Maintenance: s.InMaintenance()}
	if r.Version != "" {
		if res, err := s.Compose(ctx, r.Version, "ps", "--all", "--format", "json"); err == nil {
			r.Services = ParseServices(res.Stdout)
		}
	}
	if free, err := sys.FreeBytes(s.Home); err == nil {
		r.DiskFreeBytes = free
	}
	r.MemoryFreeGB = sys.MemoryAvailableGB()
	if exp, err := verify.CertificateExpiry(ctx, c); err == nil {
		r.CertExpires = &exp
	}
	if m != nil {
		if all, err := m.List(ctx); err == nil && len(all) > 0 {
			r.LastBackup = &all[0].Created
			r.LastBackupSecs = all[0].Seconds
		}
	}
	if j, err := journal.Load(s.Home); err == nil {
		r.Run, r.RunStatus = j.Run, string(j.Status)
	}
	return r
}
