package scheduler

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type recEmitter struct {
	mu     sync.Mutex
	events []string
}

func (r *recEmitter) EmitEvent(eventType, severity, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, eventType+"/"+severity)
}

func newTestScheduler(em EventEmitter) *Scheduler {
	return New(nil, nil, nil, em, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// Two cron triggers in the same instant: a short job holds the lock, the long
// job must wait for it instead of being dropped.
func TestRunScheduledWaitsForShortJob(t *testing.T) {
	s := newTestScheduler(nil)
	ctx := context.Background()

	started := make(chan struct{})
	var scrubRan bool
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.runScheduled(ctx, "status_refresh", func(*Pipeline, context.Context) {
			close(started)
			time.Sleep(150 * time.Millisecond)
		})
	}()
	<-started
	go func() {
		defer wg.Done()
		s.runScheduled(ctx, "scrub_only", func(*Pipeline, context.Context) { scrubRan = true })
	}()
	wg.Wait()

	if !scrubRan {
		t.Fatal("scrub_only was dropped while a short job held the scheduler lock")
	}
}

// If the lock stays busy past the wait bound, the job is skipped and reported.
func TestRunScheduledSkipsAfterBoundAndEmits(t *testing.T) {
	em := &recEmitter{}
	s := newTestScheduler(em)
	s.lockWait = 50 * time.Millisecond
	ctx := context.Background()

	release := make(chan struct{})
	started := make(chan struct{})
	go s.runScheduled(ctx, "maintenance", func(*Pipeline, context.Context) {
		close(started)
		<-release
	})
	<-started
	ran := false
	s.runScheduled(ctx, "scrub_only", func(*Pipeline, context.Context) { ran = true })
	close(release)

	if ran {
		t.Fatal("job ran although the lock was held past the wait bound")
	}
	em.mu.Lock()
	defer em.mu.Unlock()
	if len(em.events) != 1 || em.events[0] != "job_skipped/warning" {
		t.Fatalf("events = %v, want [job_skipped/warning]", em.events)
	}
}
