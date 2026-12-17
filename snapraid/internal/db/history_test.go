package db

import "testing"

// A container recreated mid-job (17-dic: a deploy during the nightly sync)
// left the row "running" forever. On startup nothing can be running yet, so
// every "running" row is an orphan and must be closed as error.
func TestCloseOrphanedJobs(t *testing.T) {
	d, _ := openTemp(t)

	orphan, err := InsertJob(d, "sync", "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	done, err := InsertJob(d, "status", "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteJob(d, done, 0, "success", "ok"); err != nil {
		t.Fatal(err)
	}

	n, err := CloseOrphanedJobs(d)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("closed %d rows, want 1", n)
	}

	j, err := GetJobByID(d, orphan)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != "error" || j.FinishedAt == nil || j.ExitCode == nil || *j.ExitCode != -1 || j.OutputLog == "" {
		t.Fatalf("orphan not closed: %+v", j)
	}

	k, err := GetJobByID(d, done)
	if err != nil {
		t.Fatal(err)
	}
	if k.Status != "success" || k.OutputLog != "ok" {
		t.Fatalf("finished job touched: %+v", k)
	}
}
