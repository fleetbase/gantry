package simulate

import (
	"strings"
	"testing"

	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
)

func TestEveryFixtureEnds(t *testing.T) {
	for name, evs := range Fixtures() {
		last := evs[len(evs)-1]
		if last.Kind != events.RunDone && last.Kind != events.RunFailed {
			t.Errorf("%s ends with %s", name, last.Kind)
		}
	}
}

func TestFailureFixturesCoverBothOwners(t *testing.T) {
	f := Fixtures()
	if last := f["install-fail-yours"]; last[len(last)-1].Owner != failure.Yours {
		t.Fatal("yours")
	}
	if last := f["install-fail-ours"]; last[len(last)-1].Owner != failure.Ours {
		t.Fatal("ours")
	}
}

func TestRolledBackFixtureFollowsTheJournal(t *testing.T) {
	var steps []string
	for _, e := range Fixtures()["upgrade-rolled-back"] {
		if e.Kind == events.StepStart {
			steps = append(steps, e.Step)
		}
	}
	if got := strings.Join(steps, ","); got != "check,pull,maintenance_on,backup,swap,migrate,rollback_images,restore_db,verify_rollback,reopen_rollback" {
		t.Fatal(got)
	}
}
