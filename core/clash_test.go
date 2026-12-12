package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Selection is what lets the scheduler notice that `mole ceiling` moved the
// selector out from under it. Its whole value is being a fact about the tunnel,
// so a response it cannot read must be an error rather than an empty string
// that would silently read as "the selector points nowhere" and trigger a
// re-select every tick.
func TestSelectionReadsTheLiveMember(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxies/proxy" {
			t.Errorf("asked for %s, want /proxies/proxy", r.URL.Path)
		}
		w.Write([]byte(`{"type":"Selector","now":"proxy-bw-30","all":["proxy-bw-12","proxy-bw-30"]}`))
	}))
	defer srv.Close()

	got, err := NewClashClient(srv.Listener.Addr().String()).Selection(ProxySelectorTag)
	if err != nil {
		t.Fatalf("Selection: %v", err)
	}
	if got != "proxy-bw-30" {
		t.Errorf("Selection = %q, want proxy-bw-30", got)
	}
}

func TestSelectionRejectsAnAnswerItCannotUse(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"no now field": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"type":"Selector"}`))
		},
		"not found": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		},
		"not json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`<html>`))
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			got, err := NewClashClient(srv.Listener.Addr().String()).Selection(ProxySelectorTag)
			if err == nil {
				t.Errorf("Selection returned %q with no error; the scheduler would treat that as the live member", got)
			}
		})
	}
}

func TestAutomaticSelectorCommitAcknowledgement(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes.Add(1)
				var body struct{ Name string }
				if r.Method != http.MethodPut || r.URL.Path != "/proxies/proxy" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body.Name != "proxy-reality" {
					t.Error("unexpected selector commit")
				}
				w.WriteHeader(code)
			}))
			defer srv.Close()
			err := NewClashClient(srv.Listener.Addr().String()).selectAutomaticProxy(context.Background(), "proxy-reality")
			if (err == nil) != (code == http.StatusNoContent) || writes.Load() != 1 {
				t.Fatalf("status=%d writes=%d err=%v", code, writes.Load(), err)
			}
		})
	}
}

func TestAutomaticSelectorTimeoutDoesNotCertifyAnAmbiguousWrite(t *testing.T) {
	var writes atomic.Int32
	var selected atomic.Value
	selected.Store("proxy-reality")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]string{"now": selected.Load().(string)})
			return
		}
		writes.Add(1)
		var body struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		// The server applied the route but its acknowledgement is lost.
		selected.Store(body.Name)
		<-r.Context().Done()
	}))
	defer srv.Close()
	client := NewClashClient(srv.Listener.Addr().String())
	start := time.Now()
	err := client.selectAutomaticProxy(context.Background(), "proxy-bw-400")
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || elapsed > 3*time.Second || writes.Load() != 1 {
		t.Fatalf("err=%v elapsed=%v writes=%d", err, elapsed, writes.Load())
	}
	live, err := client.Selection(ProxySelectorTag)
	if err != nil || live != "proxy-bw-400" {
		t.Fatalf("ambiguous write must be observable via live selection: %s %v", live, err)
	}
	t.Logf("automatic commit returned after %v", elapsed)
}

func TestAutomaticSelectorHonorsParentCancellation(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := NewClashClient(srv.Listener.Addr().String()).selectAutomaticProxy(ctx, "proxy-reality")
	if !errors.Is(err, context.Canceled) || writes.Load() != 0 {
		t.Fatalf("canceled commit: err=%v writes=%d", err, writes.Load())
	}
}
