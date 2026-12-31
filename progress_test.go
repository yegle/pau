package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPullParserProgressAndDone(t *testing.T) {
	p := newPullParser()
	now := time.Now()

	p.Feed([]byte("Trying to pull docker.io/library/nginx:latest...\r\n"))
	p.Feed([]byte("Getting image source signatures\r\n"))
	p.Feed([]byte("Copying blob 111111111111 skipped: already exists\r\n"))
	p.Feed([]byte("\x1b[2KCopying blob 222222222222 [====>     ] 10.0MiB / 20.0MiB | 5.0 MiB/s\r"))
	p.Feed([]byte("\x1b[2KCopying blob 333333333333 [=>        ] 5.0MiB / 10.0MiB | 2.5 MiB/s\r"))

	snap := p.Snapshot(StateRunning, now, time.Time{})
	if snap.Stage != "Downloading" {
		t.Fatalf("expected stage Downloading, got %q", snap.Stage)
	}
	if snap.SkippedBlobs != 1 || snap.TotalBlobs != 3 {
		t.Fatalf("expected 1 skipped / 3 total blobs, got %d / %d", snap.SkippedBlobs, snap.TotalBlobs)
	}
	const mib = 1 << 20
	if snap.CurrentBytes != 15*mib || snap.TotalBytes != 30*mib {
		t.Fatalf("expected 15MiB / 30MiB, got %d / %d", snap.CurrentBytes, snap.TotalBytes)
	}

	p.Feed([]byte("Copying blob 222222222222 done   | \r\n"))
	p.Feed([]byte("Copying blob 333333333333 done   | \r\n"))
	p.Feed([]byte("Copying config 444444444444 done   | \r\n"))
	p.Feed([]byte("Writing manifest to image destination\r\n"))
	p.Feed([]byte("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff\r\n"))
	p.Flush()

	snap = p.Snapshot(StatePulled, now, now.Add(time.Second))
	if snap.CurrentBytes != 30*mib || snap.TotalBytes != 30*mib {
		t.Fatalf("expected 30MiB / 30MiB after done, got %d / %d", snap.CurrentBytes, snap.TotalBytes)
	}
	if snap.PulledImageID != "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" {
		t.Fatalf("unexpected PulledImageID: %q", snap.PulledImageID)
	}
}

func TestIsUpToDate(t *testing.T) {
	oldID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("same ID and skipped blobs", func(t *testing.T) {
		target := PullTarget{
			Image: "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "nginx", Unit: "nginx.service", Image: "docker.io/library/nginx:latest", ImageID: oldID},
			},
		}

		p := newPullParser()
		p.Feed([]byte("Trying to pull docker.io/library/nginx:latest...\n"))
		p.Feed([]byte("Copying blob 111111111111 skipped: already exists\n"))
		p.Feed([]byte(oldID + "\n"))
		p.Flush()

		if !isUpToDate(target, p) {
			t.Fatalf("expected image with same ID and all skipped blobs to be up to date")
		}
	})

	t.Run("different ID with all skipped blobs after aborted run", func(t *testing.T) {
		target := PullTarget{
			Image: "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "nginx", Unit: "nginx.service", Image: "docker.io/library/nginx:latest", ImageID: oldID},
			},
		}

		p := newPullParser()
		p.Feed([]byte("Trying to pull docker.io/library/nginx:latest...\n"))
		p.Feed([]byte("Copying blob 111111111111 skipped: already exists\n"))
		p.Feed([]byte("Copying blob 222222222222 skipped: already exists\n"))
		p.Feed([]byte(newID + "\n"))
		p.Flush()

		if isUpToDate(target, p) {
			t.Fatalf("expected container running old ID to NOT be up to date even when all blobs were skipped")
		}
	})

	t.Run("mixed containers sharing image with skipped blobs", func(t *testing.T) {
		target := PullTarget{
			Image: "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "nginx-new", Unit: "nginx-new.service", Image: "docker.io/library/nginx:latest", ImageID: newID},
				{ID: "2", Name: "nginx-old", Unit: "nginx-old.service", Image: "docker.io/library/nginx:latest", ImageID: oldID},
			},
		}

		p := newPullParser()
		p.Feed([]byte("Copying blob 111111111111 skipped: already exists\n"))
		p.Feed([]byte("sha256:" + newID + "\n"))
		p.Flush()

		if isUpToDate(target, p) {
			t.Fatalf("expected target with one stale container to NOT be up to date")
		}
	})

	t.Run("fallback to skipped blobs when pulled ID is unavailable", func(t *testing.T) {
		target := PullTarget{
			Image: "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "nginx", Unit: "nginx.service", Image: "docker.io/library/nginx:latest", ImageID: oldID},
			},
		}

		p := newPullParser()
		p.Feed([]byte("Copying blob 111111111111 skipped: already exists\n"))
		p.Flush()

		if !isUpToDate(target, p) {
			t.Fatalf("expected fallback to skipped blobs when pulledImageID is empty")
		}
	})
}

func TestRunPullInspectFallbackAfterAbortedUpdate(t *testing.T) {
	oldID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	dir := t.TempDir()
	fakePodman := filepath.Join(dir, "podman")
	script := `#!/bin/sh
if [ "$1" = "pull" ]; then
  echo "Trying to pull docker.io/library/nginx:latest..."
  echo "Copying blob 111111111111 skipped: already exists"
  exit 0
fi
if [ "$1" = "image" ] && [ "$2" = "inspect" ]; then
  echo "sha256:` + newID + `"
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake podman: %v", err)
	}

	target := PullTarget{
		Image: "docker.io/library/nginx:latest",
		Containers: []ContainerInfo{
			{ID: "1", Name: "nginx", Unit: "nginx.service", Image: "docker.io/library/nginx:latest", ImageID: oldID, Policy: "registry"},
		},
	}

	snap := RunPull(context.Background(), fakePodman, target, true, func(PullSnapshot) {})
	if snap.State != StatePulled {
		t.Fatalf("expected StatePulled when local image differs from running container, got %v", snap.State)
	}
	if snap.PulledImageID != newID {
		t.Fatalf("expected PulledImageID %q, got %q", newID, snap.PulledImageID)
	}

	stale, staleIdx, upToDateIdx := partitionTargetContainers(target, snap)
	if len(stale) != 1 || stale[0].Unit != "nginx.service" {
		t.Fatalf("expected nginx.service to be selected for update, got %+v", stale)
	}
	if len(staleIdx) != 1 || staleIdx[0] != 0 || len(upToDateIdx) != 0 {
		t.Fatalf("unexpected indices: staleIdx=%v upToDateIdx=%v", staleIdx, upToDateIdx)
	}
}
