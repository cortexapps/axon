// Package push sends a snapshot to Cortex through the local Axon agent.
//
// The snapshot goes to the agent's HTTP passthrough on localhost, not straight
// to Cortex: the agent adds the API token, applies the proxy and CA settings,
// and retries when Cortex rate-limits. The agent's gRPC Call API isn't used
// because its body is a string with no content encoding and gRPC caps message
// size, while a large cluster's gzipped snapshot is several megabytes.
package push

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Path is the Cortex endpoint that receives snapshots.
const Path = "/api/v1/k8s/cache"

// Entry is one workload in a snapshot.
type Entry struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// Request is the snapshot body, the same shape the Kotlin agent sent.
type Request struct {
	Responses    []Entry `json:"responses"`
	AgentVersion string  `json:"agentVersion"`
	// Cluster is sent as a string even when empty, as the Kotlin agent did.
	Cluster string `json:"cluster"`
}

// Encode marshals and gzips r. It returns the gzipped body and the size of the
// JSON before compression.
func Encode(r Request) ([]byte, int, error) {
	if r.Responses == nil {
		r.Responses = []Entry{}
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, 0, fmt.Errorf("encoding snapshot: %w", err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, 0, fmt.Errorf("compressing snapshot: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, 0, fmt.Errorf("compressing snapshot: %w", err)
	}
	return buf.Bytes(), len(raw), nil
}

// Client posts snapshots to the Axon agent.
type Client struct {
	url  string
	http *http.Client
}

// NewClient returns a Client for the Axon agent listening on localhost:port.
func NewClient(agentHTTPPort int) *Client {
	return NewClientForURL(fmt.Sprintf("http://localhost:%d/cortex-api%s", agentHTTPPort, Path))
}

// NewClientForURL returns a Client that posts to url. Tests use it.
func NewClientForURL(url string) *Client {
	return &Client{
		url: url,
		http: &http.Client{
			// The agent waits up to 5 minutes for Cortex to answer.
			Timeout: 6 * time.Minute,
			Transport: &http.Transport{
				// The agent is on localhost; never route this through a proxy
				// configured for the agent's own outbound traffic.
				Proxy: nil,
			},
		},
	}
}

// Error is a non-2xx answer from Cortex (or from the agent in front of it).
type Error struct {
	StatusCode int
	Body       string
}

func (e *Error) Error() string {
	return fmt.Sprintf("error pushing services to Cortex backend: HTTP %d: %s", e.StatusCode, e.Body)
}

// Post sends a gzipped snapshot. Any 2xx is success; Cortex answers 202 once
// it has accepted the snapshot for ingestion.
func (c *Client) Post(ctx context.Context, gzipped []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(gzipped))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("pushing services to Cortex backend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return &Error{StatusCode: resp.StatusCode, Body: string(body)}
}
