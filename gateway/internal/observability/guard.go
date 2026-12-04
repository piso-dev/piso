package observability

import (
	"fmt"
	"time"
)

// Guardrails, borrowed from Grafana's own MCP server (mcp-grafana). They exist
// because a raw LogQL or PromQL query is the most expensive thing a worker can
// send through this adapter: a broad selector over a wide range can scan
// terabytes or build a cardinality bomb, and Loki does not enforce a byte limit
// on log queries that carry no line filter. Reads are cheap to start and can be
// ruinous to finish, so every query is bounded before it leaves the gateway.
const (
	// DefaultTimeout bounds one backend call, including the Loki pre-check.
	DefaultTimeout = 30 * time.Second

	// MaxBody bounds a response this client will read. Observability payloads are
	// larger than control-plane JSON, but not unbounded.
	MaxBody = 16 << 20

	// MetricsMaxRange caps the effective range of one metrics query.
	MetricsMaxRange = 192 * time.Hour
	// MetricsMaxPoints caps the points per series a range query may request,
	// matching Prometheus' own per-series limit.
	MetricsMaxPoints = 11000

	// LogsMaxRange caps the effective range of one log query. Loki's own default
	// max_query_length is 30d1h, so a week is still well inside what the backend
	// will serve; the byte estimate below is what stops a ruinous query, not this.
	LogsMaxRange = 7 * 24 * time.Hour
	// LogsDefaultLines is the line count a query returns when the caller does not
	// ask for more, and LogsMaxLines the most it may ask for. Loki's own ceiling
	// is max_entries_limit_per_query, 5000 by default.
	LogsDefaultLines = 100
	LogsMaxLines     = 1000
	// LogsDefaultLineChars bounds how much of one log line a query returns when
	// the caller does not say. A stored line can be as large as Loki's own
	// max_line_size (256KB by default), which is more than an agent's entire
	// result budget, so the default is a readable prefix and fetching the whole
	// line is a deliberate act.
	LogsDefaultLineChars = 1000
	// LogsMaxResultBytes bounds the line bytes one result may carry, counted
	// after per-line truncation. Without it, raising the line limit would be safe
	// only by luck: a stored line may be 256KB, so a thousand of them is a
	// quarter of a gigabyte. One line is always returned, however large, because
	// an empty answer is worse than a large one.
	LogsMaxResultBytes = 256 << 10
	// LogsMaxBytes caps the estimated bytes a single log query may scan, as
	// reported by Loki's index/stats endpoint.
	LogsMaxBytes = 100 << 30 // 100 GiB

	// DefaultLimit and MaxLimit bound the small list endpoints (labels, series,
	// issues, annotations, deployments).
	DefaultLimit = 100
	MaxLimit     = 1000
)

// Window clamps a time range to max, returning the clamped range and whether it
// was narrowed. It refuses an inverted range instead of silently swapping it:
// a caller that has the endpoints backwards has a bug worth seeing.
func Window(from, to time.Time, max time.Duration) (time.Time, time.Time, bool, error) {
	if from.IsZero() || to.IsZero() {
		return from, to, false, fmt.Errorf("from and to are required")
	}
	if !to.After(from) {
		return from, to, false, fmt.Errorf("to must be after from")
	}
	if max > 0 && to.Sub(from) > max {
		return to.Add(-max), to, true, nil
	}
	return from, to, false, nil
}

// StepFor returns a step that keeps a range query within points, rounded to
// whole seconds and never below one second.
func StepFor(span time.Duration, points int) time.Duration {
	if points <= 0 {
		points = MetricsMaxPoints
	}
	step := span / time.Duration(points)
	if step < time.Second {
		step = time.Second
	}
	if rem := step % time.Second; rem != 0 {
		step += time.Second - rem
	}
	return step
}

// PointsFor reports how many points a range query asks for at a given step.
func PointsFor(span, step time.Duration) int {
	if step <= 0 {
		return 0
	}
	return int(span/step) + 1
}

// ClampLimit bounds a caller-supplied limit, applying def when it is unset.
func ClampLimit(n, def, max int) int {
	if n <= 0 {
		n = def
	}
	if max > 0 && n > max {
		n = max
	}
	return n
}
