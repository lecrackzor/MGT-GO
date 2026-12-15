package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"market-terminal/internal/database"
)

// recoveryPauseFile is written beside the day folders when the free-space floor
// holds recovery. It outlives the process: a restart with space still low reads
// it and stays paused, and a restart once space is back clears it and resumes.
const recoveryPauseFile = "recovery-paused.json"

// RecoveryPauseInfo is the durable record of a held recovery pass. It is served
// to the UI (via BackfillStatus) so the pause is visible, not just logged.
type RecoveryPauseInfo struct {
	Paused bool      `json:"paused"`
	Reason string    `json:"pause_reason,omitempty"`
	FreeGB float64   `json:"free_gb,omitempty"`
	MinGB  int       `json:"min_gb,omitempty"`
	Since  time.Time `json:"paused_since,omitempty"`
}

// recoveryGate decides whether recovery may run. It never deletes data: a full
// disk is a reason to hold recovery, not to prune. The disk probe is a field so
// a test can drive the free-space floor down and back up without a real volume.
type recoveryGate struct {
	mu     sync.Mutex
	info   RecoveryPauseInfo
	diskFn func(dataDir string, minGB int) (ok bool, freeGB float64, floorGB int, err error)
}

func newRecoveryGate() *recoveryGate {
	return &recoveryGate{diskFn: database.DiskWatermarkStatus}
}

func recoveryPausePath(dataDir string) string {
	return filepath.Join(database.DataRoot(dataDir), recoveryPauseFile)
}

// restore loads a pause marker left by a previous run. The next Check still
// re-probes the disk, so this only carries the reason forward until then.
func (g *recoveryGate) restore(dataDir string) {
	raw, err := os.ReadFile(recoveryPausePath(dataDir))
	if err != nil {
		return
	}
	var info RecoveryPauseInfo
	if json.Unmarshal(raw, &info) != nil || !info.Paused {
		return
	}
	g.mu.Lock()
	g.info = info
	g.mu.Unlock()
}

// Check probes the floor and updates the pause state. ok is whether recovery
// may run now; resumed is true on the transition from paused to ok;
// justPaused is true on the transition into the pause. A probe error never
// leaves a previously paused gate unpaused, and never blocks a fresh start.
func (g *recoveryGate) Check(dataDir string, minGB int) (ok, resumed, justPaused bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	freeGB, floorGB, probeErr := 0.0, 0, error(nil)
	ok = true
	if minGB > 0 {
		ok, freeGB, floorGB, probeErr = g.diskFn(dataDir, minGB)
	}
	if probeErr != nil {
		return !g.info.Paused, false, false, probeErr
	}

	wasPaused := g.info.Paused
	if ok {
		if wasPaused {
			g.info = RecoveryPauseInfo{}
			g.removeMarker(dataDir)
			return true, true, false, nil
		}
		return true, false, false, nil
	}

	reason := fmt.Sprintf("only %.1f GB free, floor is %d GB", freeGB, floorGB)
	if !wasPaused {
		g.info = RecoveryPauseInfo{
			Paused: true,
			Reason: reason,
			FreeGB: freeGB,
			MinGB:  floorGB,
			Since:  time.Now(),
		}
		g.writeMarker(dataDir)
		return false, false, true, nil
	}
	// Still held: keep the original "since", refresh the readings.
	g.info.Reason = reason
	g.info.FreeGB = freeGB
	g.info.MinGB = floorGB
	return false, false, false, nil
}

// Allowed probes the floor without changing the gate state or consuming the
// paused-to-ok transition. Direct recovery entry points use this so the loop's
// plan still sees the resume and runs its catch-up.
func (g *recoveryGate) Allowed(dataDir string, minGB int) (bool, error) {
	if minGB <= 0 {
		return true, nil
	}
	g.mu.Lock()
	diskFn := g.diskFn
	wasPaused := g.info.Paused
	g.mu.Unlock()
	ok, _, _, err := diskFn(dataDir, minGB)
	if err != nil {
		return !wasPaused, err
	}
	return ok, nil
}

// Status returns a copy of the current pause state.
func (g *recoveryGate) Status() RecoveryPauseInfo {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.info
}

func (g *recoveryGate) writeMarker(dataDir string) {
	path := recoveryPausePath(dataDir)
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(g.info, "", "  ")
	if err != nil {
		return
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return
	}
	// Atomic replacement: a crash must not leave a torn pause marker, and a
	// pre-created symlink must not redirect the write.
	tmp, err := os.CreateTemp(dir, ".recovery-paused-*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
	}
}

func (g *recoveryGate) removeMarker(dataDir string) {
	_ = os.Remove(recoveryPausePath(dataDir))
}

// recoveryPlan is what one loop iteration should do.
type recoveryPlan struct {
	RunCatchUp bool
	RunPasses  bool
	Paused     bool
	JustPaused bool
}

// recoveryController turns the disk gate into the loop's decisions. It runs the
// startup catch-up once, runs the due passes while recovery is allowed, and
// runs the catch-up again after a pause, so a session missed while the disk was
// full is recovered as soon as space returns.
type recoveryController struct {
	gate      *recoveryGate
	recovered bool
}

func newRecoveryController() *recoveryController {
	return &recoveryController{gate: newRecoveryGate()}
}

func (c *recoveryController) plan(dataDir string, minGB int) (recoveryPlan, error) {
	ok, resumed, justPaused, err := c.gate.Check(dataDir, minGB)
	if !ok {
		return recoveryPlan{Paused: true, JustPaused: justPaused}, err
	}
	if !c.recovered || resumed {
		c.recovered = true
		return recoveryPlan{RunCatchUp: true, RunPasses: true}, err
	}
	return recoveryPlan{RunPasses: true}, err
}
