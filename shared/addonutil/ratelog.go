package addonutil

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// LogLimiter logs each distinct message at WARN at most once per interval
// and at DEBUG in between, so a flood of rejected requests cannot flood
// the log. Messages are fixed strings, so the map stays small.
type LogLimiter struct {
	every time.Duration
	mu    sync.Mutex
	last  map[string]time.Time
}

// NewLogLimiter returns a limiter that warns at most once per every.
func NewLogLimiter(every time.Duration) *LogLimiter {
	return &LogLimiter{every: every, last: make(map[string]time.Time)}
}

// Warn logs msg at WARN if it was not logged at WARN within the interval,
// otherwise at DEBUG.
func (l *LogLimiter) Warn(logger *slog.Logger, msg string, args ...any) {
	l.mu.Lock()
	now := time.Now()
	level := slog.LevelDebug
	if last, ok := l.last[msg]; !ok || now.Sub(last) >= l.every {
		l.last[msg] = now
		level = slog.LevelWarn
	}
	l.mu.Unlock()
	logger.Log(context.Background(), level, msg, args...)
}
