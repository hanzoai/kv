package metrics

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/kv"
)

type stubStatGetter struct {
	stats *kv.PoolStats
}

func (s stubStatGetter) PoolStats() *kv.PoolStats {
	return s.stats
}

func TestCollectorSnapshotAndWriteText(t *testing.T) {
	getter := stubStatGetter{
		stats: &kv.PoolStats{
			Hits:       11,
			Misses:     2,
			Timeouts:   1,
			TotalConns: 8,
			IdleConns:  5,
			StaleConns: 3,
		},
	}

	c := NewCollector("hanzo", "kv", getter)
	snap := c.Snapshot()
	if snap.Hits != 11 || snap.Misses != 2 || snap.Timeouts != 1 ||
		snap.TotalConns != 8 || snap.IdleConns != 5 || snap.StaleConns != 3 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	var buf bytes.Buffer
	if err := c.WriteText(&buf); err != nil {
		t.Fatalf("WriteText failed: %v", err)
	}
	out := buf.String()

	wantLines := []string{
		"# TYPE hanzo_kv_pool_hit_total counter",
		"hanzo_kv_pool_hit_total 11",
		"# TYPE hanzo_kv_pool_miss_total counter",
		"hanzo_kv_pool_miss_total 2",
		"# TYPE hanzo_kv_pool_timeout_total counter",
		"hanzo_kv_pool_timeout_total 1",
		"# TYPE hanzo_kv_pool_conn_total_current gauge",
		"hanzo_kv_pool_conn_total_current 8",
		"# TYPE hanzo_kv_pool_conn_idle_current gauge",
		"hanzo_kv_pool_conn_idle_current 5",
		"# TYPE hanzo_kv_pool_conn_stale_total counter",
		"hanzo_kv_pool_conn_stale_total 3",
	}
	for _, want := range wantLines {
		if !strings.Contains(out, want) {
			t.Errorf("missing line %q in output:\n%s", want, out)
		}
	}
}

func TestCollectorServeHTTPAndEmptyPrefix(t *testing.T) {
	c := NewCollector("", "", stubStatGetter{
		stats: &kv.PoolStats{Hits: 42, TotalConns: 4, IdleConns: 2},
	})

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "pool_hit_total 42\n") {
		t.Fatalf("expected unprefixed pool_hit_total 42, got:\n%s", body)
	}
}

func TestCollectorNilSafe(t *testing.T) {
	var c *Collector
	if snap := c.Snapshot(); snap != (Snapshot{}) {
		t.Fatalf("nil collector snapshot = %+v, want zero", snap)
	}
	c2 := NewCollector("kv", "", stubStatGetter{stats: nil})
	if snap := c2.Snapshot(); snap != (Snapshot{}) {
		t.Fatalf("nil stats snapshot = %+v, want zero", snap)
	}
}
