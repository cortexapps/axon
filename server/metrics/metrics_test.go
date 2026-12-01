package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
