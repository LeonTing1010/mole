package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Quality/what-x-what. Why: complete fast downloads must reach the governor;
// a 6 MiB sample takes under 100 ms above approximately 503 Mbps.
func TestBulkAcceptsCompleteSub100MillisecondSamples(t *testing.T) {
	const size = 64 << 10
	client := &http.Client{Transport: bulkSpeedTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(strings.Repeat("x", size)))}, nil
	})}
	rate, err := bulkConcurrent(context.Background(), client, "http://sample.invalid", 8, size)
	if err != nil || rate <= 0 {
		t.Fatalf("complete fast download discarded: rate=%v err=%v", rate, err)
	}
}

type bulkSpeedTransport func(*http.Request) (*http.Response, error)

func (f bulkSpeedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Safety/what. Why: accepting fast samples must not restore the old false-throughput bug.
func TestFastBulkStillRejectsFailedOrIncompletePayloads(t *testing.T) {
	const size = 1024
	for _, mode := range []string{"http-error", "short", "long", "read-error", "dial-error"} {
		t.Run(mode, func(t *testing.T) {
			client := &http.Client{Transport: bulkSpeedTransport(func(*http.Request) (*http.Response, error) {
				if mode == "dial-error" {
					return nil, fmt.Errorf("dial failed")
				}
				status, length := 200, size
				if mode == "http-error" {
					status = 503
				}
				if mode == "short" {
					length--
				}
				if mode == "long" {
					length++
				}
				var reader io.Reader = strings.NewReader(strings.Repeat("x", length))
				if mode == "read-error" {
					reader = bulkBrokenReader{}
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(reader)}, nil
			})}
			if rate, err := bulkConcurrent(context.Background(), client, "http://sample.invalid", 8, size); err == nil || rate != 0 {
				t.Fatalf("%s qualified: rate=%v err=%v", mode, rate, err)
			}
		})
	}
}

type bulkBrokenReader struct{}

func (bulkBrokenReader) Read([]byte) (int, error) { return 0, fmt.Errorf("body interrupted") }

// An invalid sample cannot justify any rate change. Its remaining streams
// must stop before the caller's deadline, even if one is stuck in a dial.
func TestBulkFailureCancelsSiblingStreams(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	stopped := make(chan struct{})
	var bodyRead atomic.Bool
	client := &http.Client{Transport: bulkSpeedTransport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			<-entered
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(bulkUnexpectedReader{&bodyRead})}, nil
		}
		close(entered)
		<-r.Context().Done()
		close(stopped)
		return nil, r.Context().Err()
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rate, err := bulkConcurrent(ctx, client, "http://sample.invalid", 2, 1024)
	if err == nil || rate != 0 || ctx.Err() != nil || bodyRead.Load() {
		t.Fatalf("failed sample not aborted: rate=%v err=%v parent=%v bodyRead=%v", rate, err, ctx.Err(), bodyRead.Load())
	}
	select {
	case <-stopped:
	default:
		t.Fatal("measurement returned before sibling stopped")
	}
}

type bulkUnexpectedReader struct{ read *atomic.Bool }

func (r bulkUnexpectedReader) Read([]byte) (int, error) {
	r.read.Store(true)
	return 0, io.EOF
}

func TestBulkDoesNotFollowRedirect(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		fmt.Fprint(w, strings.Repeat("x", 1024))
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()
	rate, err := bulkConcurrent(context.Background(), source.Client(), source.URL, 1, 1024)
	if err == nil || rate != 0 || redirected.Load() != 0 {
		t.Fatalf("redirect accepted: rate=%v err=%v redirected=%d", rate, err, redirected.Load())
	}
}
