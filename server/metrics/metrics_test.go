package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally/v4"
)

// scrape returns /metrics as a scraper sees it.
func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/metrics", nil))
	body, err := io.ReadAll(rr.Body)
	require.NoError(t, err)
	return string(body)
}

// Values reach /metrics on their own. With a report interval of 0, tally never
// copied them over: every series was listed and every one read 0, both in
// the pod and in Datadog.
func TestInstrumentsReachScrape(t *testing.T) {
	m := New("test")
	defer m.Closer()

	m.ConnectionsActive.Update(7)
	m.ConnectionsTotal.Inc(3)

	require.Eventually(t, func() bool {
		body := scrape(t, m)
		return strings.Contains(body, `tunnel_connections_active{server_id="test"} 7`) &&
			strings.Contains(body, `tunnel_connections_total{server_id="test"} 3`)
	}, 5*time.Second, 50*time.Millisecond)
}

// The tagged-scope cache must not change what is exported: each helper's
// series carries the same tags it did when it called Scope.Tagged directly,
// repeated calls add up on one series, and instruments with the same values
// but different tag sets stay separate. Concurrent first use is race-free.
// Run with -race.
func TestTaggedScopeCache(t *testing.T) {
	m := New("test")
	defer m.Closer()

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				m.DispatchAllBusy("t1", "github", "gh")
				m.DispatchAcquireWait("t1", "github", "gh", 5)
				m.DispatchCount("t1", "github", "gh", "GET", 200)
				m.DispatchFailure("t1", "github", "gh", "upstream_slow")
			}
		}()
	}
	wg.Wait()
	m.DispatchAllBusy("t2", "gitlab", "gl")

	want := []string{
		`tunnel_dispatch_all_busy{alias="gh",integration="github",server_id="test",tenant_id="t1"} 160`,
		`tunnel_dispatch_all_busy{alias="gl",integration="gitlab",server_id="test",tenant_id="t2"} 1`,
		`tunnel_dispatch_count{alias="gh",integration="github",method="GET",server_id="test",status_code="OK",tenant_id="t1"} 160`,
		`tunnel_dispatch_failures{alias="gh",cause="upstream_slow",integration="github",server_id="test",tenant_id="t1"} 160`,
		`tunnel_dispatch_acquire_wait_ms_count{alias="gh",integration="github",server_id="test",tenant_id="t1"} 160`,
	}
	var body string
	ok := assert.Eventually(t, func() bool {
		body = scrape(t, m)
		for _, w := range want {
			if !strings.Contains(body, w) {
				return false
			}
		}
		return true
	}, 5*time.Second, 50*time.Millisecond)
	if !ok {
		for _, w := range want {
			assert.Contains(t, body, w)
		}
	}
}

// The millisecond histograms report what they record. With tally's default
// (duration) buckets they exported every bucket, sum and count as 0.
func TestMillisecondHistogramsReport(t *testing.T) {
	m := New("test")
	defer m.Closer()

	m.DispatchDuration("t1", "github", "gh", 120)
	m.DispatchAcquireWait("t1", "github", "gh", 30)

	want := []string{
		`tunnel_dispatch_duration_ms_count{alias="gh",integration="github",server_id="test",tenant_id="t1"} 1`,
		`tunnel_dispatch_duration_ms_bucket{alias="gh",integration="github",server_id="test",tenant_id="t1",le="128"} 1`,
		`tunnel_dispatch_duration_ms_bucket{alias="gh",integration="github",server_id="test",tenant_id="t1",le="64"} 0`,
		`tunnel_dispatch_acquire_wait_ms_count{alias="gh",integration="github",server_id="test",tenant_id="t1"} 1`,
		`tunnel_dispatch_acquire_wait_ms_bucket{alias="gh",integration="github",server_id="test",tenant_id="t1",le="32"} 1`,
	}
	var body string
	ok := assert.Eventually(t, func() bool {
		body = scrape(t, m)
		for _, w := range want {
			if !strings.Contains(body, w) {
				return false
			}
		}
		return true
	}, 5*time.Second, 50*time.Millisecond)
	if !ok {
		for _, w := range want {
			assert.Contains(t, body, w)
		}
	}
}

// Concurrent changes that each publish leave the gauge on the counter's
// final value, whatever order the writes land in. Run with -race.
func TestPublish_SettlesOnFinalValue(t *testing.T) {
	for range 20 {
		scope := tally.NewTestScope("", nil)
		g := scope.Gauge("g")
		var n atomic.Int64

		var wg sync.WaitGroup
		for i := range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 200 {
					n.Add(1)
					Publish(g, n.Load)
					if i%2 == 0 {
						n.Add(-1)
						Publish(g, n.Load)
					}
				}
			}()
		}
		wg.Wait()

		got := scope.Snapshot().Gauges()["g+"].Value()
		require.EqualValues(t, n.Load(), got)
	}
}
