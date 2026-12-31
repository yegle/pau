package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFormatVersion(t *testing.T) {
	tests := []struct {
		name     string
		override string
		info     *debug.BuildInfo
		want     string
	}{
		{
			name:     "ldflags override takes precedence",
			override: "v1.2.3",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.9.0"},
			},
			want: "v1.2.3",
		},
		{
			name:     "module semver used when override empty",
			override: "",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.4.2"},
			},
			want: "v0.4.2",
		},
		{
			name: "vcs revision truncated to 12 chars",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "1234567890abcdef1234567890abcdef"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "1234567890ab",
		},
		{
			name: "vcs revision with modified appends dirty",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abcdef1234567890"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "abcdef123456-dirty",
		},
		{
			name: "devel without vcs returns dev",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
			},
			want: "dev",
		},
		{
			name: "nil build info returns dev",
			info: nil,
			want: "dev",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatVersion(tc.override, tc.info); got != tc.want {
				t.Fatalf("formatVersion(%q, ...) = %q, want %q", tc.override, got, tc.want)
			}
		})
	}
}

func TestParseEnvBool(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{
		{"1", true},
		{"t", true},
		{"true", true},
		{"TRUE", true},
		{"tRuE", true},
		{"  true  ", true},
		{"0", false},
		{"f", false},
		{"false", false},
		{"FALSE", false},
		{"", false},
		{"   ", false},
		{"yes", false},
		{"invalid", false},
	}

	for _, tc := range tests {
		t.Run("raw="+tc.raw, func(t *testing.T) {
			if got := parseEnvBool(tc.raw); got != tc.want {
				t.Fatalf("parseEnvBool(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseFormat(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		dryRun  bool
		want    string
		wantErr bool
	}{
		{name: "empty normal", raw: "", dryRun: false, want: ""},
		{name: "table normal", raw: "table", dryRun: false, want: "table"},
		{name: "table case and whitespace normal", raw: "  TABLE  ", dryRun: false, want: "table"},
		{name: "json case and whitespace normal", raw: " Json ", dryRun: false, want: "json"},
		{name: "yaml rejected normal", raw: "yaml", dryRun: false, wantErr: true},
		{name: "go template rejected normal", raw: "{{.Unit}}", dryRun: false, wantErr: true},
		{name: "empty dry-run", raw: "", dryRun: true, want: ""},
		{name: "table folded dry-run", raw: "TABLE", dryRun: true, want: "table"},
		{name: "json folded dry-run", raw: " JSON ", dryRun: true, want: "json"},
		{name: "go template preserves casing dry-run", raw: "  {{.Unit}} {{.Updated}}  ", dryRun: true, want: "{{.Unit}} {{.Updated}}"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseFormat(tc.raw, tc.dryRun)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseFormat(%q, %v) succeeded with %q, want error", tc.raw, tc.dryRun, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseFormat(%q, %v) unexpected error: %v", tc.raw, tc.dryRun, err)
			}
			if got != tc.want {
				t.Fatalf("parseFormat(%q, %v) = %q, want %q", tc.raw, tc.dryRun, got, tc.want)
			}
		})
	}
}

func TestBuildSudoArgs(t *testing.T) {
	t.Run("includes separator and absolutizes REGISTRY_AUTH_FILE", func(t *testing.T) {
		rel := filepath.Join("sub", "auth.json")
		wantAbs, err := filepath.Abs(rel)
		if err != nil {
			t.Fatalf("filepath.Abs(%q): %v", rel, err)
		}

		got := buildSudoArgs("/usr/bin/sudo", "/usr/local/bin/pau", "", rel, []string{"--plain", "--format", "json"})
		want := []string{"/usr/bin/sudo", "--", "/usr/local/bin/pau", "--authfile", wantAbs, "--plain", "--format", "json"}
		if !slices.Equal(got, want) {
			t.Fatalf("buildSudoArgs() = %q, want %q", got, want)
		}
	})

	t.Run("explicit authfile takes precedence over REGISTRY_AUTH_FILE", func(t *testing.T) {
		got := buildSudoArgs("/usr/bin/sudo", "/usr/local/bin/pau", "/etc/auth.json", "/home/user/auth.json", []string{"--authfile", "/etc/auth.json"})
		want := []string{"/usr/bin/sudo", "--", "/usr/local/bin/pau", "--authfile", "/etc/auth.json"}
		if !slices.Equal(got, want) {
			t.Fatalf("buildSudoArgs() = %q, want %q", got, want)
		}
	})

	t.Run("no authfile or envAuthfile omits authfile flag", func(t *testing.T) {
		got := buildSudoArgs("/usr/bin/sudo", "/usr/local/bin/pau", "", "", []string{"--dry-run"})
		want := []string{"/usr/bin/sudo", "--", "/usr/local/bin/pau", "--dry-run"}
		if !slices.Equal(got, want) {
			t.Fatalf("buildSudoArgs() = %q, want %q", got, want)
		}
	})
}

func TestCheckSudoPath(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "sudo")
	if err := os.WriteFile(existing, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing fake sudo: %v", err)
	}

	if err := checkSudoPath(existing); err != nil {
		t.Fatalf("checkSudoPath(%q) unexpected error: %v", existing, err)
	}

	missing := filepath.Join(dir, "missing-sudo")
	err := checkSudoPath(missing)
	if err == nil {
		t.Fatalf("checkSudoPath(%q) expected error, got nil", missing)
	}
	wantSubstr := "not found; run via sudo directly, as root, or pass --rootless"
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("checkSudoPath(%q) error = %q, want substring %q", missing, err.Error(), wantSubstr)
	}
}

