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

func TestPartitionTargetContainers(t *testing.T) {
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
		stale, staleIdx, upToDateIdx := partitionTargetContainers(target, snap)
		if len(stale) != 1 || stale[0].Unit != "nginx-old.service" {
			t.Fatalf("expected only nginx-old.service to be stale, got %+v", stale)
		}
		if !slices.Equal(staleIdx, []int{0}) || !slices.Equal(upToDateIdx, []int{1}) {
			t.Fatalf("got staleIdx=%v upToDateIdx=%v, want [0] [1]", staleIdx, upToDateIdx)
		}
	})

	t.Run("StateUpToDate returns empty slices", func(t *testing.T) {
		snap := PullSnapshot{State: StateUpToDate, PulledImageID: oldID}
		stale, staleIdx, upToDateIdx := partitionTargetContainers(target, snap)
		if len(stale) != 0 || len(staleIdx) != 0 || len(upToDateIdx) != 0 {
			t.Fatalf("expected empty slices for StateUpToDate, got stale=%+v staleIdx=%v upToDateIdx=%v", stale, staleIdx, upToDateIdx)
		}
	})

	t.Run("StatePulled with empty PulledImageID selects all containers", func(t *testing.T) {
		snap := PullSnapshot{State: StatePulled, PulledImageID: ""}
		stale, staleIdx, upToDateIdx := partitionTargetContainers(target, snap)
		if len(stale) != 2 {
			t.Fatalf("expected all 2 containers to be stale when PulledImageID is empty, got %+v", stale)
		}
		if !slices.Equal(staleIdx, []int{0, 1}) || len(upToDateIdx) != 0 {
			t.Fatalf("got staleIdx=%v upToDateIdx=%v, want [0 1] []", staleIdx, upToDateIdx)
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
		var lastState ContainerState
		var lastDetail string
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "1111111111111111", Name: "good", Unit: "good.service", Image: "nginx:latest", ImageID: "old1", Policy: "registry"},
		}, func(_ string, state ContainerState, detail string) {
			lastState, lastDetail = state, detail
		})
		if lastState != ContainerUpdated || lastDetail != "" {
			t.Errorf("expected good.service to succeed, got state=%v detail=%q", lastState, lastDetail)
		}
	})
	wg.Go(func() {
		var lastState ContainerState
		var lastDetail string
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "2222222222222222", Name: "bad", Unit: "bad.service", Image: "app:latest", ImageID: "old2", Policy: "registry"},
		}, func(_ string, state ContainerState, detail string) {
			lastState, lastDetail = state, detail
		})
		if lastState != ContainerError || !strings.Contains(lastDetail, "rolled back") {
			t.Errorf("expected bad.service to fail and roll back, got state=%v detail=%q", lastState, lastDetail)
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
		var lastState ContainerState
		var lastDetail string
		uNoRB.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "3333333333333333", Name: "norb", Unit: "norb.service", Image: "app:latest", ImageID: "old3", Policy: "registry"},
		}, func(_ string, state ContainerState, detail string) {
			lastState, lastDetail = state, detail
		})
		if lastState != ContainerError || !strings.HasPrefix(lastDetail, "restart failed: ") {
			t.Fatalf("expected ContainerError with 'restart failed: ' prefix, got state=%v detail=%q", lastState, lastDetail)
		}
		reps := uNoRB.Reports()
		if len(reps) != 1 || reps[0].Updated != "failed" {
			t.Fatalf("expected single failed report, got %+v", reps)
		}
		if len(uNoRB.Errors()) == 0 {
			t.Fatalf("expected buffered error line in uNoRB.Errors()")
		}
	})

	t.Run("rollback failure returns rollback failed", func(t *testing.T) {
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
		var lastState ContainerState
		var lastDetail string
		uFailRB.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "4444444444444444", Name: "failrb", Unit: "failrb.service", Image: "app:latest", ImageID: "old4", Policy: "registry"},
		}, func(_ string, state ContainerState, detail string) {
			lastState, lastDetail = state, detail
		})
		if lastState != ContainerError || lastDetail != "rollback failed" {
			t.Fatalf("expected ContainerError 'rollback failed', got state=%v detail=%q", lastState, lastDetail)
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
		var lastState ContainerState
		var lastDetail string
		uCancel.UpdateUnits(ctx, []ContainerInfo{
			{ID: "5555555555555555", Name: "slow", Unit: "slow.service", Image: "app:latest", ImageID: "old5", Policy: "registry"},
		}, func(_ string, state ContainerState, detail string) {
			lastState, lastDetail = state, detail
		})
		if lastState != ContainerError || !strings.HasPrefix(lastDetail, "restart failed: ") {
			t.Fatalf("expected ContainerError with 'restart failed: ' prefix on cancel, got state=%v detail=%q", lastState, lastDetail)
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
		called := false
		uPreCancel.UpdateUnits(ctx, []ContainerInfo{
			{ID: "6666666666666666", Name: "skip", Unit: "skip.service", Image: "app:latest", ImageID: "old6", Policy: "registry"},
		}, func(_ string, _ ContainerState, _ string) {
			called = true
		})
		if called || uPreCancel.Failed() {
			t.Fatalf("expected no event or failure for already-canceled ctx, got called=%v failed=%v", called, uPreCancel.Failed())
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

func TestUnitUpdaterUpdateUnits(t *testing.T) {
	type recordedEvent struct {
		unit   string
		state  ContainerState
		detail string
	}

	writeFakePodman := func(t *testing.T, dir string) (string, string) {
		t.Helper()
		logPath := filepath.Join(dir, "podman.log")
		bin := filepath.Join(dir, "podman")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> \""+logPath+"\"\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("writing fake podman: %v", err)
		}
		return bin, logPath
	}

	t.Run("3-unit success sequence", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman, _ := writeFakePodman(t, dir)
		sysLog := filepath.Join(dir, "systemctl.log")
		fakeSys := filepath.Join(dir, "systemctl")
		if err := os.WriteFile(fakeSys, []byte("#!/bin/sh\necho \"$@\" >> \""+sysLog+"\"\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		u := newUnitUpdater(config{podmanBin: fakePodman, systemctlBin: fakeSys, rollback: true})
		var events []recordedEvent
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "3333333333333333", Name: "app-c", Unit: "app-c.service", Image: "app:latest", ImageID: "old", Policy: "registry"},
			{ID: "1111111111111111", Name: "app-a", Unit: "app-a.service", Image: "app:latest", ImageID: "old", Policy: "registry"},
			{ID: "2222222222222222", Name: "app-b", Unit: "app-b.service", Image: "app:latest", ImageID: "old", Policy: "registry"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		wantEvents := []recordedEvent{
			{unit: "app-a.service", state: ContainerRestarting},
			{unit: "app-a.service", state: ContainerUpdated},
			{unit: "app-b.service", state: ContainerRestarting},
			{unit: "app-b.service", state: ContainerUpdated},
			{unit: "app-c.service", state: ContainerRestarting},
			{unit: "app-c.service", state: ContainerUpdated},
		}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("events = %+v, want %+v", events, wantEvents)
		}
		if u.Failed() {
			t.Fatalf("expected Failed()==false")
		}
		reps := u.Reports()
		if len(reps) != 3 {
			t.Fatalf("expected 3 reports, got %+v", reps)
		}
		for _, r := range reps {
			if r.Updated != "true" {
				t.Errorf("expected Updated=='true', got %+v", r)
			}
		}
	})

	t.Run("3-unit shared-image rollback skips remaining sibling", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman, podmanLog := writeFakePodman(t, dir)
		sysLog := filepath.Join(dir, "systemctl.log")
		failFlag := filepath.Join(dir, "failed-once")
		fakeSys := filepath.Join(dir, "systemctl")
		script := `#!/bin/sh
echo "$@" >> "` + sysLog + `"
if [ "$2" = "app-b.service" ] && [ ! -f "` + failFlag + `" ]; then
  touch "` + failFlag + `"
  echo "start failed" >&2
  exit 1
fi
exit 0
`
		if err := os.WriteFile(fakeSys, []byte(script), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		u := newUnitUpdater(config{podmanBin: fakePodman, systemctlBin: fakeSys, rollback: true})
		var events []recordedEvent
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "1111111111111111", Name: "app-a", Unit: "app-a.service", Image: "ghcr.io/org/app:latest", ImageID: "old-a", Policy: "registry"},
			{ID: "2222222222222222", Name: "app-b", Unit: "app-b.service", Image: "ghcr.io/org/app:latest", ImageID: "old-b", Policy: "registry"},
			{ID: "3333333333333333", Name: "app-c", Unit: "app-c.service", Image: "ghcr.io/org/app:latest", ImageID: "old-c", Policy: "registry"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		wantEvents := []recordedEvent{
			{unit: "app-a.service", state: ContainerRestarting},
			{unit: "app-a.service", state: ContainerUpdated},
			{unit: "app-b.service", state: ContainerRestarting},
			{unit: "app-b.service", state: ContainerRollingBack},
			{unit: "app-b.service", state: ContainerError, detail: "rolled back (restart failed)"},
			{unit: "app-c.service", state: ContainerSkipped},
		}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("events = %+v, want %+v", events, wantEvents)
		}
		if !u.Failed() {
			t.Fatalf("expected Failed()==true")
		}
		rawSys, _ := os.ReadFile(sysLog)
		if strings.Contains(string(rawSys), "app-c.service") {
			t.Fatalf("expected app-c.service never to invoke systemctl, got:\n%s", string(rawSys))
		}
		rawPod, _ := os.ReadFile(podmanLog)
		if !strings.Contains(string(rawPod), "tag old-b ghcr.io/org/app:latest") {
			t.Fatalf("expected podman tag rollback for old-b, got %q", string(rawPod))
		}
		reps := u.Reports()
		if len(reps) != 2 {
			t.Fatalf("expected 2 reports (app-c omitted), got %+v", reps)
		}
		if reps[0].Unit != "app-a.service" || reps[0].Updated != "true" {
			t.Errorf("unexpected report[0]: %+v", reps[0])
		}
		if reps[1].Unit != "app-b.service" || reps[1].Updated != "rolled back" {
			t.Errorf("unexpected report[1]: %+v", reps[1])
		}
	})

	t.Run("rollback restart failure records rollback failed and skips sibling", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman, _ := writeFakePodman(t, dir)
		sysLog := filepath.Join(dir, "systemctl.log")
		fakeSys := filepath.Join(dir, "systemctl")
		if err := os.WriteFile(fakeSys, []byte("#!/bin/sh\necho \"$@\" >> \""+sysLog+"\"\necho 'broken' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		u := newUnitUpdater(config{podmanBin: fakePodman, systemctlBin: fakeSys, rollback: true})
		var events []recordedEvent
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "1111111111111111", Name: "app-a", Unit: "app-a.service", Image: "app:latest", ImageID: "old-a", Policy: "registry"},
			{ID: "2222222222222222", Name: "app-b", Unit: "app-b.service", Image: "app:latest", ImageID: "old-b", Policy: "registry"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		wantEvents := []recordedEvent{
			{unit: "app-a.service", state: ContainerRestarting},
			{unit: "app-a.service", state: ContainerRollingBack},
			{unit: "app-a.service", state: ContainerError, detail: "rollback failed"},
			{unit: "app-b.service", state: ContainerSkipped},
		}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("events = %+v, want %+v", events, wantEvents)
		}
		reps := u.Reports()
		if len(reps) != 1 || reps[0].Unit != "app-a.service" || reps[0].Updated != "failed" {
			t.Fatalf("unexpected reports: %+v", reps)
		}
		rawSys, _ := os.ReadFile(sysLog)
		if strings.Contains(string(rawSys), "app-b.service") {
			t.Fatalf("expected app-b.service not to invoke systemctl, got:\n%s", string(rawSys))
		}
	})

	t.Run("rollback=false continues restarting remaining siblings", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman, podmanLog := writeFakePodman(t, dir)
		fakeSys := filepath.Join(dir, "systemctl")
		script := `#!/bin/sh
if [ "$2" = "app-b.service" ]; then
  echo "boom" >&2
  exit 1
fi
exit 0
`
		if err := os.WriteFile(fakeSys, []byte(script), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		u := newUnitUpdater(config{podmanBin: fakePodman, systemctlBin: fakeSys, rollback: false})
		var events []recordedEvent
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "1111111111111111", Name: "app-a", Unit: "app-a.service", Image: "app:latest", ImageID: "old-a", Policy: "registry"},
			{ID: "2222222222222222", Name: "app-b", Unit: "app-b.service", Image: "app:latest", ImageID: "old-b", Policy: "registry"},
			{ID: "3333333333333333", Name: "app-c", Unit: "app-c.service", Image: "app:latest", ImageID: "old-c", Policy: "registry"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		if len(events) != 6 {
			t.Fatalf("expected 6 events, got %+v", events)
		}
		if events[3].unit != "app-b.service" || events[3].state != ContainerError || !strings.HasPrefix(events[3].detail, "restart failed: ") {
			t.Fatalf("unexpected app-b failure event: %+v", events[3])
		}
		if events[4] != (recordedEvent{unit: "app-c.service", state: ContainerRestarting}) ||
			events[5] != (recordedEvent{unit: "app-c.service", state: ContainerUpdated}) {
			t.Fatalf("expected app-c to proceed and update, got %+v", events[4:])
		}
		if raw, err := os.ReadFile(podmanLog); err == nil && len(raw) > 0 {
			t.Fatalf("expected no rollback podman call with rollback=false, got %q", string(raw))
		}
		reps := u.Reports()
		if len(reps) != 3 || reps[0].Updated != "true" || reps[1].Updated != "failed" || reps[2].Updated != "true" {
			t.Fatalf("unexpected reports: %+v", reps)
		}
	})

	t.Run("mixed-image local batch skips only units sharing reverted image", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman, _ := writeFakePodman(t, dir)
		sysLog := filepath.Join(dir, "systemctl.log")
		failFlag := filepath.Join(dir, "failed-once")
		fakeSys := filepath.Join(dir, "systemctl")
		script := `#!/bin/sh
echo "$@" >> "` + sysLog + `"
if [ "$2" = "a1.service" ] && [ ! -f "` + failFlag + `" ]; then
  touch "` + failFlag + `"
  exit 1
fi
exit 0
`
		if err := os.WriteFile(fakeSys, []byte(script), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		u := newUnitUpdater(config{podmanBin: fakePodman, systemctlBin: fakeSys, rollback: true})
		var events []recordedEvent
		u.UpdateUnits(context.Background(), []ContainerInfo{
			{ID: "1111111111111111", Name: "a1", Unit: "a1.service", Image: "localhost/img-a:latest", ImageID: "old-a1", Policy: "local"},
			{ID: "2222222222222222", Name: "b1", Unit: "b1.service", Image: "localhost/img-b:latest", ImageID: "old-b1", Policy: "local"},
			{ID: "3333333333333333", Name: "a2", Unit: "a2.service", Image: "localhost/img-a:latest", ImageID: "old-a2", Policy: "local"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		wantEvents := []recordedEvent{
			{unit: "a1.service", state: ContainerRestarting},
			{unit: "a1.service", state: ContainerRollingBack},
			{unit: "a1.service", state: ContainerError, detail: "rolled back (restart failed)"},
			{unit: "a2.service", state: ContainerSkipped},
			{unit: "b1.service", state: ContainerRestarting},
			{unit: "b1.service", state: ContainerUpdated},
		}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("events = %+v, want %+v", events, wantEvents)
		}
		reps := u.Reports()
		if len(reps) != 2 || reps[0].Unit != "a1.service" || reps[0].Updated != "rolled back" || reps[1].Unit != "b1.service" || reps[1].Updated != "true" {
			t.Fatalf("unexpected reports: %+v", reps)
		}
	})

	t.Run("mid-restart cancel skips rollback and remaining units", func(t *testing.T) {
		dir := t.TempDir()
		startedFile := filepath.Join(dir, "started")
		rbPodmanLog := filepath.Join(dir, "podman.log")
		sysLog := filepath.Join(dir, "systemctl.log")
		slowSys := filepath.Join(dir, "systemctl")
		slowScript := "#!/bin/sh\necho \"$@\" >> \"" + sysLog + "\"\ntouch \"" + startedFile + "\"\nexec sleep 10\n"
		if err := os.WriteFile(slowSys, []byte(slowScript), 0o755); err != nil {
			t.Fatalf("writing slow systemctl: %v", err)
		}
		rbPodman := filepath.Join(dir, "podman")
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

		u := newUnitUpdater(config{podmanBin: rbPodman, systemctlBin: slowSys, rollback: true})
		var events []recordedEvent
		u.UpdateUnits(ctx, []ContainerInfo{
			{ID: "1111111111111111", Name: "u1", Unit: "u1.service", Image: "app:latest", ImageID: "old-1", Policy: "registry"},
			{ID: "2222222222222222", Name: "u2", Unit: "u2.service", Image: "app:latest", ImageID: "old-2", Policy: "registry"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		if len(events) != 2 || events[0].state != ContainerRestarting || events[1].state != ContainerError || !strings.HasPrefix(events[1].detail, "restart failed: ") {
			t.Fatalf("unexpected events on cancel: %+v", events)
		}
		if raw, err := os.ReadFile(rbPodmanLog); err == nil && len(raw) > 0 {
			t.Fatalf("expected rollback to be skipped on cancel, got %q", string(raw))
		}
		if raw, _ := os.ReadFile(sysLog); strings.Contains(string(raw), "u2.service") {
			t.Fatalf("expected u2.service to be skipped on cancel, got:\n%s", string(raw))
		}
		reps := u.Reports()
		if len(reps) != 1 || reps[0].Updated != "failed" {
			t.Fatalf("unexpected reports on cancel: %+v", reps)
		}
	})

	t.Run("already-canceled context skips unstarted units without errors", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman, _ := writeFakePodman(t, dir)
		neverLog := filepath.Join(dir, "systemctl.log")
		neverSys := filepath.Join(dir, "systemctl")
		if err := os.WriteFile(neverSys, []byte("#!/bin/sh\necho \"$@\" >> \""+neverLog+"\"\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		u := newUnitUpdater(config{podmanBin: fakePodman, systemctlBin: neverSys, rollback: true})
		var events []recordedEvent
		u.UpdateUnits(ctx, []ContainerInfo{
			{ID: "1111111111111111", Name: "u1", Unit: "u1.service", Image: "app:latest", ImageID: "old-1", Policy: "registry"},
		}, func(unit string, state ContainerState, detail string) {
			events = append(events, recordedEvent{unit: unit, state: state, detail: detail})
		})

		if len(events) != 0 || len(u.Reports()) != 0 || len(u.Errors()) != 0 || u.Failed() {
			t.Fatalf("expected no activity on already-canceled ctx, got events=%+v reports=%+v errs=%v failed=%v",
				events, u.Reports(), u.Errors(), u.Failed())
		}
		if raw, err := os.ReadFile(neverLog); err == nil && len(raw) > 0 {
			t.Fatalf("expected systemctl not to be called, got %q", string(raw))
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
