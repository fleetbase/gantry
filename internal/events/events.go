// Package events is the one stream of what the engine is doing. The terminal, --json and the
// agent all read it, so the web app and the terminal can't disagree.
package events

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/fleetbase/gantry/internal/failure"
)

// Kind is the type of an event.
type Kind string

const (
	RunStart      Kind = "run.start"
	RunDone       Kind = "run.done"
	RunFailed     Kind = "run.failed"
	StepStart     Kind = "step.start"
	StepDone      Kind = "step.done"
	StepFailed    Kind = "step.failed"
	StepSkip      Kind = "step.skipped"
	Progress      Kind = "progress"
	Log           Kind = "log"
	CommandResult Kind = "command.result"
)

// Event is one thing that happened. It never holds a secret: nothing derived from secrets/ or
// from a command's environment is ever put in one.
type Event struct {
	Seq     int64          `json:"seq"`
	Time    time.Time      `json:"time"`
	Run     string         `json:"run,omitempty"`
	Kind    Kind           `json:"kind"`
	Step    string         `json:"step,omitempty"`
	Message string         `json:"message,omitempty"`
	Code    failure.Code   `json:"code,omitempty"`
	Owner   failure.Owner  `json:"owner,omitempty"`
	Fix     string         `json:"fix,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

// Sink receives events.
type Sink interface{ Emit(Event) }

// Stream numbers events and passes them to its sinks.
type Stream struct {
	mu    sync.Mutex
	seq   int64
	run   string
	sinks []Sink
	now   func() time.Time
}

// New makes a stream for a run.
func New(run string, sinks ...Sink) *Stream {
	return &Stream{run: run, sinks: sinks, now: func() time.Time { return time.Now().UTC() }}
}

// SetRun names the run that later events belong to.
func (s *Stream) SetRun(run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = run
}

// Add attaches another sink.
func (s *Stream) Add(sink Sink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sinks = append(s.sinks, sink)
}

// Emit numbers and sends an event.
func (s *Stream) Emit(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	e.Seq = s.seq
	e.Time = s.now()
	e.Run = s.run
	for _, sink := range s.sinks {
		sink.Emit(e)
	}
}

// Logf records a line of progress for the technical log.
func (s *Stream) Logf(step, format string, args ...any) {
	s.Emit(Event{Kind: Log, Step: step, Message: fmt.Sprintf(format, args...)})
}

// Failed reports a step or run failure with its code, owner and fix.
func (s *Stream) Failed(kind Kind, step string, err error) { s.FailedWith(kind, step, err, nil) }

// FailedWith is Failed with extra data, such as a run's final status.
func (s *Stream) FailedWith(kind Kind, step string, err error, data map[string]any) {
	code := failure.CodeOf(err)
	e := Event{Kind: kind, Step: step, Code: code, Owner: failure.OwnerOf(code), Message: err.Error(), Data: data}
	var fe *failure.Error
	if asFailure(err, &fe) {
		e.Message = fe.Msg
		e.Fix = fe.Fix
	}
	s.Emit(e)
}

// JSONLines writes one JSON object per event: the --json output.
type JSONLines struct {
	mu  sync.Mutex
	enc *json.Encoder
}

// NewJSONLines makes a --json sink.
func NewJSONLines(w io.Writer) *JSONLines { return &JSONLines{enc: json.NewEncoder(w)} }

// Emit writes the event.
func (j *JSONLines) Emit(e Event) {
	j.mu.Lock()
	defer j.mu.Unlock()
	_ = j.enc.Encode(e)
}

// Human writes for someone watching a terminal.
type Human struct{ W io.Writer }

// Emit writes the event.
func (h Human) Emit(e Event) {
	ts := e.Time.Local().Format("15:04:05")
	switch e.Kind {
	case StepStart:
		fmt.Fprintf(h.W, "%s %-10s %s\n", ts, e.Step, e.Message)
	case StepDone:
		fmt.Fprintf(h.W, "%s %-10s done\n", ts, e.Step)
	case StepSkip:
		fmt.Fprintf(h.W, "%s %-10s already done\n", ts, e.Step)
	case StepFailed, RunFailed:
		fmt.Fprintf(h.W, "%s %-10s FAILED [%s, %s to fix]: %s\n", ts, e.Step, e.Code, e.Owner, e.Message)
		if e.Fix != "" {
			fmt.Fprintf(h.W, "%s %-10s fix: %s\n", ts, "", e.Fix)
		}
	case RunDone:
		fmt.Fprintf(h.W, "%s %-10s %s\n", ts, "done", e.Message)
	default:
		fmt.Fprintf(h.W, "%s %-10s %s\n", ts, e.Step, e.Message)
	}
}

// Func adapts a function to a Sink.
type Func func(Event)

// Emit calls the function.
func (f Func) Emit(e Event) { f(e) }
