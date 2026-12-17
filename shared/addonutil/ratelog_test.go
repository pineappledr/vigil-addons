package addonutil

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// A flood of identical rejections logs one WARN per interval per message;
// the rest go to DEBUG.
func TestLogLimiter_WarnsOncePerInterval(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	l := NewLogLimiter(time.Hour)

	for i := 0; i < 3; i++ {
		l.Warn(logger, "rejected: bad token", "path", "/api/x")
	}
	l.Warn(logger, "rejected: no token configured", "path", "/api/x")

	out := buf.String()
	if n := strings.Count(out, "level=WARN"); n != 2 {
		t.Errorf("WARN lines = %d, want 2 (one per message)\n%s", n, out)
	}
	if n := strings.Count(out, "level=DEBUG"); n != 2 {
		t.Errorf("DEBUG lines = %d, want 2\n%s", n, out)
	}
}
