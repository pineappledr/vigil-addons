package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Status executes `snapraid status` and parses the output.
func (e *Engine) Status(ctx context.Context) (*StatusReport, error) {
	result, err := e.runCommand(ctx, "status")
	if err != nil {
		return nil, fmt.Errorf("status: %w", err)
	}

	report, err := parseStatus(result.Stdout)
	if err != nil {
		return nil, fmt.Errorf("status parse: %w", err)
	}

	// status has no device column: show each data disk's mount path instead.
	if entries, err := parseDiskEntries(e.configPath); err == nil {
		paths := map[string]string{}
		for _, d := range entries {
			paths[d.Name] = d.MountPath
		}
		for i := range report.DiskStatus {
			report.DiskStatus[i].Device = paths[report.DiskStatus[i].Name]
		}
	}

	report.Output = result.CombinedOutput()
	return report, nil
}

const (
	gb = 1_000_000_000
	tb = 1_000_000_000_000
)

// parseStatus reads `snapraid status`, whose layout is the same in 12.x and 15.x:
// a table of disks, a totals row under the dashes, then plain sentences. snapraid
// does not print unsynced blocks or parity size here, so those stay 0; an
// unfinished sync shows as SyncProgress instead.
func parseStatus(output string) (*StatusReport, error) {
	r := &StatusReport{}
	now := time.Now().UTC()

	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := reStatusTotal.FindStringSubmatch(line); m != nil {
			r.Files = atoi(m[1])
			r.Fragmented = atoi(m[2])
			r.ExcessFragments = atoi(m[3])
			r.WastedSpace = gbBytes(m[4])
			r.FileSize = atoU64(m[5]) * gb
			continue
		}
		if m := reStatusDisk.FindStringSubmatch(line); m != nil {
			r.DiskStatus = append(r.DiskStatus, DiskInfo{
				Name:   m[7],
				Used:   atoU64(m[5]) * gb, // "-" reads as 0
				Free:   atoU64(m[6]) * gb,
				Wasted: gbBytes(m[4]),
			})
			continue
		}
		if m := reScrubAge.FindStringSubmatch(line); m != nil {
			r.ScrubAge.Oldest = now.AddDate(0, 0, -atoi(m[1]))
			r.ScrubAge.Median = now.AddDate(0, 0, -atoi(m[2]))
			r.ScrubAge.Newest = now.AddDate(0, 0, -atoi(m[3]))
		}
		if m := reUnscrubbedPct.FindStringSubmatch(line); m != nil {
			r.UnscrubbedPercent, _ = strconv.ParseFloat(m[1], 64)
		}
		if m := reSyncProgress.FindStringSubmatch(line); m != nil {
			r.SyncInProgress, r.SyncProgress = true, atoi(m[1])
		}
		if m := reBadBlocks.FindStringSubmatch(line); m != nil {
			r.BadBlocks = atoi(m[1])
		}
	}

	return r, nil
}

// gbBytes converts a status GB column ("0.0", "12", or "-" for unknown) to bytes.
// Wasted space is negative when a data disk is close to the parity size; that
// reads as 0 here (a negative float would wrap around as uint64).
func gbBytes(s string) uint64 {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 {
		return 0
	}
	return uint64(f * gb)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func atoU64(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}
