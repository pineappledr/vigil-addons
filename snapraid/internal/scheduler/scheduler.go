package scheduler

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/pineappledr/vigil-addons/snapraid/internal/config"
	"github.com/pineappledr/vigil-addons/snapraid/internal/engine"
	"github.com/robfig/cron/v3"
)

// Scheduler manages recurring SnapRAID jobs via cron expressions.
type Scheduler struct {
	cron    *cron.Cron
	engine  *engine.Engine
	cfg     *config.AgentConfig
	db      *sql.DB
	emitter EventEmitter
	tracker JobTracker
	logger  *slog.Logger

	// jobSem serializes scheduled job execution so only one pipeline runs at a
	// time, even if cron fires overlap. The engine mutex guards the binary itself;
	// this semaphore guards the scheduler's pipeline sequencing. It is a channel
	// (not a sync.Mutex) so waiting for it can be bounded.
	jobSem chan struct{}
	// reschedMu serializes Reschedule so concurrent config POSTs cannot
	// register every job twice.
	reschedMu sync.Mutex
	// lockWait bounds how long a triggered job waits for jobSem before it is
	// skipped, so a short job (status refresh) never costs a long one (scrub).
	lockWait time.Duration
}

// New creates a Scheduler wired to the given engine, config, and database.
// The emitter is optional; pass nil to disable event notifications.
// The tracker is optional; pass nil to disable active job tracking.
func New(eng *engine.Engine, cfg *config.AgentConfig, database *sql.DB, emitter EventEmitter, tracker JobTracker, logger *slog.Logger) *Scheduler {
	return &Scheduler{
		cron:     cron.New(cron.WithSeconds(), cron.WithLocation(time.Local)),
		engine:   eng,
		cfg:      cfg,
		db:       database,
		emitter:  emitter,
		tracker:  tracker,
		logger:   logger,
		jobSem:   make(chan struct{}, 1),
		lockWait: defaultLockWait,
	}
}

// defaultLockWait is how long a triggered job waits for another scheduled job
// to finish. It covers short jobs (status refresh, ~15 s) firing in the same
// minute as a scrub/maintenance run; a multi-hour sync still causes a skip.
const defaultLockWait = 10 * time.Minute

// Start registers all configured cron schedules and begins the cron runner.
func (s *Scheduler) Start(ctx context.Context) error {
	cfg := s.cfg.Snapshot()
	schedules := []struct {
		expr string
		name string
		fn   func(context.Context)
	}{
		{cfg.Scheduler.MaintenanceCron, "maintenance", s.runMaintenance},
		{cfg.Scheduler.ScrubCron, "scrub_only", s.runScrubOnly},
		{cfg.Scheduler.StatusCron, "status_refresh", s.runStatusRefresh},
	}

	// robfig/cron/v3 with WithSeconds() expects 6-field expressions.
	// Our config uses standard 5-field cron, so we prepend "0 " for the seconds field.
	for _, sched := range schedules {
		if sched.expr == "" {
			s.logger.Warn("cron schedule not configured, job will not run", "job", sched.name)
			continue
		}
		expr := "0 " + sched.expr
		name := sched.name
		fn := sched.fn
		_, err := s.cron.AddFunc(expr, func() {
			s.logger.Info("cron triggered", "job", name)
			fn(ctx)
		})
		if err != nil {
			return &CronRegistrationError{Job: name, Expr: sched.expr, Err: err}
		}
		s.logger.Info("registered cron schedule", "job", name, "expr", sched.expr)
	}

	s.cron.Start()
	return nil
}

// Stop gracefully shuts down the cron scheduler, waiting for running jobs to finish.
func (s *Scheduler) Stop() context.Context {
	return s.cron.Stop()
}

// Reschedule stops the current cron runner, creates a fresh one, and re-registers
// all jobs using the current values in s.cfg. Call this after updating s.cfg fields.
func (s *Scheduler) Reschedule(ctx context.Context) error {
	s.reschedMu.Lock()
	defer s.reschedMu.Unlock()
	// Do not wait for the old runner's jobs: they may be queued on jobSem for
	// hours, and jobSem already serializes them against the new runner's jobs.
	s.cron.Stop()
	s.cron = cron.New(cron.WithSeconds(), cron.WithLocation(time.Local))
	return s.Start(ctx)
}

// newPipeline creates a Pipeline wired to the scheduler's dependencies.
func (s *Scheduler) newPipeline() *Pipeline {
	return &Pipeline{
		engine:  s.engine,
		cfg:     s.cfg.Snapshot(), // each run works from the config as of its start
		db:      s.db,
		emitter: s.emitter,
		tracker: s.tracker,
		logger:  s.logger,
	}
}

// runScheduled waits up to lockWait for the job semaphore and runs fn with a
// fresh Pipeline. If the semaphore stays busy (or ctx ends), the job is skipped:
// logged at WARN and reported upstream as a "job_skipped" warning event.
func (s *Scheduler) runScheduled(ctx context.Context, name string, fn func(*Pipeline, context.Context)) {
	timer := time.NewTimer(s.lockWait)
	defer timer.Stop()
	select {
	case s.jobSem <- struct{}{}:
		defer func() { <-s.jobSem }()
	case <-timer.C:
		msg := name + " skipped: previous scheduled job still running after " + s.lockWait.String()
		s.logger.Warn(msg)
		// status_refresh is read-only and re-runs on its own: log only, so the
		// owner is notified only for jobs he may have to act on.
		if s.emitter != nil && name != "status_refresh" {
			s.emitter.EmitEvent("job_skipped", "warning", "⚠️ "+msg)
		}
		return
	case <-ctx.Done():
		s.logger.Warn(name + " skipped: shutting down")
		return
	}
	fn(s.newPipeline(), ctx)
}

// runMaintenance executes the full maintenance pipeline under the job mutex.
func (s *Scheduler) runMaintenance(ctx context.Context) {
	s.runScheduled(ctx, "maintenance", (*Pipeline).RunMaintenance)
}

// runScrubOnly executes a standalone scrub job.
func (s *Scheduler) runScrubOnly(ctx context.Context) {
	s.runScheduled(ctx, "scrub_only", (*Pipeline).RunScrubOnly)
}

// runStatusRefresh executes a standalone status refresh.
func (s *Scheduler) runStatusRefresh(ctx context.Context) {
	s.runScheduled(ctx, "status_refresh", (*Pipeline).RunStatusRefresh)
}

// CronRegistrationError describes a failure to register a cron schedule.
type CronRegistrationError struct {
	Job  string
	Expr string
	Err  error
}

func (e *CronRegistrationError) Error() string {
	return "failed to register cron for " + e.Job + " (" + e.Expr + "): " + e.Err.Error()
}

func (e *CronRegistrationError) Unwrap() error {
	return e.Err
}