func TestRunPodmanAutoUpdate(t *testing.T) {
	t.Run("omits table format and passes json or template verbatim", func(t *testing.T) {
		dir := t.TempDir()
		argsLog := filepath.Join(dir, "args.log")
		fakePodman := filepath.Join(dir, "podman")
		script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"" + argsLog + "\"\nexit 0\n"
		if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
			t.Fatalf("writing fake podman: %v", err)
		}

		code := runPodmanAutoUpdate(context.Background(), config{
			podmanBin: fakePodman,
			dryRun:    true,
			format:    "table",
			rollback:  true,
			tlsVerify: true,
		})
		if code != 0 {
			t.Fatalf("expected exit 0 for table format, got %d", code)
		}
		raw, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("reading args log: %v", err)
		}
		if strings.Contains(string(raw), "--format") {
			t.Fatalf("expected --format to be omitted for table, got args %q", strings.TrimSpace(string(raw)))
		}

		code = runPodmanAutoUpdate(context.Background(), config{
			podmanBin: fakePodman,
			dryRun:    true,
			format:    "{{.Unit}}",
			rollback:  true,
			tlsVerify: true,
		})
		if code != 0 {
			t.Fatalf("expected exit 0 for template format, got %d", code)
		}
		raw, err = os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("reading args log: %v", err)
		}
		if !strings.Contains(string(raw), "--format {{.Unit}}") {
			t.Fatalf("expected --format {{.Unit}}, got args %q", strings.TrimSpace(string(raw)))
		}
	})

	t.Run("canceled context returns 130", func(t *testing.T) {
		dir := t.TempDir()
		startedFile := filepath.Join(dir, "started")
		fakePodman := filepath.Join(dir, "podman")
		script := "#!/bin/sh\ntouch \"" + startedFile + "\"\nexec sleep 10\n"
		if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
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

		code := runPodmanAutoUpdate(ctx, config{
			podmanBin: fakePodman,
			dryRun:    true,
			rollback:  true,
			tlsVerify: true,
		})
		if code != 130 {
			t.Fatalf("expected exit 130 on canceled context, got %d", code)
		}
	})

	t.Run("signal-killed child returns 1", func(t *testing.T) {
		dir := t.TempDir()
		fakePodman := filepath.Join(dir, "podman")
		script := "#!/bin/sh\nkill -KILL $$\n"
		if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
			t.Fatalf("writing fake podman: %v", err)
		}

		code := runPodmanAutoUpdate(context.Background(), config{
			podmanBin: fakePodman,
			dryRun:    true,
			rollback:  true,
			tlsVerify: true,
		})
		if code != 1 {
			t.Fatalf("expected exit 1 on signal-killed child, got %d", code)
		}
	})
}

