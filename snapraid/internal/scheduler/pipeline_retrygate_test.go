package scheduler

import (
	"testing"

	"github.com/pineappledr/vigil-addons/snapraid/internal/config"
	"github.com/pineappledr/vigil-addons/snapraid/internal/engine"
)

// The scheduled sync must hand the engine a retry gate with the configured
// thresholds; without it the retry would sync deletions away ungated.
func TestScheduledSyncRetryUsesDiffThresholds(t *testing.T) {
	cfg := &config.AgentConfig{}
	cfg.Thresholds = config.Thresholds{MaxDeleted: 10, MaxUpdated: -1, AddDelRatio: 2}
	gate := (&Pipeline{cfg: cfg}).syncOptions().RetryGate
	if gate == nil {
		t.Fatal("scheduled sync has no RetryGate")
	}
	if gate(&engine.DiffReport{Removed: 11}) == nil {
		t.Fatal("11 deletions over max_deleted 10 should stop the retry")
	}
	if err := gate(&engine.DiffReport{Removed: 11, Added: 22}); err != nil {
		t.Fatalf("add_del_ratio override should let it pass: %v", err)
	}
	if err := gate(&engine.DiffReport{Removed: 3}); err != nil {
		t.Fatalf("3 deletions should pass: %v", err)
	}
}
