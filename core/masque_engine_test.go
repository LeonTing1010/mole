package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
	bolt "github.com/sagernet/bbolt"
)

// Why: neither a version string nor an endpoint in an arbitrary config
// authorizes executing an unknown beta under the root supervisor.
func TestMasqueEngineIsSeparateAndPinned(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if validateEngineVersion("sing-box version 1.15.0-beta.7\n") == nil {
		t.Fatal("legacy contract widened")
	}
	marker := filepath.Join(utils.MoleDir(), "unexpected")
	exe := MasqueEnginePath()
	if filepath.Base(exe) != "sing-box" || filepath.Dir(exe) == utils.BinDir() {
		t.Fatal("legacy path collision")
	}
	if err := os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\ntouch "+marker+"\necho 'sing-box version 1.15.0-beta.7'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := QualifiedMasqueEngine(); err == nil {
		t.Fatal("untrusted binary accepted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("untrusted binary ran")
	}
}

// Why: the new allocator owns its metadata. A previous session cannot
// restore MASQUE or the main leg ahead of a fresh readiness gate.
func TestMasqueCachePreservesAllocatorAndExternalGroups(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := MasqueCachePath()
	if path == filepath.Join(utils.MoleDir(), "sing-box-cache.db") {
		t.Fatal("caches overlap")
	}
	open := func() *bolt.DB {
		db, e := bolt.Open(path, 0600, nil)
		if e != nil {
			t.Fatal(e)
		}
		return db
	}
	db := open()
	if e := db.Update(func(tx *bolt.Tx) error {
		for _, b := range []string{"fakeip_address", "selected"} {
			bucket, e := tx.CreateBucket([]byte(b))
			if e != nil {
				return e
			}
			for _, key := range []string{MasqueSelector, ProxySelectorTag, Hy2ProbeSelectorTag, WebSelector, "foreign", "fakeip_metadata"} {
				if e = bucket.Put([]byte(key), []byte("beta-state")); e != nil {
					return e
				}
			}
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	db.Close()
	if e := resetMasqueSelectors(); e != nil {
		t.Fatal(e)
	}
	db = open()
	defer db.Close()
	if e := db.View(func(tx *bolt.Tx) error {
		for _, key := range []string{MasqueSelector, ProxySelectorTag, Hy2ProbeSelectorTag, WebSelector} {
			if tx.Bucket([]byte("selected")).Get([]byte(key)) != nil {
				t.Errorf("restored %s", key)
			}
		}
		if string(tx.Bucket([]byte("selected")).Get([]byte("foreign"))) != "beta-state" || string(tx.Bucket([]byte("fakeip_address")).Get([]byte("fakeip_metadata"))) != "beta-state" {
			t.Fatal("unrelated records modified")
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
}

// Why: the exact beta owns selector persistence. Prove the unsafe restart
// on its own database first, then reset it and repeat the same launch.
func TestMasqueActualSelectorRestart(t *testing.T) {
	bin, err := QualifiedMasqueEngine()
	if os.IsNotExist(err) {
		t.Skip("optional engine unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	run := func(want string, selectIP bool) {
		t.Helper()
		api, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := api.Addr().String()
		cfg := map[string]any{
			"outbounds": []any{
				map[string]any{"type": "block", "tag": ProxySelectorTag},
				map[string]any{"type": "block", "tag": MasqueEndpoint},
				map[string]any{"type": "selector", "tag": MasqueSelector, "outbounds": []string{ProxySelectorTag, MasqueEndpoint}, "default": ProxySelectorTag},
			},
			"experimental": map[string]any{
				"cache_file": map[string]any{"enabled": true, "path": MasqueCachePath(), "store_fakeip": true},
				"clash_api":  map[string]string{"external_controller": addr},
			},
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		proc := exec.CommandContext(ctx, bin, "run", "-c", "stdin")
		proc.Stdin = bytes.NewReader(data)
		api.Close()
		if err = proc.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			proc.Process.Signal(os.Interrupt)
			if err := proc.Wait(); err != nil {
				t.Error(err)
			}
		}()
		clash := NewClashClient(addr)
		s := Supervisor{clash: clash}
		if err = s.waitClashReady(ctx, 3*time.Second); err != nil {
			t.Fatal(err)
		}
		if got, err := clash.Selection(MasqueSelector); err != nil || got != want {
			t.Fatalf("want %s, got %s %v", want, got, err)
		}
		if selectIP {
			if err = clash.SelectProxy(MasqueSelector, MasqueEndpoint); err != nil {
				t.Fatal(err)
			}
		}
	}
	run(ProxySelectorTag, true)
	run(MasqueEndpoint, false)
	if err = resetMasqueSelectors(); err != nil {
		t.Fatal(err)
	}
	run(ProxySelectorTag, false)
}
