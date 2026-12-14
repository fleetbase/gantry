package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/engine"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/install"
	"github.com/fleetbase/gantry/internal/probe"
	"github.com/fleetbase/gantry/internal/stack"
)

// Actions is the whole list. Anything else is refused, and no action takes a command string, a path
// to run or a script: the network can choose among these and nothing more.
var Actions = []string{
	"preflight.run",
	"test.database", "test.storage", "test.smtp", "check.dns",
	"config.apply", "install.start", "install.retry",
	"upgrade.check", "upgrade.start", "upgrade.rollback",
	"backup.run", "backup.list", "restore.start",
	"support.collect", "support.send",
	"agent.rotate", "agent.disconnect", "engine.update",
	"fleetbase.uninstall",
}

// Handler runs commands. Work that changes the server runs one at a time.
type Handler struct {
	Engine *engine.Engine
	Client *Client
	Home   string
	Stop   func() // called when the agent should exit, after disconnecting
	Logf   func(format string, args ...any)

	mu     sync.Mutex
	seenMu sync.Mutex
	seen   map[string]bool
}

// changesThisServer are the actions gantry automation off refuses. Anything that changes data, settings or versions
// needs the customer's say on the server itself. Reading, testing and disconnecting still work, as does finishing the
// install they started from the web app.
var changesThisServer = map[string]bool{
	"config.apply": true, "upgrade.start": true, "upgrade.rollback": true,
	"restore.start": true, "support.send": true, "engine.update": true,
	"fleetbase.uninstall": true,
}

// ErrDuplicate means this command already ran, or is running.
var ErrDuplicate = errors.New("already handled")

// ErrUnknownAction means a command isn't on the list.
var ErrUnknownAction = errors.New("that action isn't on the list")

// Handle runs one command and returns its result. A command ID seen before does nothing, so a retry from the gateway
// can't run an upgrade twice. Work runs one command at a time.
func (h *Handler) Handle(ctx context.Context, cmd Command) (any, error) {
	result, _, err := h.Exec(ctx, cmd)
	return result, err
}

// Exec is Handle, also returning what must happen once the result has been delivered, or nil. Only an uninstall has
// one: the last of the server folder goes once the hosted app has heard it worked, and then the agent stops for good.
func (h *Handler) Exec(ctx context.Context, cmd Command) (any, func(), error) {
	h.seenMu.Lock()
	if h.seen == nil {
		h.seen = map[string]bool{}
	}
	if h.seen[cmd.ID] {
		h.seenMu.Unlock()
		return nil, nil, ErrDuplicate
	}
	h.seen[cmd.ID] = true
	h.seenMu.Unlock()

	h.mu.Lock()
	defer h.mu.Unlock()
	if changesThisServer[cmd.Action] {
		if c, err := config.Load(h.Home); err == nil && !c.Agent.Automation {
			return nil, nil, failure.New(failure.AutomationOff, "changes from the hosted app are turned off on this server").WithFix("Run: gantry automation on")
		}
	}
	if cmd.Action == "fleetbase.uninstall" {
		return h.uninstall(ctx, cmd)
	}
	result, err := h.dispatch(ctx, cmd)
	return result, nil, err
}

// uninstall stops Fleetbase and removes what Gantry set up. Its result goes out before the agent stops.
func (h *Handler) uninstall(ctx context.Context, cmd Command) (any, func(), error) {
	p, err := param[struct {
		RemoveData bool `json:"removeData"`
	}](cmd.Params)
	if err != nil {
		return nil, nil, err
	}
	res, finish, err := h.Engine.Uninstall(ctx, engine.UninstallOptions{
		RemoveData: p.RemoveData,
		Forget:     func() error { return Disconnect(h.Home) },
	})
	if err != nil {
		return nil, nil, err
	}
	return res, func() {
		if err := finish(); err != nil && h.Logf != nil {
			h.Logf("uninstall: %v", err)
		}
	}, nil
}

func param[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, failure.Wrap(failure.ActionRefused, "the command's parameters aren't valid", err)
	}
	return v, nil
}

