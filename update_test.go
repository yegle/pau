package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSelectUpdatedContainersForTarget(t *testing.T) {
	oldID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	target := PullTarget{
		Image: "docker.io/library/nginx:latest",
		Containers: []ContainerInfo{
			{ID: "1", Name: "nginx-old", Unit: "nginx-old.service", Image: "docker.io/library/nginx:latest", ImageID: oldID, Policy: "registry"},
			{ID: "2", Name: "nginx-already-new", Unit: "nginx-new.service", Image: "docker.io/library/nginx:latest", ImageID: newID, Policy: "registry"},
		},
	}

	t.Run("StatePulled with mixed stale and matching ImageIDs", func(t *testing.T) {
		snap := PullSnapshot{State: StatePulled, PulledImageID: newID}
		got := selectUpdatedContainersForTarget(target, snap)
		if len(got) != 1 || got[0].Unit != "nginx-old.service" {
			t.Fatalf("expected only nginx-old.service to be updated, got %+v", got)
		}
	})

	t.Run("StateUpToDate returns empty slice", func(t *testing.T) {
		snap := PullSnapshot{State: StateUpToDate, PulledImageID: oldID}
		got := selectUpdatedContainersForTarget(target, snap)
		if len(got) != 0 {
			t.Fatalf("expected no containers for StateUpToDate, got %+v", got)
		}
	})

	t.Run("StatePulled with empty PulledImageID selects all containers", func(t *testing.T) {
		snap := PullSnapshot{State: StatePulled, PulledImageID: ""}
		got := selectUpdatedContainersForTarget(target, snap)
		if len(got) != 2 {
			t.Fatalf("expected all 2 containers to be selected when PulledImageID is empty, got %+v", got)
		}
	})
}

func TestUnitUpdaterConcurrentAndRollback(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "systemctl.log")
	failFlag := filepath.Join(dir, "failed-once")

	fakeSystemctl := filepath.Join(dir, "systemctl")
	systemctlScript := `#!/bin/sh
echo "$@" >> "` + logFile + `"
if [ "$2" = "bad.service" ] && [ ! -f "` + failFlag + `" ]; then
  touch "` + failFlag + `"
  echo "unit failed to start" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(fakeSystemctl, []byte(systemctlScript), 0o755); err != nil {
		t.Fatalf("writing fake systemctl: %v", err)
	}

	podmanLog := filepath.Join(dir, "podman.log")
	fakePodman := filepath.Join(dir, "podman")
	podmanScript := `#!/bin/sh
