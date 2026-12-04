package engine

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// modifiedDuringSync is how snapraid says a file changed while sync read it.
const modifiedDuringSync = "You cannot modify files during a sync"

// syncRetryDelay gives the writer (e.g. a media manager importing over the
// network) time to finish before the second run.
var syncRetryDelay = 5 * time.Minute

// syncErrorCount matches snapraid's closing counters, e.g. "       2 file errors".
var syncErrorCount = regexp.MustCompile(`(?m)^\s*(\d+) (file|io|data) errors\s*$`)

// onlyFileErrors reports whether a sync failed only because files changed while it
// read them: snapraid's "modified during sync" warning, file errors > 0 and no io
// or data errors. snapraid still saves the sync for every other file and its own
// advice is to run it again. Anything else (a file it cannot open, disk errors,
// output without the counters) is left alone so it stays visible.
// This matches snapraid 12.x output; 13+ prints "soft errors" and other wording,
// so there the retry never fires and sync fails as before.
func onlyFileErrors(output string) bool {
	if !strings.Contains(output, modifiedDuringSync) {
		return false
	}
	counts := map[string]int{}
	for _, m := range syncErrorCount.FindAllStringSubmatch(output, -1) {
		n, _ := strconv.Atoi(m[1])
		counts[m[2]] = n
	}
	_, seen := counts["file"]
	return seen && counts["file"] > 0 && counts["io"] == 0 && counts["data"] == 0
}

// Sync executes `snapraid sync` with the given options.
// Progress updates (0-100) are sent to the progress channel if non-nil.
// The channel is never closed by this method; the caller manages its lifecycle.
//
// If the only errors were files changing during the run, it waits syncRetryDelay
// and runs sync once more. The engine stays locked and Abort works for the whole
// call, wait included; each run has its own timeout.
func (e *Engine) Sync(ctx context.Context, opts SyncOptions, progress chan<- int) (*SyncReport, error) {
	args := []string{"sync"}

	if opts.PreHash {
		args = append(args, "--pre-hash")
	}
	if opts.ForceZero {
		args = append(args, "--force-zero")
	}
	if opts.ForceEmpty {
		args = append(args, "--force-empty")
	}
	if opts.ForceFull {
		args = append(args, "--force-full")
	}

	if !e.mu.TryLock() {
		return nil, fmt.Errorf("sync: %w", ErrEngineLocked)
	}
	defer e.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	result, err := e.streamLocked(ctx, progressLineFunc(progress), args...)
	if err != nil {
		return nil, fmt.Errorf("sync: %w", err)
	}
	first := &SyncReport{ExitCode: result.ExitCode, Output: result.CombinedOutput()}
	if first.ExitCode != 1 || !onlyFileErrors(first.Output) {
		return first, nil
	}

	e.logger.Warn("files changed during sync, running it again", "delay", syncRetryDelay)
	e.setCancel(cancel) // let Abort stop the wait
	select {
	case <-ctx.Done():
		e.setCancel(nil)
		first.Output += "\n\nWARNING: files changed during sync; the second run did not start: " + ctx.Err().Error()
		return first, nil
	case <-time.After(syncRetryDelay):
	}

	result, err = e.streamLocked(ctx, progressLineFunc(progress), args...)
	if err != nil {
		first.Output += "\n\nWARNING: files changed during sync; the second run failed: " + err.Error()
		return first, nil
	}

	// Keep the second run's full output and only the first run's complaints, so the
	// report stays about one run's size and the summary shows the final result.
	var changed []string
	for _, line := range strings.Split(first.Output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Unexpected ") && len(changed) < 20 {
			changed = append(changed, strings.TrimSpace(line))
		}
	}
	return &SyncReport{
		ExitCode: result.ExitCode,
		Output: result.CombinedOutput() +
			"\n\nWARNING: files changed during the first sync run, so it ran twice. First run:\n" +
			strings.Join(changed, "\n"),
	}, nil
}
