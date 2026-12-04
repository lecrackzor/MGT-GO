package app

import (
	"os"
	"strings"
	"testing"
)

// M3: below the disk floor recovery is held, the hold is recorded durably, and
// it resumes on its own when the floor is cleared. The probe is driven down and
// back up here so the behaviour is tested without a real full volume.
func TestRecoveryGatePausesBelowFloorAndResumes(t *testing.T) {
	dir := t.TempDir()
	freeGB := 10.0
	gate := newRecoveryGate()
	gate.diskFn = func(string, int) (bool, float64, int, error) {
		return freeGB >= 20, freeGB, 20, nil
	}
	marker := recoveryPausePath(dir)

	ok, resumed, justPaused, err := gate.Check(dir, 20)
	if err != nil {
		t.Fatal(err)
	}
	if ok || resumed || !justPaused {
		t.Fatalf("first check: ok=%v resumed=%v justPaused=%v, want a fresh pause", ok, resumed, justPaused)
	}
	info := gate.Status()
	if !info.Paused {
		t.Fatal("gate did not record the pause")
	}
	if !strings.Contains(info.Reason, "floor is 20 GB") {
		t.Fatalf("pause reason = %q, want the floor named", info.Reason)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("pause marker not written durably: %v", err)
	}

	// Still held: no duplicate transition.
	ok, resumed, justPaused, _ = gate.Check(dir, 20)
	if ok || resumed || justPaused {
		t.Fatalf("second low check: ok=%v resumed=%v justPaused=%v, want the existing pause", ok, resumed, justPaused)
	}

	// Space returns: recovery resumes and the durable record is cleared.
	freeGB = 25
	ok, resumed, justPaused, _ = gate.Check(dir, 20)
	if !ok || !resumed || justPaused {
		t.Fatalf("resume check: ok=%v resumed=%v justPaused=%v, want a resume", ok, resumed, justPaused)
	}
	if gate.Status().Paused {
		t.Fatal("gate still paused after space returned")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("pause marker still present after resume: %v", err)
	}
}

// The loop must keep running while paused and run the catch-up again on
// resume, so a session missed during the hold is recovered.
func TestRecoveryControllerRunsCatchUpAgainAfterPause(t *testing.T) {
	dir := t.TempDir()
	freeGB := 5.0
	c := newRecoveryController()
	c.gate.diskFn = func(string, int) (bool, float64, int, error) {
		return freeGB >= 20, freeGB, 20, nil
	}

	p, _ := c.plan(dir, 20)
	if !p.Paused || p.RunCatchUp || p.RunPasses {
		t.Fatalf("low disk plan = %+v, want paused with no work", p)
	}

	freeGB = 30
	p, _ = c.plan(dir, 20)
	if p.Paused || !p.RunCatchUp || !p.RunPasses {
		t.Fatalf("resume plan = %+v, want catch-up and passes", p)
	}

	p, _ = c.plan(dir, 20)
	if p.Paused || p.RunCatchUp || !p.RunPasses {
		t.Fatalf("steady plan = %+v, want passes without a second catch-up", p)
	}

	// A later dip pauses again, and the next resume catches up again.
	freeGB = 4
	p, _ = c.plan(dir, 20)
	if !p.Paused {
		t.Fatalf("second low plan = %+v, want paused", p)
	}
	freeGB = 30
	p, _ = c.plan(dir, 20)
	if !p.RunCatchUp {
		t.Fatalf("second resume plan = %+v, want catch-up", p)
	}
}
