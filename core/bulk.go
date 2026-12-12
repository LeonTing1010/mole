package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// BulkConcurrent fires n parallel GETs at baseURL's /bulk endpoint, each
// requesting bytesPerStream bytes, and returns the aggregate throughput in
// Mbps.
//
// The concurrency is the point: mole's traffic rides smux with 8 connections,
// and single-stream and 8-stream optima regularly disagree on real paths. A
// single-stream probe would report a healthy number on a path that collapses
// under the actual workload, which is how gain scanning used to pick wrong.
func BulkConcurrent(baseURL string, n, bytesPerStream int) (float64, error) {
	// Bound the complete exchange and use fresh streams through the local forwarder.
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	return bulkConcurrentWithClient(client, baseURL, n, bytesPerStream)
}

func bulkConcurrentWithClient(client *http.Client, baseURL string, n, bytesPerStream int) (float64, error) {
	return bulkConcurrent(context.Background(), client, baseURL, n, bytesPerStream)
}

func bulkConcurrent(ctx context.Context, client *http.Client, baseURL string, n, bytesPerStream int) (float64, error) {
	if n <= 0 || bytesPerStream <= 0 {
		return 0, fmt.Errorf("stream count and payload size must be positive")
	}

	// A single failed stream invalidates the entire sample. Cancel its siblings
	// immediately, but join every worker before allowing the caller to retune.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	measurementClient := fixedMeasurementClient(client)
	var wg sync.WaitGroup
	var errs int32
	fail := func() {
		atomic.AddInt32(&errs, 1)
		cancel()
	}
	bulkURL := fmt.Sprintf("%s/bulk?bytes=%d", baseURL, bytesPerStream)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bulkURL, nil)
	if err != nil {
		return 0, err
	}
	wg.Add(n)
	start := time.Now()
	for range n {
		go func() {
			defer wg.Done()
			resp, err := measurementClient.Do(req.Clone(ctx))
			if err != nil {
				fail()
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				fail()
				return
			}
			received, readErr := io.Copy(io.Discard, io.LimitReader(resp.Body, int64(bytesPerStream)+1))
			if readErr != nil || received != int64(bytesPerStream) {
				fail()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()
	if errs > 0 {
		return 0, fmt.Errorf("%d/%d streams failed", errs, n)
	}
	// Payload/status validation is the authority on success. A duration floor
	// discarded valid 6 MiB governor samples above about 503 Mbps; pacing
	// confirmation belongs to the keeper's separate control response.
	if elapsed <= 0 {
		return 0, fmt.Errorf("non-positive sample duration")
	}
	totalBytes := int64(n) * int64(bytesPerStream)
	return float64(totalBytes*8) / elapsed / 1e6, nil
}

// A redirect is not a measurement of the selected node/transport. Copy the
// client so callers can continue using their original redirect policy.
func fixedMeasurementClient(client *http.Client) *http.Client {
	measurementClient := *client
	measurementClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &measurementClient
}
