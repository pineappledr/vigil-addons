package engine

import (
	"context"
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
type run struct {
	exit, file, io, data int
	quiet                bool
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
		if r.file > 0 && !r.quiet {
			b.WriteString("  echo \"Unexpected time change at file 'x.nfo' run $n\"\n")
			b.WriteString("  echo 'WARNING! You cannot modify files during a sync.'\n")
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