echo "$@" >> "` + podmanLog + `"
exit 0
`
	if err := os.WriteFile(fakePodman, []byte(podmanScript), 0o755); err != nil {
		t.Fatalf("writing fake podman: %v", err)
	}

	u := newUnitUpdater(config{
		podmanBin:    fakePodman,
		systemctlBin: fakeSystemctl,
		rollback:     true,
	})

	var wg sync.WaitGroup
	wg.Go(func() {
		failed, errMsg := u.UpdateContainers(context.Background(), []ContainerInfo{
			{ID: "1111111111111111", Name: "good", Unit: "good.service", Image: "nginx:latest", ImageID: "old1", Policy: "registry"},
		})
		if failed || errMsg != "" {
			t.Errorf("expected good.service to succeed, got failed=%v errMsg=%q", failed, errMsg)
		}
	})
	wg.Go(func() {
		failed, errMsg := u.UpdateContainers(context.Background(), []ContainerInfo{
			{ID: "2222222222222222", Name: "bad", Unit: "bad.service", Image: "app:latest", ImageID: "old2", Policy: "registry"},
		})
		if !failed || !strings.Contains(errMsg, "rolled back") {
			t.Errorf("expected bad.service to fail and roll back, got failed=%v errMsg=%q", failed, errMsg)
		}
	})
	wg.Wait()

	if !u.Failed() {
		t.Fatalf("expected updater.Failed() == true")
	}
	reports := u.Reports()
	if len(reports) != 2 {
		t.Fatalf("expected 2 reports, got %+v", reports)
	}
	if reports[0].Unit != "bad.service" || reports[0].Updated != "rolled back" {
		t.Errorf("unexpected report[0]: %+v", reports[0])
	}
	if reports[1].Unit != "good.service" || reports[1].Updated != "true" {
		t.Errorf("unexpected report[1]: %+v", reports[1])
	}
	rawTag, err := os.ReadFile(podmanLog)
	if err != nil || !strings.Contains(string(rawTag), "tag old2 app:latest") {
		t.Fatalf("expected rollback podman tag call, got %q (err=%v)", string(rawTag), err)
	}
	errs := u.Errors()
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "error restarting unit bad.service") {
		t.Fatalf("expected buffered restart error for bad.service in u.Errors(), got %v", errs)
	}

	t.Run("rollback=false returns restart failed error", func(t *testing.T) {
		subDir := t.TempDir()
		failSys := filepath.Join(subDir, "systemctl")
		if err := os.WriteFile(failSys, []byte("#!/bin/sh\necho 'boom' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}
		uNoRB := newUnitUpdater(config{
			podmanBin:    fakePodman,
			systemctlBin: failSys,
			rollback:     false,
		})
		failed, errMsg := uNoRB.UpdateContainers(context.Background(), []ContainerInfo{
			{ID: "3333333333333333", Name: "norb", Unit: "norb.service", Image: "app:latest", ImageID: "old3", Policy: "registry"},
		})
		if !failed || !strings.HasPrefix(errMsg, "restart failed: ") {
			t.Fatalf("expected failed=true with 'restart failed: ' prefix, got failed=%v errMsg=%q", failed, errMsg)
		}
		reps := uNoRB.Reports()
		if len(reps) != 1 || reps[0].Updated != "failed" {
			t.Fatalf("expected single failed report, got %+v", reps)
		}
		if len(uNoRB.Errors()) == 0 {
			t.Fatalf("expected buffered error line in uNoRB.Errors()")
		}
	})

	t.Run("rollback failure returns restart and rollback failed", func(t *testing.T) {
		subDir := t.TempDir()
		alwaysFailSys := filepath.Join(subDir, "systemctl")
		if err := os.WriteFile(alwaysFailSys, []byte("#!/bin/sh\necho 'still broken' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}
		uFailRB := newUnitUpdater(config{
			podmanBin:    fakePodman,
			systemctlBin: alwaysFailSys,
			rollback:     true,
		})
		failed, errMsg := uFailRB.UpdateContainers(context.Background(), []ContainerInfo{
			{ID: "4444444444444444", Name: "failrb", Unit: "failrb.service", Image: "app:latest", ImageID: "old4", Policy: "registry"},
		})
		if !failed || errMsg != "restart and rollback failed" {
			t.Fatalf("expected 'restart and rollback failed', got failed=%v errMsg=%q", failed, errMsg)
		}
		reps := uFailRB.Reports()
		if len(reps) != 1 || reps[0].Updated != "failed" {
			t.Fatalf("expected single failed report, got %+v", reps)
		}
		joined := strings.Join(uFailRB.Errors(), "\n")
		if !strings.Contains(joined, "error restarting unit failrb.service") ||
			!strings.Contains(joined, "error restarting unit failrb.service during rollback") {
			t.Fatalf("expected both restart and rollback error lines, got %q", joined)
		}
	})

	t.Run("mid-restart cancellation skips rollbackUnit", func(t *testing.T) {
		subDir := t.TempDir()
		startedFile := filepath.Join(subDir, "started")
		rbPodmanLog := filepath.Join(subDir, "podman.log")
		slowSys := filepath.Join(subDir, "systemctl")
		slowScript := "#!/bin/sh\ntouch \"" + startedFile + "\"\nexec sleep 10\n"
		if err := os.WriteFile(slowSys, []byte(slowScript), 0o755); err != nil {
			t.Fatalf("writing slow systemctl: %v", err)
		}
		rbPodman := filepath.Join(subDir, "podman")
		if err := os.WriteFile(rbPodman, []byte("#!/bin/sh\necho \"$@\" >> \""+rbPodmanLog+"\"\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("writing fake podman: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for {
				if _, err := os.Stat(startedFile); err == nil {
					cancel()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()

		uCancel := newUnitUpdater(config{
			podmanBin:    rbPodman,
			systemctlBin: slowSys,
			rollback:     true,
		})
		failed, errMsg := uCancel.UpdateContainers(ctx, []ContainerInfo{
			{ID: "5555555555555555", Name: "slow", Unit: "slow.service", Image: "app:latest", ImageID: "old5", Policy: "registry"},
		})
		if !failed || !strings.HasPrefix(errMsg, "restart failed: ") {
			t.Fatalf("expected failed=true with 'restart failed: ' prefix on cancel, got failed=%v errMsg=%q", failed, errMsg)
		}
		reps := uCancel.Reports()
		if len(reps) != 1 || reps[0].Updated != "failed" {
			t.Fatalf("expected Updated=='failed' on mid-restart cancel, got %+v", reps)
		}
		if raw, err := os.ReadFile(rbPodmanLog); err == nil && len(raw) > 0 {
			t.Fatalf("expected rollbackUnit to be skipped on cancel, but podman was invoked: %q", string(raw))
		}
	})

	t.Run("already-canceled ctx skips unstarted units without spurious errors", func(t *testing.T) {
		subDir := t.TempDir()
		neverLog := filepath.Join(subDir, "systemctl.log")
		neverSys := filepath.Join(subDir, "systemctl")
		if err := os.WriteFile(neverSys, []byte("#!/bin/sh\necho \"$@\" >> \""+neverLog+"\"\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		uPreCancel := newUnitUpdater(config{
			podmanBin:    fakePodman,
			systemctlBin: neverSys,
			rollback:     true,
		})
		failed, errMsg := uPreCancel.UpdateContainers(ctx, []ContainerInfo{
			{ID: "6666666666666666", Name: "skip", Unit: "skip.service", Image: "app:latest", ImageID: "old6", Policy: "registry"},
		})
		if failed || errMsg != "" {
			t.Fatalf("expected no failure for already-canceled ctx, got failed=%v errMsg=%q", failed, errMsg)
		}
		if len(uPreCancel.Reports()) != 0 {
			t.Fatalf("expected no reports for already-canceled ctx, got %+v", uPreCancel.Reports())
		}
		if len(uPreCancel.Errors()) != 0 {
			t.Fatalf("expected no buffered errors for already-canceled ctx, got %v", uPreCancel.Errors())
		}
		if raw, err := os.ReadFile(neverLog); err == nil && len(raw) > 0 {
			t.Fatalf("expected systemctl not to be called for already-canceled ctx, got %q", string(raw))
		}
	})
}

func TestPrintUpdateReports(t *testing.T) {
	sample := []updateReport{
		{
			Unit:      "nginx.service",
			Container: "111111111111 (nginx)",
			Image:     "docker.io/library/nginx:latest",
			Policy:    "registry",
			Updated:   "true",
		},
	}

	t.Run("nil slice in json mode encodes as empty array", func(t *testing.T) {
		var buf bytes.Buffer
		if err := printUpdateReports(&buf, nil, "json"); err != nil {
			t.Fatalf("printUpdateReports(nil, json) unexpected error: %v", err)
		}
		if buf.String() != "[]\n" {
			t.Fatalf("got %q, want %q", buf.String(), "[]\n")
		}
	})

	t.Run("empty slice in json mode encodes as empty array", func(t *testing.T) {
		var buf bytes.Buffer
		if err := printUpdateReports(&buf, []updateReport{}, "json"); err != nil {
			t.Fatalf("printUpdateReports([], json) unexpected error: %v", err)
		}
		if buf.String() != "[]\n" {
			t.Fatalf("got %q, want %q", buf.String(), "[]\n")
		}
	})

	t.Run("non-empty json round-trips", func(t *testing.T) {
		var buf bytes.Buffer
		if err := printUpdateReports(&buf, sample, "JSON"); err != nil {
			t.Fatalf("printUpdateReports(sample, JSON) unexpected error: %v", err)
		}
		var got []updateReport
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON output %q: %v", buf.String(), err)
		}
		if !slices.Equal(got, sample) {
			t.Fatalf("got %+v, want %+v", got, sample)
		}
	})

	t.Run("table outputs aligned columns", func(t *testing.T) {
		var buf bytes.Buffer
		if err := printUpdateReports(&buf, sample, "table"); err != nil {
			t.Fatalf("printUpdateReports(sample, table) unexpected error: %v", err)
		}
		lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines (header + row), got %d:\n%s", len(lines), buf.String())
		}
		for _, col := range []string{"UNIT", "CONTAINER", "IMAGE", "POLICY", "UPDATED"} {
			if !strings.Contains(lines[0], col) {
				t.Fatalf("expected header column %q in %q", col, lines[0])
			}
		}
		if !strings.Contains(lines[1], "nginx.service") || !strings.Contains(lines[1], "docker.io/library/nginx:latest") {
			t.Fatalf("unexpected table row: %q", lines[1])
		}
	})

	t.Run("invalid format returns error", func(t *testing.T) {
		var buf bytes.Buffer
		if err := printUpdateReports(&buf, sample, "yaml"); err == nil {
			t.Fatalf("expected error for unsupported format yaml, got nil (out=%q)", buf.String())
		}
		if err := printUpdateReports(&buf, sample, ""); err == nil {
			t.Fatalf("expected error for empty format, got nil (out=%q)", buf.String())
		}
	})
}
