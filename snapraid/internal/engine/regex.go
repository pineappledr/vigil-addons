package engine

import "regexp"

// Compiled regexes for parsing snapraid command output.
// Centralized here so every parser draws from a single source of truth.
var (
	// Progress: matches "nn%" in streaming output (sync, scrub, fix).
	reProgress = regexp.MustCompile(`(\d+)%`)

	// --- status output (same layout in snapraid 12.x and 15.x) ---

	// Disk row: files, fragmented files, excess fragments, wasted GB ("-" or a
	// number), used GB, free GB, use %, disk name. Used, free and use are "-" until
	// snapraid knows the disk's size (e.g. before its first sync).
	reStatusDisk = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\d+)\s+(\S+)\s+(\d+|-)\s+(\d+|-)\s+(?:\d+%|-)\s+(\S+)\s*$`)
	// Totals row, under the dashes: the same columns without a name.
	reStatusTotal   = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\d+)\s+([\d.]+|-)\s+(\d+)\s+(\d+)\s+\d+%\s*$`)
	reScrubAge      = regexp.MustCompile(`^The oldest block was scrubbed (\d+) days ago, the median (\d+), the newest (\d+)\.`)
	reUnscrubbedPct = regexp.MustCompile(`^(\d+)% of the array is not scrubbed`)
	reSyncProgress  = regexp.MustCompile(`^You have a sync in progress at (\d+)%`)
	reBadBlocks     = regexp.MustCompile(`^DANGER! In the array there are (\d+) errors!`)

	// --- diff output ---

	reDiffCounter = regexp.MustCompile(`^\s*(\d+)\s+(added|removed|updated|moved|copied|relocated|restored)$`)
	reDiffEntry   = regexp.MustCompile(`^(add|remove|update|move|copy|relocate|restore)\s+(.+)$`)

	// --- smart output ---

	// The table ends at a blank line after the dashes; 15.x adds a "Wear" column.
	reSmartRule   = regexp.MustCompile(`^\s*-{20,}\s*$`)
	reOverallFail = regexp.MustCompile(`^Probability that at least one disk is going to fail in the next year is (\d+)%`)
)