func TestWriteEmptyDiscovery(t *testing.T) {
	t.Run("json mode outputs empty array", func(t *testing.T) {
		var buf bytes.Buffer
		writeEmptyDiscovery(&buf, true, false)
		if buf.String() != "[]\n" {
			t.Fatalf("got %q, want %q", buf.String(), "[]\n")
		}
	})

	t.Run("rootful non-json includes rootless hint", func(t *testing.T) {
		var buf bytes.Buffer
		writeEmptyDiscovery(&buf, false, false)
		got := buf.String()
		if !strings.Contains(got, "No running containers with io.containers.autoupdate") {
			t.Fatalf("expected empty-discovery message, got %q", got)
		}
		if !strings.Contains(got, "--rootless") || !strings.Contains(got, "PAU_ROOTLESS=1") {
			t.Fatalf("expected rootless hint, got %q", got)
		}
	})

	t.Run("rootless non-json omits rootless hint", func(t *testing.T) {
		var buf bytes.Buffer
		writeEmptyDiscovery(&buf, false, true)
		got := buf.String()
		if !strings.Contains(got, "No running containers with io.containers.autoupdate") {
			t.Fatalf("expected empty-discovery message, got %q", got)
		}
		if strings.Contains(got, "PAU_ROOTLESS=1") {
			t.Fatalf("did not expect rootless hint when already rootless, got %q", got)
		}
	})
}

