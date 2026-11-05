package journal

import (
	"context"
	"errors"
	"testing"

	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
)

func TestRetryCarriesOnFromTheFailedStep(t *testing.T) {
	home := t.TempDir()
	j, err := Create(home, "r1", "install", "", "v1", []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	fail := true
	acts := []Action{
		{ID: "a", Run: func(context.Context) error { ran = append(ran, "a"); return nil }},
		{ID: "b", Run: func(context.Context) error {
			ran = append(ran, "b")
			if fail {
				return failure.New(failure.PullFailed, "no")
			}
			return nil
		}},
		{ID: "c", Run: func(context.Context) error { ran = append(ran, "c"); return nil }},
	}
	s := events.New("r1")
	if err := j.RunSteps(context.Background(), s, acts); err == nil {
		t.Fatal("expected failure")
	}
	// As a restart would see it.
	j, err = Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := j.Step("b"); got.Status != Failed || got.FailCode != string(failure.PullFailed) {
		t.Fatalf("step b = %+v", got)
	}
	fail = false
	if err := j.RunSteps(context.Background(), s, acts); err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b", "b", "c"}
	if len(ran) != len(want) {
		t.Fatalf("ran %v", ran)
	}
	for i := range want {
		if ran[i] != want[i] {
			t.Fatalf("ran %v, want %v", ran, want)
		}
	}
}

func TestCreateRefusesWhileARunIsUnfinished(t *testing.T) {
	home := t.TempDir()
	if _, err := Create(home, "r1", "upgrade", "v1", "v2", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(home, "r2", "upgrade", "v1", "v2", []string{"a"}); err == nil {
		t.Fatal("second run started on top of the first")
	}
}

func TestLoadWithoutJournal(t *testing.T) {
	if _, err := Load(t.TempDir()); !errors.Is(err, ErrNone) {
		t.Fatalf("got %v", err)
	}
}
