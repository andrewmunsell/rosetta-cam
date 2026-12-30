package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/capture"
)

func TestSimulate(t *testing.T) {
	withoutConfig(t)
	dir := filepath.Join(t.TempDir(), "recordings")
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		if err := run(t.Context(), []string{"simulate", "-out", dir}, &output); err != nil {
			t.Fatalf("%v\n%s", err, &output)
		}
		if !strings.Contains(output.String(), "PASS") {
			t.Fatalf("missing summary:\n%s", &output)
		}
	})
	for _, camera := range []string{"yard", "gate"} {
		video, err := os.Stat(filepath.Join(dir, camera+".mjpeg"))
		if err != nil {
			t.Fatal(err)
		}
		timeline, err := os.ReadFile(filepath.Join(dir, camera+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		seen := make(map[rc.State]bool)
		var size int64
		var prev uint64
		var motion, viewer bool
		for line := range bytes.Lines(timeline) {
			var u capture.Entry
			if err := json.Unmarshal(line, &u); err != nil {
				t.Fatal(err)
			}
			if u.Camera != camera || u.Sequence <= prev || u.Offset != size || u.Size <= 0 {
				t.Fatalf("invalid entry %+v", u)
			}
			seen[u.State] = true
			prev = u.Sequence
			size += int64(u.Size)
			motion = motion || u.Motion
			viewer = viewer || (u.State == rc.Live && !u.Motion && seen[rc.Unavailable])
		}
		if size != video.Size() || !seen[rc.Sleeping] || !seen[rc.Waking] || !seen[rc.Live] {
			t.Fatalf("%s recording incomplete: %v", camera, seen)
		}
		if camera == "yard" && (!motion || !viewer) || camera == "gate" && (motion || seen[rc.Unavailable]) {
			t.Fatalf("%s: motion=%t live after outage=%t", camera, motion, viewer)
		}
	}
}

func TestSimulationCanceled(t *testing.T) {
	withoutConfig(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := run(ctx, []string{"simulate"}, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v", err)
		}
	})
}

func TestUsage(t *testing.T) {
	withoutConfig(t)
	for _, args := range [][]string{nil, {"serve"}, {"simulate", "unexpected"}, {"simulate", "-out"}, {"simulate", "-out", t.TempDir()}} {
		if err := run(t.Context(), args, io.Discard); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	for _, args := range [][]string{{"-h"}, {"simulate", "--help"}} {
		var output bytes.Buffer
		if err := run(t.Context(), args, &output); err != nil || !strings.Contains(output.String(), "usage:") {
			t.Errorf("help %q: %s %v", args, &output, err)
		}
	}
}

func withoutConfig(t *testing.T) {
	t.Helper()
	t.Setenv(configEnv, "")
	if err := os.Unsetenv(configEnv); err != nil {
		t.Fatal(err)
	}
}

func TestPairRequiresConfiguredAccount(t *testing.T) {
	t.Setenv(configEnv, "../../examples/eufy.yaml")
	for _, args := range [][]string{
		{"pair"}, {"pair", "eufy"}, {"pair", "unknown", "home"}, {"pair", "eufy", "other"}, {"pair", "eufy", "home", "password"},
	} {
		if err := run(t.Context(), args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestConfigFlag(t *testing.T) {
	withoutConfig(t)
	const path = "../../examples/encoded.yaml"
	if err := run(t.Context(), []string{"validate", "-config", path}, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Setenv(configEnv, "missing.yaml")
	if err := run(t.Context(), []string{"validate", "-config", path}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"run", "-config", "missing.yaml"}, {"simulate", "-config="}} {
		if err := run(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "-config") {
			t.Errorf("unexpected result for %q: %v", args, err)
		}
	}
}
