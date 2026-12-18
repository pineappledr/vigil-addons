package engine

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// snapraid warns that a file changed while sync read it or vanished from a data
// disk, e.g. renamed or replaced by a media manager (after a "Missing file" line).
// 12.x says "files during a sync" or "data disk during a sync"; 15.x says "files
// while running" for both.
var modifiedWarnings = []string{
	"You cannot modify files during a sync",
	"You cannot modify data disk during a sync",
	"You cannot modify files while running",
}

const missingFileLine = "Missing file '"

// maxMissingForRetry caps how many distinct files may vanish while sync reads them
// for it to be retried on its own; a bigger loss stays a failure for a person to look
// at. It only sees files that vanished mid-read (deletions of already-synced files
// print nothing): the real check is SyncOptions.RetryGate, and this cap is the
// backstop for a manual sync or thresholds set to -1.
const maxMissingForRetry = 100

// syncRetryDelay gives the writer (e.g. a media manager importing over the
// network) time to finish before the second run.
var syncRetryDelay = 5 * time.Minute

// fatalStop matches snapraid's "Stopping ..." lines, printed when sync gives up early.
var fatalStop = regexp.MustCompile(`(?m)^Stopping `)

// syncErrorCount matches snapraid's closing counters, e.g. "       2 file errors"
// (12.x) or "       2 soft errors" (15.x).
var syncErrorCount = regexp.MustCompile(`(?m)^\s*(\d+) (file|soft|io|data) errors\s*$`)

// onlyFileErrors reports whether a sync failed only because files changed or
// vanished while it read them: one of snapraid's "during a sync" warnings, file
// (or soft) errors > 0, no io or data errors, and at most maxMissingForRetry files gone.
// snapraid still saves the sync for every other file and its own advice is to run
// it again. Anything else (a file it cannot open, disk errors, output without the
// counters) is left alone so it stays visible. Matches snapraid 12.x to 15.x output;
// other wording simply never triggers the retry.
func onlyFileErrors(output string) bool {
	if !containsAny(output, modifiedWarnings) {
		return false
	}
	if missingFiles(output) > maxMissingForRetry || fatalStop.MatchString(output) {
		return false
	}
	counts := map[string]int{}
	for _, m := range syncErrorCount.FindAllStringSubmatch(output, -1) {
		n, _ := strconv.Atoi(m[1])
		kind := m[2]
		if kind == "soft" {
			kind = "file"
		}
		counts[kind] = n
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
// call, wait included; each run has its own timeout. With opts.RetryGate set it runs
// snapraid diff after the wait and skips the second run if the gate refuses.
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

	if opts.RetryGate != nil {
		// Stricter than Engine.Diff: a failed diff parses as zero changes, so only
		// 0 and 2 (differences found) may open the gate.
		diff, err := e.streamLocked(ctx, nil, "diff")
		if err == nil && diff.ExitCode != 0 && diff.ExitCode != 2 {
			err = fmt.Errorf("exit code %d", diff.ExitCode)
		}
		if err != nil {
			first.Output += "\n\nWARNING: files changed during sync; the second run did not start: diff: " + err.Error()
			return first, nil
		}
		if err := opts.RetryGate(diffReport(diff)); err != nil {
			first.Output += "\n\nWARNING: files changed during sync; the second run did not start: " + err.Error()
			return first, nil
		}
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
		l := strings.TrimSpace(line)
		repeat := len(changed) > 0 && changed[len(changed)-1] == l // snapraid repeats missing paths
		if (strings.HasPrefix(l, "Unexpected ") || strings.HasPrefix(l, missingFileLine)) &&
			!repeat && len(changed) < 20 {
			changed = append(changed, l)
		}
	}
	return &SyncReport{
		ExitCode: result.ExitCode,
		Output: result.CombinedOutput() +
			"\n\nWARNING: files changed during the first sync run, so it ran twice. First run:\n" +
			strings.Join(changed, "\n"),
	}, nil
}

// missingFiles counts the distinct paths in snapraid's "Missing file '<path>'." lines
// (12.x prints each one twice per block, 15.x once).
func missingFiles(output string) int {
	seen := map[string]struct{}{}
	for _, line := range strings.Split(output, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, missingFileLine) {
			seen[l] = struct{}{}
		}
	}
	return len(seen)
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
