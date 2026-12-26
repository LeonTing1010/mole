package config

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Check candidate protocols against the real engine without a TUN, external
// host, downloaded credentials, or a change to the user's active selector.
// Only the server side can map the test-net destination to the echo service.
func TestCandidateTransportsLoopback(t *testing.T) {
	bin, err := exec.LookPath("sing-box")
	if err != nil {
		t.Skip("sing-box unavailable")
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if _, err := io.Copy(w, io.LimitReader(r.Body, 1<<20)); err != nil {
			t.Error(err)
		}
	}))
	defer origin.Close()
	for _, kind := range []string{"wireguard", "tuic"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "wireguard" {
				tags, err := exec.Command(bin, "version").Output()
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(tags, []byte("with_wireguard")) {
					t.Skip("engine built without WireGuard")
				}
			}
			const loop = "127.0.0.1"
			const dest = "192.0.2.80"
			udp, err := net.ListenPacket("udp4", loop+":0")
			if err != nil {
				t.Fatal(err)
			}
			port := udp.LocalAddr().(*net.UDPAddr).Port
			defer udp.Close()
			listener, err := net.Listen("tcp4", loop+":0")
			if err != nil {
				t.Fatal(err)
			}
			ingress := listener.Addr().(*net.TCPAddr).Port
			defer listener.Close()
			type obj = map[string]any
			in := []obj{{"type": "direct", "tag": "app", "listen": loop, "listen_port": ingress, "override_address": dest, "override_port": 80, "network": "tcp"}}
			out := []obj{{"type": "direct", "tag": "origin"}, {"type": "selector", "tag": "proxy", "outbounds": []string{"client"}}}
			cfg := obj{"log": obj{"level": "error"}, "route": obj{"rules": []obj{
				{"inbound": "app", "outbound": "proxy"},
				{"inbound": "node", "ip_cidr": dest + "/32", "port": 80, "action": "route", "override_address": loop, "override_port": origin.Listener.Addr().(*net.TCPAddr).Port, "outbound": "origin"},
				{"action": "reject"},
			}}}
			if kind == "wireguard" {
				key := func() (string, string) {
					k, err := ecdh.X25519().GenerateKey(rand.Reader)
					if err != nil {
						t.Fatal(err)
					}
					return base64.StdEncoding.EncodeToString(k.Bytes()), base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
				}
				a, ap := key()
				b, bp := key()
				cfg["endpoints"] = []obj{
					{"type": kind, "tag": "client", "system": false, "address": []string{"192.0.2.2/32"}, "private_key": a,
						"peers": []obj{{"address": loop, "port": port, "public_key": bp, "allowed_ips": []string{dest + "/32"}}}},
					{"type": kind, "tag": "node", "system": false, "listen_port": port, "address": []string{"192.0.2.1/32"}, "private_key": b,
						"peers": []obj{{"public_key": ap, "allowed_ips": []string{"192.0.2.2/32"}}}},
				}
			} else {
				tls := httptest.NewTLSServer(nil)
				der, err := x509.MarshalPKCS8PrivateKey(tls.TLS.Certificates[0].PrivateKey)
				cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.TLS.Certificates[0].Certificate[0]}))
				tls.Close()
				if err != nil {
					t.Fatal(err)
				}
				key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
				id := "eec68620-1b98-4fba-90dd-d71211908897"
				pass := rand.Text()
				in = append(in, obj{"type": kind, "tag": "node", "listen": loop, "listen_port": port, "congestion_control": "bbr",
					"users": []obj{{"uuid": id, "password": pass}}, "tls": obj{"enabled": true, "certificate": cert, "key": key}})
				out = append(out, obj{"type": kind, "tag": "client", "server": loop, "server_port": port, "uuid": id, "password": pass,
					"congestion_control": "bbr", "tls": obj{"enabled": true, "server_name": "example.com", "certificate": cert}})
			}
			cfg["inbounds"], cfg["outbounds"] = in, out
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			engine := exec.CommandContext(ctx, bin, "run", "-c", "stdin")
			engine.Stdin = bytes.NewReader(data)
			var logs bytes.Buffer
			engine.Stdout, engine.Stderr = &logs, &logs
			listener.Close()
			udp.Close()
			if err := engine.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cancel()
				engine.Wait()
				if t.Failed() {
					t.Log(strings.TrimSpace(logs.String()))
				}
			}()
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 4 * time.Second}
			payload := make([]byte, 256<<10)
			rand.Read(payload)
			url := fmt.Sprintf("http://%s:%d/echo", loop, ingress)
			for until := time.Now().Add(3 * time.Second); ; {
				resp, err := client.Post(url, "application/octet-stream", bytes.NewReader(payload))
				if err != nil {
					if time.Now().After(until) {
						t.Fatal(err)
					}
					time.Sleep(30 * time.Millisecond)
					continue
				}
				body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(payload))+1))
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || !bytes.Equal(payload, body) {
					t.Fatalf("echo status=%d bytes=%d err=%v", resp.StatusCode, len(body), err)
				}
				break
			}
		})
	}
}
