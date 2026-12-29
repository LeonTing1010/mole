package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	bolt "github.com/sagernet/bbolt"
)

// Why: a selector read after the first tick cannot reveal which session a
// long-lived request actually opened. Exercise sing-box itself, with stale
// selections and loopback-only marker backends, before any API write.
func TestFirstConnectionAfterStaleSelection(t *testing.T) {
	bin, err := exec.LookPath("sing-box")
	if err != nil {
		t.Skip("requires sing-box")
	}
	path, cache := recoveryFixture(t, "stale")
	type obj = map[string]any
	marker := func(tag string) obj {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "CONNECT" {
				t.Error("unexpected method")
				return
			}
			c, rw, e := w.(http.Hijacker).Hijack()
			if e != nil {
				t.Error(e)
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			fmt.Fprint(rw, "HTTP/1.1 200 OK\r\n\r\n")
			rw.Flush()
			if b, e := rw.ReadByte(); e == nil && b == '?' {
				fmt.Fprintln(rw, tag)
				rw.Flush()
			}
		}))
		t.Cleanup(proxy.Close)
		return obj{"type": "http", "tag": tag, "server": "127.0.0.1", "server_port": proxy.Listener.Addr().(*net.TCPAddr).Port}
	}
	current, prior, web := NativeMember(100, true), RealityLegTag, "web-session"
	members := []string{current, prior}
	outs := []obj{
		{"type": "selector", "tag": ProxySelectorTag, "default": current, "outbounds": members},
		{"type": "selector", "tag": Hy2ProbeSelectorTag, "default": current, "outbounds": members},
		{"type": "selector", "tag": WebSelector, "default": web, "outbounds": []string{ProxySelectorTag, web}},
		marker(current), marker(prior), marker(web),
	}
	var ins, rules []obj
	addrs := map[string]string{}
	var held []net.Listener
	for _, group := range []string{ProxySelectorTag, Hy2ProbeSelectorTag, WebSelector} {
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		held = append(held, l)
		addrs[group] = l.Addr().String()
		ins = append(ins, obj{"type": "direct", "tag": "app-" + group, "listen": "127.0.0.1", "listen_port": l.Addr().(*net.TCPAddr).Port, "override_address": "127.0.0.1", "override_port": 1})
		rules = append(rules, obj{"inbound": []string{"app-" + group}, "action": "route", "outbound": group})
	}
	for _, l := range held {
		l.Close()
	}
	data, err := json.Marshal(obj{
		"log":          obj{"level": "error"},
		"dns":          obj{"servers": []obj{{"type": "fakeip", "tag": "fake", "inet4_range": "198.18.0.0/15"}, {"type": "hosts", "tag": "hosts"}}, "final": "hosts"},
		"experimental": obj{"cache_file": obj{"enabled": true, "store_fakeip": true, "path": cache}},
		"inbounds":     ins, "outbounds": outs, "route": obj{"rules": rules, "final": ProxySelectorTag},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = checkEngineConfig(bin, path); err != nil {
		t.Fatal(err)
	}
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepare=%t", reset), func(t *testing.T) {
			db, e := bolt.Open(cache, 0600, &bolt.Options{Timeout: time.Second})
			if e != nil {
				t.Fatal(e)
			}
			e = db.Update(func(tx *bolt.Tx) error {
				bucket, err := tx.CreateBucketIfNotExists([]byte("selected"))
				if err != nil {
					return err
				}
				for k, v := range map[string]string{ProxySelectorTag: prior, Hy2ProbeSelectorTag: prior, WebSelector: ProxySelectorTag} {
					if err = bucket.Put([]byte(k), []byte(v)); err != nil {
						return err
					}
				}
				return nil
			})
			db.Close()
			if e != nil {
				t.Fatal(e)
			}
			if reset {
				if e := recoverFakeIPCache(path); e != nil {
					t.Fatal(e)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			var log bytes.Buffer
			p := exec.CommandContext(ctx, bin, "run", "-c", path)
			p.Env = engineEnv()
			p.Stdout, p.Stderr = &log, &log
			if e = p.Start(); e != nil {
				t.Fatal(e)
			}
			defer func() {
				p.Process.Signal(os.Interrupt)
				p.Wait()
				if t.Failed() {
					t.Log(log.String())
				}
			}()
			for _, group := range []string{ProxySelectorTag, WebSelector, Hy2ProbeSelectorTag} {
				var c net.Conn
				for range 100 {
					c, e = net.DialTimeout("tcp", addrs[group], 30*time.Millisecond)
					if e == nil {
						break
					}
					time.Sleep(15 * time.Millisecond)
				}
				if e != nil {
					t.Fatal(e)
				}
				c.SetDeadline(time.Now().Add(2 * time.Second))
				io.WriteString(c, "?")
				result, e := bufio.NewReader(c).ReadString('\n')
				c.Close()
				want := prior
				if reset {
					want = current
					if group == WebSelector {
						want = web
					}
				}
				if e != nil || strings.TrimSpace(result) != want {
					t.Fatalf("%s first request %q err=%v, want %q", group, result, e, want)
				}
				t.Logf("first %s -> %s", group, want)
			}
		})
	}
}
