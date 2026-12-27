package core

import (
	"testing"
	"time"
)

// Why: Download contention and one noisy minute must not cut upload.
// Recovery requires sustained evidence on the same link. (Quality / latency, P1)
func TestUploadPressure(t *testing.T) {
	var u uploadControl
	now := time.Unix(12345, 0)
	observe := func(kind loadKind, ms int, limited bool) {
		t.Helper()
		u.record(now, kind, ms)
		if u.limited != limited {
			t.Fatalf("kind=%v ms=%v control=%+v", kind, ms, u)
		}
		now = now.Add(time.Minute)
	}
	observe(uploading, 600, false)
	observe(uploading, 600, false)
	observe(idleLink, 100, false)
	observe(uploading, 390, false)
	observe(unknownLoad, 500, false)
	observe(uploading, 400, false)
	observe(uploading, 0, false)
	observe(uploading, 390, false)
	observe(uploading, 400, true)
	for range 4 {
		observe(uploading, 125, true)
	}
	observe(uploading, 120, true)
	observe(uploading, 120, true)
	observe(uploading, 120, false)
	now = now.Add(time.Hour)
	observe(uploading, 500, false)
	observe(uploading, 500, false)
}
func TestUploadWindows(t *testing.T) {
	for _, tc := range []struct {
		up, down uint64
		want     loadKind
	}{
		{0, 0, idleLink}, {65535, 1, unknownLoad}, {1 << 20, 4 << 20, unknownLoad}, {1 << 20, 0, uploading}, {1 << 20, 60 << 10, uploading}, {0, 3 << 20, unknownLoad},
	} {
		if got := classifyTraffic(tc.up, tc.down); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}

// Why: A temporary upload cap must expire after the load has gone away. (Quality / recovery, P1)
func TestUploadResetsAfterQuiet(t *testing.T) {
	now := time.Now()
	u := uploadControl{limited: true, changed: now}
	u.record(now.Add(14*time.Minute), idleLink, 100)
	if !u.limited {
		t.Fatal("cooldown too short")
	}
	u.record(now.Add(15*time.Minute), unknownLoad, 0)
	if !u.limited {
		t.Fatal("failed probe released cap")
	}
	u.record(now.Add(16*time.Minute), idleLink, 125)
	if u.limited {
		t.Fatal("healthy idle link is still limited")
	}
}
