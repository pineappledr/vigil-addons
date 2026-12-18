package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Smart executes `snapraid smart -v` and parses the output.
func (e *Engine) Smart(ctx context.Context) (*SmartReport, error) {
	result, err := e.runCommand(ctx, "smart", "-v")
	if err != nil {
		return nil, fmt.Errorf("smart: %w", err)
	}

	report := parseSmart(result.Stdout)
	for _, row := range report.Unparsed {
		e.logger.Warn("smart: row not understood, the SMART gate does not see this disk", "row", row)
	}
	report.Output = result.CombinedOutput()
	return report, nil
}

// parseSmart reads the table of `snapraid smart`. Columns are temperature, power-on
// days, error count, failure probability, wear level (15.x only, seen in the header),
// size in TB, serial, device and disk. FAIL / PREFAIL replace the error count and
// SSD / n/a the probability; "-" means no data.
func parseSmart(output string) *SmartReport {
	r := &SmartReport{}
	wear, header, inTable := false, false, false

	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := reOverallFail.FindStringSubmatch(line); m != nil {
			r.OverallFailProbability, _ = strconv.ParseFloat(m[1], 64)
		}
		switch {
		case strings.HasPrefix(strings.TrimSpace(line), "Temp "):
			wear, header = strings.Contains(line, " Wear"), true
			continue
		case reSmartRule.MatchString(line):
			// only the rule under the disk header: -v prints a data-loss table too
			inTable, header = header, false
			continue
		case !inTable:
			continue
		case strings.TrimSpace(line) == "":
			inTable = false
			continue
		}

		f := strings.Fields(line)
		want := 8
		if wear {
			want = 9
		}
		if len(f) != want {
			r.Unparsed = append(r.Unparsed, strings.TrimSpace(line))
			continue
		}
		disk := SmartDisk{
			Temperature: dashAtoi(f[0]),
			PowerOnDays: dashAtoi(f[1]),
			WearLevel:   -1,
			Status:      "OK",
		}
		switch f[2] {
		case "FAIL", "PREFAIL":
			disk.Status = f[2]
		default:
			disk.ErrorCount = dashAtoi(f[2]) // also logfail/logerr/selferr: 0
		}
		switch fp := f[3]; {
		case fp == "SSD" || fp == "n/a":
			if disk.Status == "OK" {
				disk.Status = fp
			}
		case fp == "-":
			if disk.Status == "OK" {
				disk.Status = "n/a"
			}
		default:
			disk.FailureProbability = dashFloat(strings.TrimSuffix(fp, "%"))
		}
		rest := f[4:]
		if wear {
			if w := strings.TrimSuffix(rest[0], "%"); w != "-" {
				disk.WearLevel = atoi(w)
			}
			rest = rest[1:]
		}
		disk.Size = uint64(dashFloat(rest[0]) * tb)
		disk.Serial, disk.Device, disk.DiskName = rest[1], rest[2], rest[3]
		r.Disks = append(r.Disks, disk)
	}

	return r
}

func dashAtoi(s string) int {
	if s == "-" {
		return 0
	}
	return atoi(s)
}

func dashFloat(s string) float64 {
	if s == "-" {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}
