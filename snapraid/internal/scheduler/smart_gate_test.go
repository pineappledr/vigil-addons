package scheduler

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/pineappledr/vigil-addons/snapraid/internal/config"
	"github.com/pineappledr/vigil-addons/snapraid/internal/engine"
)

// smartFrom runs Engine.Smart against a fake snapraid that prints the given output.
func smartFrom(t *testing.T, output string) *engine.SmartReport {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	bin := filepath.Join(dir, "snapraid")
	if err := os.WriteFile(out, []byte(output), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	eng := engine.NewEngine(bin, "/dev/null", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r, err := eng.Smart(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../engine/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var gateThresholds = config.Thresholds{SmartFailProbability: 50}

// The production array (VM disks without SMART data, 12.4 layout) must pass.
func TestSMARTGatePassesRealArrayWithoutData(t *testing.T) {
	if g := CheckSMART(smartFrom(t, readFixture(t, "smart-12.4.txt")), gateThresholds); !g.Passed {
		t.Fatalf("gate failed: %s", g.Reason)
	}
}

// 15.x layout with a PREFAIL array disk: the gate must stop maintenance.
func TestSMARTGateStopsOnPrefailArrayDisk(t *testing.T) {
	g := CheckSMART(smartFrom(t, readFixture(t, "smart-15.2.txt")), gateThresholds)
	if g.Passed {
		t.Fatal("PREFAIL on d2 must fail the gate")
	}
}

// A failing disk outside the array (Disk column "-", e.g. the boot SSD) must not
// stop parity work for the array.
func TestSMARTGateIgnoresDisksOutsideTheArray(t *testing.T) {
	out := "   Temp  Power   Error   FP Size\n" +
		" -----------------------------------------------------------------------\n" +
		"     36   1500    FAIL  90%  0.1  S4-X  /dev/sda  -\n" +
		"     36   1500       0  10% 12.0  WD-A  /dev/sdb  d1\n"
	if g := CheckSMART(smartFrom(t, out), gateThresholds); !g.Passed {
		t.Fatalf("gate failed on a non-array disk: %s", g.Reason)
	}
}

// The failure-probability check on its own: no error, FP over the threshold. With
// smart_fail_probability 0 only FAIL/PREFAIL counts.
func TestSMARTGateFailureProbability(t *testing.T) {
	out := "   Temp  Power   Error   FP Size\n" +
		" -----------------------------------------------------------------------\n" +
		"     36   1500       0  60% 12.0  WD-A  /dev/sdb  d1\n"
	if g := CheckSMART(smartFrom(t, out), gateThresholds); g.Passed {
		t.Fatal("FP 60% over a 50% threshold must fail the gate")
	}
	if g := CheckSMART(smartFrom(t, out), config.Thresholds{SmartFailProbability: 0}); !g.Passed {
		t.Fatalf("threshold 0 must turn the FP check off: %s", g.Reason)
	}
}
