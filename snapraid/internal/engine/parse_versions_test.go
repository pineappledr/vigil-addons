package engine

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The testdata files are real snapraid output: status-12.4 and smart-12.4 from a
// production array, the rest from a throwaway array run with the Debian 12.4 package
// and the official 15.2 .deb. smart-15.2 is the one exception: no disk exposes SMART
// in a container, so it is laid out with the printf formats of 15.2's device.c.

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func daysAgo(ts time.Time) int {
	return int(time.Since(ts).Hours()/24 + 0.5)
}

func TestParseStatus124(t *testing.T) {
	r, err := parseStatus(fixture(t, "status-12.4.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Files != 316024 || r.Fragmented != 5200 || r.ExcessFragments != 76450 {
		t.Fatalf("totals = %d files, %d fragmented, %d excess", r.Files, r.Fragmented, r.ExcessFragments)
	}
	if r.FileSize != 42069*gb || r.WastedSpace != 0 {
		t.Fatalf("used = %d, wasted = %d", r.FileSize, r.WastedSpace)
	}
	if len(r.DiskStatus) != 8 {
		t.Fatalf("got %d disks, want 8: %+v", len(r.DiskStatus), r.DiskStatus)
	}
	d1 := r.DiskStatus[0]
	if d1.Name != "d1" || d1.Used != 9418*gb || d1.Free != 2576*gb || d1.Wasted != 0 {
		t.Fatalf("d1 = %+v", d1)
	}
	if o, m, n := daysAgo(r.ScrubAge.Oldest), daysAgo(r.ScrubAge.Median), daysAgo(r.ScrubAge.Newest); o != 27 || m != 12 || n != 0 {
		t.Fatalf("scrub age = %d/%d/%d days, want 27/12/0", o, m, n)
	}
	if r.UnscrubbedPercent != 56 || r.BadBlocks != 0 {
		t.Fatalf("unscrubbed = %v%%, bad blocks = %d", r.UnscrubbedPercent, r.BadBlocks)
	}
}

func TestParseStatus152(t *testing.T) {
	r, err := parseStatus(fixture(t, "status-15.2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Files != 32 || len(r.DiskStatus) != 3 || r.DiskStatus[2].Name != "d3" {
		t.Fatalf("files = %d, disks = %+v", r.Files, r.DiskStatus)
	}
	if r.ScrubAge.Oldest.IsZero() || r.UnscrubbedPercent != 0 {
		t.Fatalf("scrub age %+v, unscrubbed %v%%", r.ScrubAge, r.UnscrubbedPercent)
	}
}

func TestParseStatusBadBlocks(t *testing.T) {
	out := "DANGER! In the array there are 7 errors!\n\nThey are at blocks: 10-16\n"
	r, _ := parseStatus(out)
	if r.BadBlocks != 7 {
		t.Fatalf("bad blocks = %d, want 7", r.BadBlocks)
	}
}

func TestParseSmart124(t *testing.T) {
	r := parseSmart(fixture(t, "smart-12.4.txt"))
	if len(r.Disks) != 12 {
		t.Fatalf("got %d disks, want 12", len(r.Disks))
	}
	d := r.Disks[0]
	if d.DiskName != "d1" || d.Device != "/dev/sdh" || d.Size != 12*tb || d.Status != "n/a" {
		t.Fatalf("first disk = %+v", d)
	}
	if len(r.Unparsed) != 0 {
		t.Fatalf("unparsed rows = %q (the -v data-loss table is not a disk table)", r.Unparsed)
	}
	if last := r.Disks[11]; last.Status != "SSD" || last.DiskName != "-" {
		t.Fatalf("last disk = %+v", last)
	}
}

// A 12.4 row with a failing disk: FAIL/PREFAIL replace the error count.
func TestParseSmart124Fail(t *testing.T) {
	out := "   Temp  Power   Error   FP Size\n      C OnDays   Count        TB  Serial  Device    Disk\n" +
		" -----------------------------------------------------------------------\n" +
		"     45   2000    FAIL  83%  8.0  ZA1     /dev/sdc  d2\n" +
		"     40   1000      12  30%  4.0  ZA2     /dev/sdd  d3\n"
	r := parseSmart(out)
	if len(r.Disks) != 2 || r.Disks[0].Status != "FAIL" || r.Disks[0].FailureProbability != 83 {
		t.Fatalf("disks = %+v", r.Disks)
	}
	if r.Disks[1].Status != "OK" || r.Disks[1].ErrorCount != 12 || r.Disks[1].Temperature != 40 {
		t.Fatalf("second disk = %+v", r.Disks[1])
	}
}

func TestParseSmart152(t *testing.T) {
	r := parseSmart(fixture(t, "smart-15.2.txt"))
	if len(r.Disks) != 4 || r.OverallFailProbability != 72 || len(r.Unparsed) != 0 {
		t.Fatalf("got %d disks, overall %v%%", len(r.Disks), r.OverallFailProbability)
	}
	d1, d2, ssd := r.Disks[0], r.Disks[1], r.Disks[3]
	if d1.DiskName != "d1" || d1.Serial != "WD-AAA111" || d1.FailureProbability != 27 || d1.Size != 12*tb || d1.Status != "OK" {
		t.Fatalf("d1 = %+v", d1)
	}
	if d2.Status != "PREFAIL" || r.Disks[2].ErrorCount != 3 {
		t.Fatalf("d2 = %+v, parity = %+v", d2, r.Disks[2])
	}
	if ssd.Status != "SSD" || ssd.WearLevel != 7 || d1.WearLevel != -1 {
		t.Fatalf("ssd = %+v, d1 wear = %d", ssd, d1.WearLevel)
	}
}

func TestParseDiffBothVersions(t *testing.T) {
	for _, name := range []string{"diff-12.4.txt", "diff-15.2.txt"} {
		r := parseDiff(fixture(t, name))
		if r.Added != 4 || r.Removed != 3 || r.Updated != 1 || len(r.FileDetails) != 8 {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	if r := parseDiff("       5 relocated\n"); r.Relocated != 5 {
		t.Fatalf("relocated = %d, want 5", r.Relocated)
	}
}

// A media manager deleting and rewriting files during sync, with both versions:
// 12.x says "file errors" / "You cannot modify files during a sync", 15.x says
// "soft errors" / "You cannot modify files while running".
func TestOnlyFileErrorsBothVersions(t *testing.T) {
	for _, name := range []string{"sync-midrun-12.4.txt", "sync-midrun-15.2.txt"} {
		out := fixture(t, name)
		if !onlyFileErrors(out) {
			t.Fatalf("%s: should be retried", name)
		}
		if n := missingFiles(out); n != 1 {
			t.Fatalf("%s: missing files = %d, want 1", name, n)
		}
	}
	// 15.x with an io error must not retry.
	out := strings.Replace(fixture(t, "sync-midrun-15.2.txt"), "       0 io errors", "       1 io errors", 1)
	if onlyFileErrors(out) {
		t.Fatal("io errors must not be retried")
	}
}

func TestParseDiskEntriesAcceptsDataAndDisk(t *testing.T) {
	conf := t.TempDir() + "/snapraid.conf"
	body := "parity /p/snapraid.parity\ndata d1 /media/d1/\ndisk d2 /media/d2/\n# data d3 /x\n"
	if err := os.WriteFile(conf, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := parseDiskEntries(conf)
	if err != nil || len(got) != 2 || got[0].Name != "d1" || got[1].MountPath != "/media/d2/" {
		t.Fatalf("entries = %+v, err = %v", got, err)
	}
}

func TestParseStatusEdgeRows(t *testing.T) {
	out := "       5       0       0    -1.5     900     100  90% d1\n" + // disk close to parity size
		"       0       0       0       -       0       -   -  d2\n" + // no size info yet
		"You have a sync in progress at 0%.\n"
	r, _ := parseStatus(out)
	if len(r.DiskStatus) != 2 || r.DiskStatus[0].Wasted != 0 || r.DiskStatus[1].Name != "d2" {
		t.Fatalf("disks = %+v", r.DiskStatus)
	}
	if !r.SyncInProgress || r.SyncProgress != 0 {
		t.Fatalf("sync in progress = %v at %d%%, want true at 0%%", r.SyncInProgress, r.SyncProgress)
	}
}

func TestParseDiffRelocateEntry(t *testing.T) {
	r := parseDiff("relocate a.mkv -> b.mkv\n       1 relocated\n")
	if r.Relocated != 1 || len(r.FileDetails) != 1 || r.FileDetails[0].Change != "relocate" || !r.HasChanges {
		t.Fatalf("%+v", r)
	}
}

// Rows the parser cannot split (e.g. a serial with a space) are kept in Unparsed so
// the engine can log that the SMART gate does not see that disk. logfail/logerr/
// selferr are history flags, not a current failure: the disk stays OK on purpose.
func TestParseSmartUnparsedAndLogFlags(t *testing.T) {
	out := "   Temp  Power   Error   FP Size\n" +
		" -----------------------------------------------------------------------\n" +
		"     40   1000 logfail  30%  4.0  ZA2     /dev/sdd  d3\n" +
		"     40   1000       -  30%  4.0  ZA 3    /dev/sde  d4\n"
	r := parseSmart(out)
	if len(r.Disks) != 1 || r.Disks[0].Status != "OK" || len(r.Unparsed) != 1 {
		t.Fatalf("disks = %+v, unparsed = %q", r.Disks, r.Unparsed)
	}
}
