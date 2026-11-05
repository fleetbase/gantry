package stack

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ReadyTimeout is how long a stack gets to come up. A small server, or one busy pulling images, can take
// minutes before its first health check passes.
const ReadyTimeout = 10 * time.Minute

// Up starts a version's stack and waits for it. compose up --wait isn't used because it gives up the moment a
// check reads unhealthy, which a slow start can do on the way to being fine. services narrows it down.
func (s *Stack) Up(ctx context.Context, version string, services ...string) error {
	args := append([]string{"up", "-d", "--remove-orphans"}, services...)
	if len(services) > 0 {
		args = append([]string{"up", "-d"}, services...)
	}
	if _, err := s.Compose(ctx, version, args...); err != nil {
		return err
	}
	return s.WaitReady(ctx, version, services...)
}

// WaitReady waits until the named services, or all of them, are running and passing their checks.
func (s *Stack) WaitReady(ctx context.Context, version string, services ...string) error {
	timeout := s.ReadyTimeout
	if timeout == 0 {
		timeout = ReadyTimeout
	}
	every := s.ReadyEvery
	if every == 0 {
		every = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var waitingOn []string
	for {
		res, err := s.Compose(ctx, version, "ps", "--all", "--format", "json")
		if err == nil {
			waitingOn = NotReady(res.Stdout, services)
			if waitingOn == nil {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("after %s, still waiting on: %s", timeout.Round(time.Second), strings.Join(waitingOn, ", "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// NotReady reads docker compose ps --format json, which prints one object per line, and returns what's not ready
// yet, or nil when everything is. Having no containers at all isn't ready.
func NotReady(ps string, only []string) []string {
	seen := 0
	var out []string
	want := map[string]bool{}
	for _, s := range only {
		want[s] = true
	}
	for _, line := range strings.Split(ps, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row struct{ Service, State, Health string }
		if json.Unmarshal([]byte(line), &row) != nil || row.Service == "" {
			continue
		}
		if len(want) > 0 && !want[row.Service] {
			continue
		}
		seen++
		switch {
		case row.State != "running":
			out = append(out, row.Service+" ("+row.State+")")
		case row.Health != "" && row.Health != "healthy":
			out = append(out, row.Service+" ("+row.Health+")")
		}
	}
	if seen == 0 {
		return []string{"containers to appear"}
	}
	sort.Strings(out)
	return out
}
