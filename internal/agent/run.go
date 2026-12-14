package agent

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/engine"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/sys"
)

// Timing, as the protocol says.
const (
	longPoll      = 25
	heartbeat     = 30 * time.Second
	fullReport    = 5 * time.Minute
	maxBackoff    = 2 * time.Minute
	flushInterval = 2 * time.Second
)

// Options for the run loop.
type Options struct {
	Home   string
	Events *events.Stream // already has the spool as a sink
	Spool  *Spool
	Logger *log.Logger
}

// Run stays connected until ctx ends or the agent is disconnected.
func Run(ctx context.Context, o Options) error {
	id, key, err := LoadIdentity(o.Home)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := &Client{Gateway: id.Gateway, ID: id.ID, Key: key, HTTP: &http.Client{Timeout: longPoll*time.Second + 30*time.Second}}
	eng := engine.New(o.Home, o.Events)
	eng.Client = http.DefaultClient
	h := &Handler{Engine: eng, Client: client, Home: o.Home, Stop: cancel, Logf: o.Logger.Printf}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); flushLoop(ctx, o, client) }()
	go func() { defer wg.Done(); reportLoop(ctx, o, client, eng) }()

	backoff := time.Second
	for ctx.Err() == nil {
		cmds, err := client.Poll(ctx, longPoll)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				break
			}
			var se *StatusError
			// 401 and 403 mean we've been disconnected on the other side. Keep trying slowly, because
			// it can be undone there, and Fleetbase doesn't depend on any of this.
			if errors.As(err, &se) && (se.Code == 401 || se.Code == 403) {
				backoff = maxBackoff
			}
			o.Logger.Printf("poll: %v", err)
			sleep(ctx, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = time.Second
		for _, cmd := range cmds {
			// Commands run one at a time in the background, so a long upgrade doesn't stop heartbeats
			// or the poll loop noticing a new command.
			go func(cmd Command) {
				result, then, err := h.Exec(ctx, cmd)
				if errors.Is(err, ErrDuplicate) {
					return
				}
				o.Spool.Emit(eventWithTime(Result(cmd.ID, result, err)))
				if then != nil {
					leave(o, client, eng, then, cancel)
				}
			}(cmd)
		}
	}
	wg.Wait()
	return nil
}

// leave ends the agent after an uninstall: it sends the result while it still can, lets the uninstall finish, and
// stops. Under systemd it stops its own unit, because simply exiting would have systemd start it again.
func leave(o Options, c *Client, eng *engine.Engine, then func(), cancel context.CancelFunc) {
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if err := o.Spool.Flush(ctx, c); err != nil {
		o.Logger.Printf("events: %v", err)
	}
	then()
	if os.Getenv("INVOCATION_ID") != "" {
		if _, err := eng.Run.Run(ctx, sys.Cmd{Name: "systemctl", Args: []string{"--no-block", "stop", "gantry-agent.service"}}); err != nil {
			o.Logger.Printf("stop: %v", err)
		}
	}
	cancel()
}

func eventWithTime(e events.Event) events.Event {
	e.Time = time.Now().UTC()
	return e
}

func flushLoop(ctx context.Context, o Options, c *Client) {
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			// One more try with a fresh context, so the last events aren't left waiting.
			last, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = o.Spool.Flush(last, c)
			return
		case <-t.C:
			if err := o.Spool.Flush(ctx, c); err != nil && !errors.Is(err, context.Canceled) {
				o.Logger.Printf("events: %v", err)
			}
		}
	}
}

func reportLoop(ctx context.Context, o Options, c *Client, eng *engine.Engine) {
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	full := time.NewTicker(fullReport)
	defer full.Stop()
	send := func(kind string) {
		var body any
		if kind == "full" {
			if _, err := config.Load(o.Home); err != nil {
				return
			}
			r, err := eng.Status(ctx)
			if err != nil {
				o.Logger.Printf("report: %v", err)
				return
			}
			body = r
		}
		if err := c.Report(ctx, kind, body); err != nil && !errors.Is(err, context.Canceled) {
			o.Logger.Printf("report: %v", err)
		}
	}
	send("full")
	for {
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			send("heartbeat")
		case <-full.C:
			send("full")
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