func (h *Handler) dispatch(ctx context.Context, cmd Command) (any, error) {
	e := h.Engine
	switch cmd.Action {
	case "preflight.run":
		return e.Preflight(ctx), nil

	case "test.database":
		p, err := param[struct {
			Database config.Database `json:"database"`
			Sealed   string          `json:"sealed"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		vals, err := h.open(p.Sealed)
		if err != nil {
			return nil, err
		}
		return probe.Database(ctx, p.Database, vals["database_password"])

	case "test.storage":
		p, err := param[struct {
			Storage config.Storage `json:"storage"`
			Sealed  string         `json:"sealed"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		vals, err := h.open(p.Sealed)
		if err != nil {
			return nil, err
		}
		return nil, probe.Storage(ctx, probe.S3Config{Bucket: p.Storage.Bucket, Region: p.Storage.Region, Endpoint: p.Storage.Endpoint, AccessKey: vals["storage_access_key"], SecretKey: vals["storage_secret_key"]})

	case "test.smtp":
		p, err := param[struct {
			Email  config.Email `json:"email"`
			Sealed string       `json:"sealed"`
			To     string       `json:"to"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		vals, err := h.open(p.Sealed)
		if err != nil {
			return nil, err
		}
		return nil, probe.SMTP(ctx, p.Email, vals["email_password"], p.To)

	case "check.dns":
		p, err := param[struct {
			Names     []string `json:"names"`
			ServerIPs []string `json:"server_ips"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		for _, n := range p.Names {
			if err := probe.DNS(ctx, n, p.ServerIPs); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case "config.apply":
		p, err := param[struct {
			Config config.Config `json:"config"`
			Sealed string        `json:"sealed"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		return nil, e.ApplyConfig(ctx, p.Config, p.Sealed)

	case "install.start":
		p, err := param[struct {
			Config  config.Config `json:"config"`
			Sealed  string        `json:"sealed"`
			Version string        `json:"version"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		// The server decides this one, not whoever sends the settings. It starts on, and gantry automation off ends it.
		p.Config.Agent = config.Agent{Automation: true}
		_, err = e.Install(ctx, install.Options{Config: p.Config, Sealed: p.Sealed, Version: p.Version})
		return nil, err

	case "install.retry":
		_, err := e.RetryInstall(ctx)
		return nil, err

	case "upgrade.check":
		p, err := param[upgradeParams](cmd.Params)
		if err != nil {
			return nil, err
		}
		src, err := e.VerifiedRelease([]byte(p.Manifest), []byte(p.Signature))
		if err != nil {
			return nil, err
		}
		return e.CheckUpgrade(ctx, src, p.Acks)

	case "upgrade.start":
		p, err := param[upgradeParams](cmd.Params)
		if err != nil {
			return nil, err
		}
		src, err := e.VerifiedRelease([]byte(p.Manifest), []byte(p.Signature))
		if err != nil {
			return nil, err
		}
		c, err := config.Load(h.Home)
		if err != nil {
			return nil, err
		}
		if p.Automatic {
			if err := e.AutomaticUpgrade(c, src); err != nil {
				return nil, err
			}
		}
		return nil, e.Upgrade(ctx, src, p.Acks)

	case "upgrade.rollback":
		p, err := param[confirmParams](cmd.Params)
		if err != nil {
			return nil, err
		}
		return nil, e.Rollback(ctx, p.Confirmation)

	case "backup.run":
		return e.Backup(ctx, "manual")

	case "backup.list":
		return e.Backups(ctx)

	case "restore.start":
		p, err := param[struct {
			BackupID     string `json:"backup_id"`
			Confirmation string `json:"confirmation"`
		}](cmd.Params)
		if err != nil {
			return nil, err
		}
		return nil, e.Restore(ctx, p.BackupID, p.Confirmation)

	case "support.collect":
		items, err := e.Support(ctx)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(items))
		for _, it := range items {
			names = append(names, it.Name)
		}
		return map[string]any{"files": names}, nil

	case "support.send":
		p, err := param[confirmParams](cmd.Params)
		if err != nil {
			return nil, err
		}
		c, err := config.Load(h.Home)
		if err != nil {
			return nil, err
		}
		if err := e.Confirm(c, p.Confirmation); err != nil {
			return nil, err
		}
		items, err := e.Support(ctx)
		if err != nil {
			return nil, err
		}
		return nil, h.Client.SendSupport(ctx, items)

	case "agent.rotate":
		return nil, Rotate(ctx, h.Home, h.Client)

	case "agent.disconnect":
		if err := Disconnect(h.Home); err != nil {
			return nil, err
		}
		if h.Stop != nil {
			h.Stop()
		}
		return nil, nil

	case "engine.update":
		return nil, e.SelfUpdate(ctx)

	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownAction, cmd.Action)
	}
}

type upgradeParams struct {
	Manifest  string   `json:"manifest"`
	Signature string   `json:"signature"`
	Acks      []string `json:"acks"`
	Automatic bool     `json:"automatic"`
}

type confirmParams struct {
	Confirmation string `json:"confirmation"`
}

// open reads a sealed blob for a test, without saving it: a test of settings someone hasn't saved
// yet shouldn't change what's on the server.
func (h *Handler) open(sealed string) (stack.Secrets, error) {
	if sealed == "" {
		return stack.Secrets{}, nil
	}
	s := &stack.Stack{Home: h.Home}
	return s.OpenSealed(sealed)
}

// Result turns a command's outcome into its event.
func Result(id string, result any, err error) events.Event {
	if err != nil {
		code := failure.CodeOf(err)
		ev := events.Event{Kind: events.CommandResult, Code: code, Owner: failure.OwnerOf(code), Message: err.Error(), Data: map[string]any{"command_id": id, "ok": false}}
		var fe *failure.Error
		if errors.As(err, &fe) {
			ev.Message, ev.Fix = fe.Msg, fe.Fix
		}
		return ev
	}
	return events.Event{Kind: events.CommandResult, Data: map[string]any{"command_id": id, "ok": true, "result": result}}
}