func TestRunTargetWorker(t *testing.T) {
	now := time.Now()
	oldID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("partial up-to-date with no-restart delivers atomic StatePulled", func(t *testing.T) {
		target := PullTarget{
			DisplayName: "nginx:latest",
			Image:       "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "web-a", Unit: "web-a.service", Image: "docker.io/library/nginx:latest", ImageID: newID, Policy: "registry"},
				{ID: "2", Name: "web-b", Unit: "web-b.service", Image: "docker.io/library/nginx:latest", ImageID: oldID, Policy: "registry"},
			},
		}
		var gotSnap PullSnapshot
		var gotCtrs []ContainerSnapshot
		pullCalls := 0
		runTargetWorker(context.Background(), config{noRestart: true}, nil, target,
			func(_ context.Context, _ PullTarget, _ func(PullSnapshot)) PullSnapshot {
				return PullSnapshot{State: StatePulled, PulledImageID: newID, StartedAt: now, FinishedAt: now.Add(time.Second)}
			},
			newUnitUpdater(config{}),
			func(s PullSnapshot, ctrs []ContainerSnapshot) {
				pullCalls++
				gotSnap = s
				gotCtrs = ctrs
			},
			func(int, ContainerSnapshot) {
				t.Errorf("unexpected onContainer call under --no-restart")
			},
		)
		if pullCalls != 1 || gotSnap.State != StatePulled || len(gotCtrs) != 2 {
			t.Fatalf("unexpected handoff: calls=%d snap=%+v ctrs=%+v", pullCalls, gotSnap, gotCtrs)
		}
		if gotCtrs[0].State != ContainerUpToDate || gotCtrs[1].State != ContainerPulled {
			t.Fatalf("unexpected container states: %+v", gotCtrs)
		}
		if gotCtrs[0].StartedAt.IsZero() || gotCtrs[1].StartedAt.IsZero() {
			t.Fatalf("expected StartedAt set on container snapshots: %+v", gotCtrs)
		}
	})

	t.Run("pull failure propagates ErrorMsg verbatim", func(t *testing.T) {
		target := PullTarget{
			DisplayName: "nginx:latest",
			Image:       "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "web-a", Unit: "web-a.service", Image: "docker.io/library/nginx:latest", ImageID: oldID},
				{ID: "2", Name: "web-b", Unit: "web-b.service", Image: "docker.io/library/nginx:latest", ImageID: oldID},
			},
		}
		var gotSnap PullSnapshot
		var gotCtrs []ContainerSnapshot
		runTargetWorker(context.Background(), config{}, nil, target,
			func(_ context.Context, _ PullTarget, _ func(PullSnapshot)) PullSnapshot {
				return PullSnapshot{State: StateError, ErrorMsg: "registry timeout", StartedAt: now, FinishedAt: now.Add(time.Second)}
			},
			newUnitUpdater(config{}),
			func(s PullSnapshot, ctrs []ContainerSnapshot) {
				gotSnap = s
				gotCtrs = ctrs
			},
			func(int, ContainerSnapshot) {},
		)
		if gotSnap.State != StateError || len(gotCtrs) != 2 {
			t.Fatalf("unexpected error handoff: snap=%+v ctrs=%+v", gotSnap, gotCtrs)
		}
		for i, cs := range gotCtrs {
			if cs.State != ContainerError || cs.Detail != "registry timeout" {
				t.Errorf("ctrs[%d] = %+v, want ContainerError with verbatim detail", i, cs)
			}
		}
	})

	t.Run("same-unit containers fan out unit events to all stale indices", func(t *testing.T) {
		dir := t.TempDir()
		fakeSys := filepath.Join(dir, "systemctl")
		if err := os.WriteFile(fakeSys, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("writing fake systemctl: %v", err)
		}
		target := PullTarget{
			DisplayName: "pod:latest",
			Image:       "docker.io/library/pod:latest",
			Containers: []ContainerInfo{
				{ID: "1111111111111111", Name: "c-new", Unit: "pod.service", Image: "docker.io/library/pod:latest", ImageID: newID, Policy: "registry"},
				{ID: "2222222222222222", Name: "c-old-1", Unit: "pod.service", Image: "docker.io/library/pod:latest", ImageID: oldID, Policy: "registry"},
				{ID: "3333333333333333", Name: "c-old-2", Unit: "pod.service", Image: "docker.io/library/pod:latest", ImageID: oldID, Policy: "registry"},
			},
		}
		type evt struct {
			idx   int
			state ContainerState
		}
		var events []evt
		runTargetWorker(context.Background(), config{}, nil, target,
			func(_ context.Context, _ PullTarget, _ func(PullSnapshot)) PullSnapshot {
				return PullSnapshot{State: StatePulled, PulledImageID: newID, StartedAt: now, FinishedAt: now.Add(time.Second)}
			},
			newUnitUpdater(config{systemctlBin: fakeSys}),
			func(PullSnapshot, []ContainerSnapshot) {},
			func(idx int, cs ContainerSnapshot) {
				events = append(events, evt{idx: idx, state: cs.State})
			},
		)
		want := []evt{
			{idx: 1, state: ContainerRestarting},
			{idx: 2, state: ContainerRestarting},
			{idx: 1, state: ContainerUpdated},
			{idx: 2, state: ContainerUpdated},
		}
		if !slices.Equal(events, want) {
			t.Fatalf("events = %+v, want %+v", events, want)
		}
	})

	t.Run("StatePulled with zero stale containers emits StateUpToDate atomically", func(t *testing.T) {
		target := PullTarget{
			DisplayName: "nginx:latest",
			Image:       "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{ID: "1", Name: "web-a", Unit: "web-a.service", Image: "docker.io/library/nginx:latest", ImageID: newID},
				{ID: "2", Name: "web-b", Unit: "web-b.service", Image: "docker.io/library/nginx:latest", ImageID: newID},
			},
		}
		var states []PullState
		var gotCtrs []ContainerSnapshot
		runTargetWorker(context.Background(), config{}, nil, target,
			func(_ context.Context, _ PullTarget, _ func(PullSnapshot)) PullSnapshot {
				return PullSnapshot{State: StatePulled, PulledImageID: newID, StartedAt: now, FinishedAt: now.Add(time.Second)}
			},
			newUnitUpdater(config{}),
			func(s PullSnapshot, ctrs []ContainerSnapshot) {
				states = append(states, s.State)
				gotCtrs = ctrs
			},
			func(int, ContainerSnapshot) {
				t.Errorf("unexpected onContainer call when zero stale")
			},
		)
		if !slices.Equal(states, []PullState{StateUpToDate}) {
			t.Fatalf("states = %v, want [StateUpToDate]", states)
		}
		if len(gotCtrs) != 2 || gotCtrs[0].State != ContainerUpToDate || gotCtrs[1].State != ContainerUpToDate {
			t.Fatalf("unexpected containers: %+v", gotCtrs)
		}
	})
}
