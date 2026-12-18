package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// run is one answer of the fake snapraid: its exit code and closing counters.
// quiet leaves out the "modified during sync" warning (e.g. a file it cannot open).
// missing > 0 reports that many files as deleted during the run instead, the way
// snapraid 12.x does it ("Missing file" + "You cannot modify data disk").
// removed > 0 answers like snapraid diff instead ("N removed", no error counters).
type run struct {
	exit, file, io, data, missing, removed int
	quiet                                  bool
}

// fakeSnapraid writes a stand-in snapraid that gives the i-th call the i-th answer
// (later calls exit 0). It returns the binary path and a call counter.
func fakeSnapraid(t *testing.T, runs ...run) (string, func() int) {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("n=$(cat '" + count + "' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '" + count + "'\n")
	b.WriteString("echo \"run $n\"\n")
	for i, r := range runs {
		b.WriteString("if [ $n -eq " + strconv.Itoa(i+1) + " ]; then\n")
		if r.removed > 0 {
			b.WriteString("  echo '     " + strconv.Itoa(r.removed) + " removed'\n  exit " + strconv.Itoa(r.exit) + "\nfi\n")
			continue
		}
		if r.file > 0 && !r.quiet && r.missing == 0 {
			b.WriteString("  echo \"Unexpected time change at file 'x.nfo' run $n\"\n")
			b.WriteString("  echo 'WARNING! You cannot modify files during a sync.'\n")
		}
		for m := 0; m < r.missing; m++ { // snapraid 12.x prints each missing path twice
			miss := "  echo \"Missing file '/media/disk1/show/e" + strconv.Itoa(m) + ".nfo'.\"\n"
			b.WriteString(miss + miss)
			b.WriteString("  echo 'WARNING! You cannot modify data disk during a sync.'\n")
			b.WriteString("  echo 'Rerun the sync command when finished.'\n")
		}
		for _, c := range []struct {
			n    int
			kind string
		}{{r.file, "file"}, {r.io, "io"}, {r.data, "data"}} {
			b.WriteString("  echo '       " + strconv.Itoa(c.n) + " " + c.kind + " errors'\n")
		}
		b.WriteString("  exit " + strconv.Itoa(r.exit) + "\nfi\n")
	}
	b.WriteString("echo 'Everything OK'\nexit 0\n")
	bin := filepath.Join(dir, "snapraid")
	if err := os.WriteFile(bin, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, func() int {
		raw, _ := os.ReadFile(count)
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return n
	}
}

func setRetryDelay(t *testing.T, d time.Duration) {
	t.Helper()
	old := syncRetryDelay
	syncRetryDelay = d
	t.Cleanup(func() { syncRetryDelay = old })
}

func newTestEngine(bin string) *Engine {
	return NewEngine(bin, "/dev/null", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

var changedFiles = run{exit: 1, file: 2}

func TestSyncRetriesOnceWhenFilesChangedDuringSync(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, changedFiles)

	report, err := newTestEngine(bin).Sync(context.Background(), SyncOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 2 || report.ExitCode != 0 {
		t.Fatalf("ran %d times with exit %d, want 2 runs ending in exit 0", runs(), report.ExitCode)
	}
	if !strings.Contains(report.Output, "run 2") || !strings.Contains(report.Output, "x.nfo' run 1") {
		t.Fatalf("output should hold the second run and the first run's changed files, got %q", report.Output)
	}
}

func TestSyncRetriesOnlyOnce(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, changedFiles, changedFiles)

	report, err := newTestEngine(bin).Sync(context.Background(), SyncOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 2 || report.ExitCode != 1 {
		t.Fatalf("ran %d times with exit %d, want 2 runs ending in exit 1", runs(), report.ExitCode)
	}
}

func TestSyncDoesNotRetryOtherErrors(t *testing.T) {
	setRetryDelay(t, 0)
	for name, r := range map[string]run{
		"no counters":                  {exit: 1},
		"file errors only, no warning": {exit: 1, file: 1, quiet: true},
		"io errors too":                {exit: 1, file: 1, io: 1},
		"data errors too":              {exit: 1, file: 1, data: 3},
		"exit 2 with files":            {exit: 2, file: 1},
	} {
		t.Run(name, func(t *testing.T) {
			bin, runs := fakeSnapraid(t, r)
			report, err := newTestEngine(bin).Sync(context.Background(), SyncOptions{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if runs() != 1 || report.ExitCode != r.exit {
				t.Fatalf("ran %d times with exit %d, want 1 run with exit %d", runs(), report.ExitCode, r.exit)
			}
		})
	}
}

// waitForWait returns once the first run is over and Sync sits in the retry wait.
func waitForWait(t *testing.T, runs func() int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runs() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("first run never happened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
}

func TestSyncWaitKeepsEngineBusyAndCanBeAborted(t *testing.T) {
	setRetryDelay(t, time.Minute)
	bin, runs := fakeSnapraid(t, changedFiles)
	e := newTestEngine(bin)

	done := make(chan *SyncReport, 1)
	go func() {
		report, err := e.Sync(context.Background(), SyncOptions{}, nil)
		if err != nil {
			t.Error(err)
		}
		done <- report
	}()
	waitForWait(t, runs)

	if !e.IsBusy() {
		t.Fatal("engine must stay busy during the retry wait")
	}
	if err := e.Abort(); err != nil {
		t.Fatalf("Abort during the wait: %v", err)
	}
	select {
	case report := <-done:
		if runs() != 1 || report.ExitCode != 1 {
			t.Fatalf("ran %d times with exit %d, want 1 run reported as exit 1", runs(), report.ExitCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Sync did not return after Abort")
	}
}

func TestSyncWaitStopsWhenContextIsCancelled(t *testing.T) {
	setRetryDelay(t, time.Minute)
	bin, runs := fakeSnapraid(t, changedFiles)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan *SyncReport, 1)
	go func() {
		report, _ := newTestEngine(bin).Sync(ctx, SyncOptions{}, nil)
		done <- report
	}()
	waitForWait(t, runs)
	cancel()

	select {
	case report := <-done:
		if runs() != 1 || report == nil || report.ExitCode != 1 {
			t.Fatalf("ran %d times, report %+v; want 1 run reported as exit 1", runs(), report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Sync did not return after cancel")
	}
}

// Files deleted or renamed while sync runs (a media manager upgrading an episode)
// print "You cannot modify data disk", not "files": on 18-dic-2026 two nightly syncs
// failed that way and the retry never fired.
func TestSyncRetriesWhenFilesWereDeletedDuringSync(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, run{exit: 1, file: 3, missing: 3})

	report, err := newTestEngine(bin).Sync(context.Background(), SyncOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 2 || report.ExitCode != 0 {
		t.Fatalf("ran %d times with exit %d, want 2 runs ending in exit 0", runs(), report.ExitCode)
	}
	if !strings.Contains(report.Output, "Missing file '/media/disk1/show/e0.nfo'.") {
		t.Fatalf("output should keep the first run's missing files, got %q", report.Output)
	}
}

// A manual sync has no gate, so the cap is what stops a mass deletion during the run
// from being synced away by the second run.
func TestSyncDoesNotRetryManyDeletedFiles(t *testing.T) {
	setRetryDelay(t, 0)
	n := maxMissingForRetry + 1
	bin, runs := fakeSnapraid(t, run{exit: 1, file: n, missing: n})

	report, err := newTestEngine(bin).Sync(context.Background(), SyncOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 1 || report.ExitCode != 1 {
		t.Fatalf("ran %d times with exit %d, want 1 run ending in exit 1", runs(), report.ExitCode)
	}
}

// The cap is on distinct files: 60 files print 120 "Missing file" lines and still retry.
func TestSyncRetryCapCountsFilesNotLines(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, run{exit: 1, file: 60, missing: 60})

	if _, err := newTestEngine(bin).Sync(context.Background(), SyncOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	if runs() != 2 {
		t.Fatalf("ran %d times, want 2", runs())
	}
}

// Deletions of old, already-synced files print no "Missing file", so the cap cannot
// see them. With a RetryGate the engine runs snapraid diff before the second run and
// stops if the gate refuses: the deletions stay unsynced for a person to look at.
func TestSyncRetryStopsWhenGateRefusesTheDiff(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, run{exit: 1, file: 2, missing: 2}, run{exit: 2, removed: 3000})
	var gated *DiffReport
	opts := SyncOptions{RetryGate: func(r *DiffReport) error {
		gated = r
		return errors.New("3000 files deleted exceeds threshold of 2000")
	}}

	report, err := newTestEngine(bin).Sync(context.Background(), opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 2 || gated == nil || gated.Removed != 3000 { // sync + diff, no second sync
		t.Fatalf("ran %d times (gate saw %+v), want sync + diff only with 3000 removed", runs(), gated)
	}
	if report.ExitCode != 1 || !strings.Contains(report.Output, "exceeds threshold of 2000") {
		t.Fatalf("want the first run's failure plus the gate's reason, got exit %d: %q", report.ExitCode, report.Output)
	}
}

// After a failed sync, diff normally exits 2 (differences found): that must pass.
func TestSyncRetryRunsWhenGatePasses(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, run{exit: 1, file: 2, missing: 2}, run{exit: 2, removed: 2})
	opts := SyncOptions{RetryGate: func(*DiffReport) error { return nil }}

	report, err := newTestEngine(bin).Sync(context.Background(), opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 3 || report.ExitCode != 0 { // sync + diff + sync
		t.Fatalf("ran %d times with exit %d, want 3 runs ending in exit 0", runs(), report.ExitCode)
	}
}

// snapraid prints the pair once per block, so one deleted MKV can print it thousands
// of times: it is still one file.
func TestMissingFilesCountsOnePathOnce(t *testing.T) {
	out := strings.Repeat("Missing file '/media/disk1/show/e1.mkv'.\nWARNING! You cannot modify data disk during a sync.\n", 300)
	if n := missingFiles(out); n != 1 {
		t.Fatalf("missingFiles = %d, want 1", n)
	}
}

// A fatal open error also counts as a file error; retrying it would only fail again.
func TestOnlyFileErrorsIgnoresFatalStop(t *testing.T) {
	out := "Missing file '/m/a.nfo'.\nWARNING! You cannot modify data disk during a sync.\n" +
		"Stopping to allow recovery. Try with 'snapraid check -f /a.nfo'\n       1 file errors\n       0 io errors\n       0 data errors\n"
	if onlyFileErrors(out) {
		t.Fatal("a run that stopped on a fatal error must not be retried")
	}
}

// A diff that fails reads as zero changes; it must not open the gate.
func TestSyncRetryStopsWhenDiffFails(t *testing.T) {
	setRetryDelay(t, 0)
	bin, runs := fakeSnapraid(t, run{exit: 1, file: 2, missing: 2}, run{exit: 1, quiet: true})
	opts := SyncOptions{RetryGate: func(*DiffReport) error { return nil }}

	report, err := newTestEngine(bin).Sync(context.Background(), opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 2 || report.ExitCode != 1 || !strings.Contains(report.Output, "diff: exit code 1") {
		t.Fatalf("ran %d times with exit %d, want sync + failed diff and no second sync: %q", runs(), report.ExitCode, report.Output)
	}
}
