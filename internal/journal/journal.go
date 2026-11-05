// Package journal records a run on disk after every step, so a retry or a restart carries on from
// where it stopped instead of starting over.
package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/sys"
)

// Status of a run or a step.
type Status string

const (
	Pending   Status = "pending"
	Running   Status = "running"
	Done      Status = "done"
	Failed    Status = "failed"
	Attention Status = "needs_attention"
)

// Step is one recorded step.
type Step struct {
	ID        string     `json:"id"`
	Status    Status     `json:"status"`
	Started   *time.Time `json:"started,omitempty"`
	Finished  *time.Time `json:"finished,omitempty"`
	FailCode  string     `json:"fail_code,omitempty"`
	FailError string     `json:"fail_error,omitempty"`
}

// Journal is state/journal.json.
type Journal struct {
	Run     string            `json:"run"`
	Kind    string            `json:"kind"` // install, upgrade, rollback, restore
	Status  Status            `json:"status"`
	From    string            `json:"from,omitempty"`
	To      string            `json:"to,omitempty"`
	Steps   []*Step           `json:"steps"`
	Values  map[string]string `json:"values,omitempty"`
	Started time.Time         `json:"started"`
	Updated time.Time         `json:"updated"`

	path string
}

// Path is where the current journal lives.
func Path(home string) string { return filepath.Join(home, "state", "journal.json") }

// ErrNone means no run has a journal.
var ErrNone = errors.New("no journal")

// Load reads the current journal.
func Load(home string) (*Journal, error) {
	b, err := os.ReadFile(Path(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNone
	}
	if err != nil {
		return nil, err
	}
	var j Journal
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}
	j.path = Path(home)
	return &j, nil
}

// Create starts a journal, keeping any finished one in state/history.
func Create(home, run, kind, from, to string, steps []string) (*Journal, error) {
	if old, err := Load(home); err == nil {
		if old.Status == Running || old.Status == Attention {
			return nil, fmt.Errorf("%s %s isn't finished (%s)", old.Kind, old.Run, old.Status)
		}
		if err := old.Archive(home); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, ErrNone) {
		return nil, err
	}
	now := time.Now().UTC()
	j := &Journal{Run: run, Kind: kind, From: from, To: to, Status: Running, Started: now, Values: map[string]string{}, path: Path(home)}
	for _, id := range steps {
		j.Steps = append(j.Steps, &Step{ID: id, Status: Pending})
	}
	return j, j.Save()
}

// Save writes the journal atomically.
func (j *Journal) Save() error {
	j.Updated = time.Now().UTC()
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return sys.WriteFile(j.path, b, 0o644)
}

// Archive moves a finished journal into state/history.
func (j *Journal) Archive(home string) error {
	dir := filepath.Join(home, "state", "history")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Rename(j.path, filepath.Join(dir, j.Run+".json"))
}

// Step returns a step by ID.
func (j *Journal) Step(id string) *Step {
	for _, s := range j.Steps {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// Append adds steps to the end, for a branch decided mid-run such as a rollback.
func (j *Journal) Append(ids ...string) {
	for _, id := range ids {
		if j.Step(id) == nil {
			j.Steps = append(j.Steps, &Step{ID: id, Status: Pending})
		}
	}
}

// Func is the work of one step. It must be safe to run again after a crash.
type Func func(ctx context.Context) error

// Action is a step's wording and work.
type Action struct {
	ID      string
	Message string
	Run     Func
}

// RunSteps runs the steps in order, skipping those already done. It stops at the first failure,
// leaving the journal so that running it again retries from that step.
func (j *Journal) RunSteps(ctx context.Context, s *events.Stream, actions []Action) error {
	for _, a := range actions {
		st := j.Step(a.ID)
		if st == nil {
			return fmt.Errorf("journal has no step %q", a.ID)
		}
		if st.Status == Done {
			s.Emit(events.Event{Kind: events.StepSkip, Step: a.ID})
			continue
		}
		now := time.Now().UTC()
		st.Status, st.Started, st.FailCode, st.FailError = Running, &now, "", ""
		if err := j.Save(); err != nil {
			return err
		}
		s.Emit(events.Event{Kind: events.StepStart, Step: a.ID, Message: a.Message})
		if err := a.Run(ctx); err != nil {
			done := time.Now().UTC()
			st.Status, st.Finished, st.FailError = Failed, &done, err.Error()
			st.FailCode = string(failureCode(err))
			if serr := j.Save(); serr != nil {
				return errors.Join(err, serr)
			}
			s.Failed(events.StepFailed, a.ID, err)
			return err
		}
		done := time.Now().UTC()
		st.Status, st.Finished = Done, &done
		if err := j.Save(); err != nil {
			return err
		}
		s.Emit(events.Event{Kind: events.StepDone, Step: a.ID})
	}
	return nil
}
