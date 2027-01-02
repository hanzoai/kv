package metrics

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"hanzo.ai/kv"
)

// StatGetter provides a method to get pool statistics.
type StatGetter interface {
	PoolStats() *kv.PoolStats
}

// Snapshot holds a point-in-time copy of KV connection pool counters and gauges.
type Snapshot struct {
	Hits       uint32
	Misses     uint32
	Timeouts   uint32
	TotalConns uint32
	IdleConns  uint32
	StaleConns uint32
}

// Collector exports KV connection pool statistics in OpenMetrics / VictoriaMetrics
// text exposition format using only the Go standard library.
type Collector struct {
	prefix string
	getter StatGetter
}

// NewCollector returns a new Collector based on the provided StatGetter.
// Non-empty namespace and subsystem segments form the metric prefix
// "{namespace}_{subsystem}_".
//
// Exported metrics:
//   - pool_hit_total
//   - pool_miss_total
//   - pool_timeout_total
//   - pool_conn_total_current
//   - pool_conn_idle_current
//   - pool_conn_stale_total
func NewCollector(namespace, subsystem string, getter StatGetter) *Collector {
	var parts []string
	if namespace != "" {
		parts = append(parts, namespace)
	}
	if subsystem != "" {
		parts = append(parts, subsystem)
	}
	prefix := ""
	if len(parts) > 0 {
		prefix = strings.Join(parts, "_") + "_"
	}
	return &Collector{
		prefix: prefix,
		getter: getter,
	}
}

// Snapshot captures the current pool statistics from the underlying StatGetter.
func (c *Collector) Snapshot() Snapshot {
	if c == nil || c.getter == nil {
		return Snapshot{}
	}
	stats := c.getter.PoolStats()
	if stats == nil {
		return Snapshot{}
	}
	return Snapshot{
		Hits:       stats.Hits,
		Misses:     stats.Misses,
		Timeouts:   stats.Timeouts,
		TotalConns: stats.TotalConns,
		IdleConns:  stats.IdleConns,
		StaleConns: stats.StaleConns,
	}
}

// WriteText writes pool metrics in standard OpenMetrics / VictoriaMetrics text exposition format.
func (c *Collector) WriteText(w io.Writer) error {
	s := c.Snapshot()
	p := c.prefix

	metrics := []struct {
		name string
		typ  string
		help string
		val  uint32
	}{
		{
			name: p + "pool_hit_total",
			typ:  "counter",
			help: "Number of times a connection was found in the pool",
			val:  s.Hits,
		},
		{
			name: p + "pool_miss_total",
			typ:  "counter",
			help: "Number of times a connection was not found in the pool",
			val:  s.Misses,
		},
		{
			name: p + "pool_timeout_total",
			typ:  "counter",
			help: "Number of times a timeout occurred when looking for a connection in the pool",
			val:  s.Timeouts,
		},
		{
			name: p + "pool_conn_total_current",
			typ:  "gauge",
			help: "Current number of connections in the pool",
			val:  s.TotalConns,
		},
		{
			name: p + "pool_conn_idle_current",
			typ:  "gauge",
			help: "Current number of idle connections in the pool",
			val:  s.IdleConns,
		},
		{
			name: p + "pool_conn_stale_total",
			typ:  "counter",
			help: "Number of times a connection was removed from the pool because it was stale",
			val:  s.StaleConns,
		},
	}

	for _, m := range metrics {
		if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", m.name, m.help, m.name, m.typ, m.name, m.val); err != nil {
			return err
		}
	}
	return nil
}

// ServeHTTP serves the pool metrics in text exposition format.
func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = c.WriteText(w)
}
