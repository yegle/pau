package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/creack/pty"
)

func TestPullModelUpdateAndView(t *testing.T) {
	targets := []PullTarget{
		{
			DisplayName: "nginx",
			Image:       "docker.io/library/nginx:latest",
			Containers:  []ContainerInfo{{Name: "nginx", Unit: "nginx.service"}},
		},
		{
			DisplayName: "redis",
			Image:       "docker.io/library/redis:latest",
			Containers:  []ContainerInfo{{Name: "redis", Unit: "redis.service"}},
		},
	}

	canceled := false
	m := newPullModel(targets, func() { canceled = true }, false)

	// Resize window
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(pullModel)

	// Send downloading progress for nginx and up-to-date for redis
	now := time.Now()
	const mib = 1 << 20
	next, _ = m.Update(pullUpdateMsg{
		targetIdx: 0,
		snap: PullSnapshot{
			State:        StateRunning,
			Stage:        "Downloading",
			CurrentBytes: 10 * mib,
			TotalBytes:   20 * mib,
			StartedAt:    now,
		},
	})
	m = next.(pullModel)

	next, _ = m.Update(pullUpdateMsg{
		targetIdx: 1,
		snap: PullSnapshot{
			State:      StateUpToDate,
			StartedAt:  now,
			FinishedAt: now.Add(500 * time.Millisecond),
		},
		containers: []ContainerSnapshot{{
			State:      ContainerUpToDate,
			StartedAt:  now,
			FinishedAt: now.Add(500 * time.Millisecond),
		}},
	})
	m = next.(pullModel)

	view := m.View().Content
	if !strings.Contains(view, "[+] Updating 1/2") {
		t.Fatalf("expected header '[+] Updating 1/2', got:\n%s", view)
	}
	if !strings.Contains(view, "1 up to date") {
		t.Fatalf("expected '1 up to date' in header, got:\n%s", view)
	}
	if !strings.Contains(view, "10.0 MiB / 20.0 MiB") {
		t.Fatalf("expected byte progress in view, got:\n%s", view)
	}
	if strings.Contains(view, "redis") {
		t.Fatalf("expected up-to-date image 'redis' to disappear from view, got:\n%s", view)
	}

	// Transition nginx directly into Restarting via atomic terminal pullUpdateMsg, then Updated
	next, _ = m.Update(pullUpdateMsg{
		targetIdx: 0,
		snap: PullSnapshot{
			State:      StatePulled,
			StartedAt:  now,
			FinishedAt: now.Add(time.Second),
		},
		containers: []ContainerSnapshot{{
			State:     ContainerRestarting,
			StartedAt: now,
		}},
	})
	m = next.(pullModel)
	view = m.View().Content
	if !strings.Contains(view, "Restarting...") {
		t.Fatalf("expected 'Restarting...' in view, got:\n%s", view)
	}
	if !strings.Contains(view, "[+] Updating 1/2") {
		t.Fatalf("expected restarting target to not count as done yet, got:\n%s", view)
	}

	next, _ = m.Update(containerUpdateMsg{
		targetIdx:    0,
		containerIdx: 0,
		snap: ContainerSnapshot{
			State:      ContainerUpdated,
			StartedAt:  now,
			FinishedAt: now.Add(2 * time.Second),
		},
	})
	m = next.(pullModel)
	view = m.View().Content
	if !strings.Contains(view, "[+] Updated 2/2") || !strings.Contains(view, "Updated") {
		t.Fatalf("expected '[+] Updated 2/2' and 'Updated' in view, got:\n%s", view)
	}

	// Verify noRestart=true retains Pulling/Pulled header verbs
	mNoRestart := newPullModel(targets, nil, true)
	next, _ = mNoRestart.Update(pullUpdateMsg{
		targetIdx: 1,
		snap: PullSnapshot{
			State:      StateUpToDate,
			StartedAt:  now,
			FinishedAt: now.Add(500 * time.Millisecond),
		},
		containers: []ContainerSnapshot{{
			State:      ContainerUpToDate,
			StartedAt:  now,
			FinishedAt: now.Add(500 * time.Millisecond),
		}},
	})
	mNoRestart = next.(pullModel)
	view = mNoRestart.View().Content
	if !strings.Contains(view, "[+] Pulling 1/2") {
		t.Fatalf("expected header '[+] Pulling 1/2' with noRestart=true, got:\n%s", view)
	}
	next, _ = mNoRestart.Update(pullUpdateMsg{
		targetIdx: 0,
		snap: PullSnapshot{
			State:      StatePulled,
			StartedAt:  now,
			FinishedAt: now.Add(time.Second),
		},
		containers: []ContainerSnapshot{{
			State:      ContainerPulled,
			StartedAt:  now,
			FinishedAt: now.Add(time.Second),
		}},
	})
	mNoRestart = next.(pullModel)
	view = mNoRestart.View().Content
	if !strings.Contains(view, "[+] Pulled 2/2") {
		t.Fatalf("expected header '[+] Pulled 2/2' with noRestart=true, got:\n%s", view)
	}

	// Finish all pulls
	next, cmd := m.Update(pullsDoneMsg{})
	m = next.(pullModel)
	if !m.done || cmd == nil {
		t.Fatalf("expected done=true and quit cmd on pullsDoneMsg")
	}

	// Ctrl+C cancels context
	next, cmd = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = next.(pullModel)
	if !canceled || !m.canceled || cmd == nil {
		t.Fatalf("expected ctrl+c to cancel context and quit")
	}
}

func TestPullModelSharedImageRowsAndStates(t *testing.T) {
	now := time.Now()
	const mib = 1 << 20

	sharedTarget := PullTarget{
		DisplayName: "nginx:latest",
		Image:       "docker.io/library/nginx:latest",
		Containers: []ContainerInfo{
			{Name: "web-a", Unit: "web-a.service"},
			{Name: "web-b", Unit: "web-b.service"},
			{Name: "web-c", Unit: "web-c.service"},
		},
	}

	t.Run("parent pull progress with pending children and column alignment", func(t *testing.T) {
		m := newPullModel([]PullTarget{sharedTarget}, nil, false)
		next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m = next.(pullModel)
		next, _ = m.Update(pullUpdateMsg{
			targetIdx: 0,
			snap: PullSnapshot{
				State:        StateRunning,
				Stage:        "Downloading",
				CurrentBytes: 5 * mib,
				TotalBytes:   10 * mib,
				StartedAt:    now,
			},
		})
		m = next.(pullModel)

		plain := ansiRE.ReplaceAllString(m.View().Content, "")
		lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
		if len(lines) != 5 {
			t.Fatalf("expected header + parent + 3 children (5 lines), got %d:\n%s", len(lines), plain)
		}
		if !strings.Contains(lines[0], "[+] Updating 0/3") {
			t.Errorf("expected container-counted header 0/3, got %q", lines[0])
		}
		if !strings.Contains(lines[1], "nginx:latest") || !strings.Contains(lines[1], "5.0 MiB / 10.0 MiB") {
			t.Errorf("unexpected parent row: %q", lines[1])
		}
		parentDetailCol := lipgloss.Width(lines[1][:strings.Index(lines[1], "Downloading")])
		for i, name := range []string{"web-a", "web-b", "web-c"} {
			row := lines[2+i]
			if !strings.HasPrefix(row, "   · "+name) {
				t.Errorf("expected 2-space-indented pending row for %s, got %q", name, row)
			}
			childDetailCol := lipgloss.Width(row[:strings.Index(row, "(pending)")])
			if childDetailCol != parentDetailCol {
				t.Errorf("detail column mismatch: parent col=%d child col=%d\nparent: %q\nchild:  %q",
					parentDetailCol, childDetailCol, lines[1], row)
			}
			// Pending child inherits pullSnaps[0].StartedAt so it displays elapsed time.
			if !strings.HasSuffix(strings.TrimSpace(row), "s") {
				t.Errorf("expected pending child row to show elapsed time inherited from pull start, got %q", row)
			}
		}
	})

	t.Run("partial up-to-date hides child and full up-to-date hides block", func(t *testing.T) {
		m := newPullModel([]PullTarget{sharedTarget}, nil, true)
		next, _ := m.Update(pullUpdateMsg{
			targetIdx: 0,
			snap:      PullSnapshot{State: StatePulled, StartedAt: now, FinishedAt: now.Add(time.Second)},
			containers: []ContainerSnapshot{
				{State: ContainerUpToDate, StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerPulled, StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerPulled, StartedAt: now, FinishedAt: now.Add(time.Second)},
			},
		})
		m = next.(pullModel)
		plain := ansiRE.ReplaceAllString(m.View().Content, "")
		if !strings.Contains(plain, "[+] Pulled 3/3") || !strings.Contains(plain, "1 up to date") {
			t.Fatalf("unexpected header:\n%s", plain)
		}
		if strings.Contains(plain, "web-a") {
			t.Fatalf("expected up-to-date child web-a to be hidden:\n%s", plain)
		}
		if !strings.Contains(plain, "nginx:latest") || !strings.Contains(plain, "web-b") || !strings.Contains(plain, "web-c") {
			t.Fatalf("expected parent and stale children visible:\n%s", plain)
		}

		// All up-to-date hides the entire block.
		next, _ = m.Update(pullUpdateMsg{
			targetIdx: 0,
			snap:      PullSnapshot{State: StateUpToDate, StartedAt: now, FinishedAt: now.Add(time.Second)},
			containers: []ContainerSnapshot{
				{State: ContainerUpToDate, StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerUpToDate, StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerUpToDate, StartedAt: now, FinishedAt: now.Add(time.Second)},
			},
		})
		m = next.(pullModel)
		plain = ansiRE.ReplaceAllString(m.View().Content, "")
		if strings.Contains(plain, "nginx:latest") || !strings.Contains(plain, "3 up to date") {
			t.Fatalf("expected full block hidden with 3 up to date:\n%s", plain)
		}
	})

	t.Run("restart, rolling back, rollback errors, and skipped transitions", func(t *testing.T) {
		m := newPullModel([]PullTarget{sharedTarget}, nil, false)
		next, _ := m.Update(pullUpdateMsg{
			targetIdx: 0,
			snap:      PullSnapshot{State: StatePulled, StartedAt: now, FinishedAt: now.Add(time.Second)},
			containers: []ContainerSnapshot{
				{State: ContainerUpdated, StartedAt: now, FinishedAt: now.Add(2 * time.Second)},
				{State: ContainerRollingBack, StartedAt: now},
				{State: ContainerSkipped, StartedAt: now, FinishedAt: now.Add(2 * time.Second)},
			},
		})
		m = next.(pullModel)
		raw := m.View().Content
		plain := ansiRE.ReplaceAllString(raw, "")
		if !strings.Contains(plain, "[+] Updating 2/3") {
			t.Fatalf("expected Rolling back child not to count as done (2/3), got:\n%s", plain)
		}
		if !strings.Contains(plain, "Rolling back...") || !strings.Contains(raw, "\x1b[33m") {
			t.Fatalf("expected yellow 'Rolling back...' row, got raw=%q", raw)
		}
		if !strings.Contains(plain, "Skipped") {
			t.Fatalf("expected 'Skipped' child row, got:\n%s", plain)
		}

		next, _ = m.Update(containerUpdateMsg{
			targetIdx:    0,
			containerIdx: 1,
			snap:         ContainerSnapshot{State: ContainerError, Detail: "rolled back (restart failed)", StartedAt: now, FinishedAt: now.Add(3 * time.Second)},
		})
		m = next.(pullModel)
		plain = ansiRE.ReplaceAllString(m.View().Content, "")
		if !strings.Contains(plain, "[+] Updated 3/3") || !strings.Contains(plain, "Error: rolled back (restart failed)") {
			t.Fatalf("expected rolled back error completion, got:\n%s", plain)
		}

		next, _ = m.Update(containerUpdateMsg{
			targetIdx:    0,
			containerIdx: 1,
			snap:         ContainerSnapshot{State: ContainerError, Detail: "rollback failed", StartedAt: now, FinishedAt: now.Add(3 * time.Second)},
		})
		m = next.(pullModel)
		plain = ansiRE.ReplaceAllString(m.View().Content, "")
		if !strings.Contains(plain, "Error: rollback failed") {
			t.Fatalf("expected 'Error: rollback failed', got:\n%s", plain)
		}
	})

	t.Run("pull failure wording and sanitizeLine fallback", func(t *testing.T) {
		single := PullTarget{
			DisplayName: "caddy",
			Image:       "docker.io/library/caddy:2",
			Containers:  []ContainerInfo{{Name: "caddy", Unit: "caddy.service"}},
		}
		m := newPullModel([]PullTarget{sharedTarget, single}, nil, false)
		next, _ := m.Update(pullUpdateMsg{
			targetIdx: 0,
			snap:      PullSnapshot{State: StateError, ErrorMsg: "dial\n\x1b[31mtcp\x00 timeout", StartedAt: now, FinishedAt: now.Add(time.Second)},
			containers: []ContainerSnapshot{
				{State: ContainerError, Detail: "dial\n\x1b[31mtcp\x00 timeout", StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerError, Detail: "dial\n\x1b[31mtcp\x00 timeout", StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerError, Detail: "dial\n\x1b[31mtcp\x00 timeout", StartedAt: now, FinishedAt: now.Add(time.Second)},
			},
		})
		m = next.(pullModel)
		next, _ = m.Update(pullUpdateMsg{
			targetIdx: 1,
			snap:      PullSnapshot{State: StateError, ErrorMsg: "  \n\t\x1b[31m  ", StartedAt: now, FinishedAt: now.Add(time.Second)},
			containers: []ContainerSnapshot{
				{State: ContainerError, Detail: "  \n\t\x1b[31m  ", StartedAt: now, FinishedAt: now.Add(time.Second)},
			},
		})
		m = next.(pullModel)

		plain := ansiRE.ReplaceAllString(m.View().Content, "")
		lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
		if len(lines) != 6 {
			t.Fatalf("expected 6 sanitized single-line rows, got %d:\n%s", len(lines), plain)
		}
		if !strings.Contains(lines[1], "pull failed: dial tcp timeout") {
			t.Errorf("expected sanitized parent pull failure, got %q", lines[1])
		}
		if !strings.Contains(lines[2], "aborted, nothing changed") {
			t.Errorf("expected child 'aborted, nothing changed', got %q", lines[2])
		}
		if !strings.Contains(lines[5], "Error: pull failed") {
			t.Errorf("expected N==1 whitespace-only error to fall back to 'Error: pull failed', got %q", lines[5])
		}

		// Empty parent pull error renders "pull failed" without trailing colon.
		next, _ = m.Update(pullUpdateMsg{
			targetIdx: 0,
			snap:      PullSnapshot{State: StateError, ErrorMsg: "", StartedAt: now, FinishedAt: now.Add(time.Second)},
			containers: []ContainerSnapshot{
				{State: ContainerError, StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerError, StartedAt: now, FinishedAt: now.Add(time.Second)},
				{State: ContainerError, StartedAt: now, FinishedAt: now.Add(time.Second)},
			},
		})
		m = next.(pullModel)
		plain = ansiRE.ReplaceAllString(m.View().Content, "")
		if strings.Contains(plain, "pull failed:") || !strings.Contains(plain, "pull failed") {
			t.Fatalf("expected empty parent error without colon, got:\n%s", plain)
		}
	})
}

func TestRunPlainUIHeaderAndUpdates(t *testing.T) {
	targets := []PullTarget{
		{
			DisplayName: "nginx:latest",
			Image:       "docker.io/library/nginx:latest",
			Containers: []ContainerInfo{
				{Name: "web-a", Unit: "web-a.service"},
				{Name: "web-b", Unit: "web-b.service"},
			},
		},
		{
			DisplayName: "redis",
			Image:       "docker.io/library/redis:latest",
			Containers:  []ContainerInfo{{Name: "redis", Unit: "redis.service"}},
		},
		{
			DisplayName: "caddy",
			Image:       "docker.io/library/caddy:latest",
			Containers:  []ContainerInfo{{Name: "caddy", Unit: "caddy.service"}},
		},
	}
	now := time.Now()

	t.Run("noRestart false uses Updating container header and flat lines", func(t *testing.T) {
		var buf bytes.Buffer
		runPlainUI(&buf, targets, false, func(onContainer func(targetIdx, containerIdx int, snap ContainerSnapshot)) {
			var wg sync.WaitGroup
			wg.Go(func() {
				onContainer(0, 0, ContainerSnapshot{State: ContainerRestarting, StartedAt: now})
				onContainer(0, 0, ContainerSnapshot{State: ContainerUpdated, StartedAt: now, FinishedAt: now.Add(time.Second)})
				onContainer(0, 1, ContainerSnapshot{State: ContainerSkipped, StartedAt: now, FinishedAt: now.Add(time.Second)})
			})
			wg.Go(func() {
				onContainer(1, 0, ContainerSnapshot{State: ContainerUpToDate, StartedAt: now, FinishedAt: now.Add(500 * time.Millisecond)})
			})
			wg.Go(func() {
				onContainer(2, 0, ContainerSnapshot{State: ContainerError, Detail: "restart\nfailed", StartedAt: now, FinishedAt: now.Add(2 * time.Second)})
			})
			wg.Wait()
		})

		got := buf.String()
		if !strings.Contains(got, "[+] Updating 4 container(s)...\n") {
			t.Fatalf("expected Updating 4 container(s) header, got:\n%s", got)
		}
		if !strings.Contains(got, "web-a") || !strings.Contains(got, "Updated") {
			t.Fatalf("expected web-a Updated line, got:\n%s", got)
		}
		if !strings.Contains(got, "web-b") || !strings.Contains(got, "· ") || !strings.Contains(got, "Skipped") {
			t.Fatalf("expected web-b Skipped line, got:\n%s", got)
		}
		if !strings.Contains(got, "caddy") || !strings.Contains(got, "Error: restart failed") {
			t.Fatalf("expected sanitized caddy error line, got:\n%s", got)
		}
		if !strings.Contains(got, "  (1 up to date)\n") {
			t.Fatalf("expected up-to-date summary line, got:\n%s", got)
		}
	})

	t.Run("noRestart true uses Pulling container header and Pulled lines", func(t *testing.T) {
		var buf bytes.Buffer
		runPlainUI(&buf, targets[:2], true, func(onContainer func(targetIdx, containerIdx int, snap ContainerSnapshot)) {
			var wg sync.WaitGroup
			wg.Go(func() {
				onContainer(0, 0, ContainerSnapshot{State: ContainerPulled, StartedAt: now, FinishedAt: now.Add(time.Second)})
				onContainer(0, 1, ContainerSnapshot{State: ContainerPulled, StartedAt: now, FinishedAt: now.Add(time.Second)})
			})
			wg.Go(func() {
				onContainer(1, 0, ContainerSnapshot{State: ContainerUpToDate, StartedAt: now, FinishedAt: now.Add(500 * time.Millisecond)})
			})
			wg.Wait()
		})

		got := buf.String()
		if !strings.Contains(got, "[+] Pulling 3 container(s)...\n") {
			t.Fatalf("expected Pulling 3 container(s) header, got:\n%s", got)
		}
		if !strings.Contains(got, "web-a") || !strings.Contains(got, "web-b") || !strings.Contains(got, "Pulled") {
			t.Fatalf("expected web-a and web-b Pulled lines, got:\n%s", got)
		}
		if !strings.Contains(got, "  (1 up to date)\n") {
			t.Fatalf("expected up-to-date summary line, got:\n%s", got)
		}
	})

	t.Run("empty Detail falls back to pull failed", func(t *testing.T) {
		var buf bytes.Buffer
		runPlainUI(&buf, targets[2:], false, func(onContainer func(targetIdx, containerIdx int, snap ContainerSnapshot)) {
			onContainer(0, 0, ContainerSnapshot{State: ContainerError, Detail: "  \n ", StartedAt: now, FinishedAt: now.Add(time.Second)})
		})

		got := buf.String()
		if !strings.Contains(got, "Error: pull failed") {
			t.Fatalf("expected 'Error: pull failed' fallback, got:\n%s", got)
		}
	})
}

func TestShouldUseTUI(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open(): %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(): %v", err)
	}
	defer rPipe.Close()
	defer wPipe.Close()

	var buf bytes.Buffer

	tests := []struct {
		name    string
		out     io.Writer
		in      *os.File
		plain   bool
		termEnv string
		want    bool
	}{
		{name: "both tty and xterm-256color", out: tty, in: tty, plain: false, termEnv: "xterm-256color", want: true},
		{name: "plain disables TUI", out: tty, in: tty, plain: true, termEnv: "xterm-256color", want: false},
		{name: "TERM dumb disables TUI", out: tty, in: tty, plain: false, termEnv: "dumb", want: false},
		{name: "empty TERM disables TUI", out: tty, in: tty, plain: false, termEnv: "", want: false},
		{name: "non-TTY out buffer disables TUI", out: &buf, in: tty, plain: false, termEnv: "xterm-256color", want: false},
		{name: "non-TTY out pipe disables TUI", out: wPipe, in: tty, plain: false, termEnv: "xterm-256color", want: false},
		{name: "non-TTY in pipe disables TUI", out: tty, in: rPipe, plain: false, termEnv: "xterm-256color", want: false},
		{name: "nil in disables TUI", out: tty, in: nil, plain: false, termEnv: "xterm-256color", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldUseTUI(tc.out, tc.in, tc.plain, tc.termEnv); got != tc.want {
				t.Fatalf("shouldUseTUI() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunUIFallsBackToPlainOnDumbTerm(t *testing.T) {
	t.Setenv("TERM", "dumb")

	var buf bytes.Buffer
	targets := []PullTarget{{
		DisplayName: "nginx",
		Image:       "docker.io/library/nginx:latest",
		Containers:  []ContainerInfo{{Name: "nginx", Unit: "nginx.service"}},
	}}
	now := time.Now()

	snaps, canceled, err := RunUI(context.Background(), nil, &buf, targets, false, false,
		func(onPull func(int, PullSnapshot, []ContainerSnapshot), onContainer func(int, int, ContainerSnapshot)) {
			onPull(0, PullSnapshot{State: StatePulled, StartedAt: now, FinishedAt: now.Add(time.Second)},
				[]ContainerSnapshot{{State: ContainerRestarting, StartedAt: now}})
			onContainer(0, 0, ContainerSnapshot{State: ContainerUpdated, StartedAt: now, FinishedAt: now.Add(2 * time.Second)})
		},
	)
	if err != nil {
		t.Fatalf("RunUI() unexpected error: %v", err)
	}
	if canceled {
		t.Fatalf("expected canceled=false")
	}
	if len(snaps) != 1 || snaps[0].State != StatePulled {
		t.Fatalf("unexpected snaps: %+v", snaps)
	}
	if !strings.Contains(buf.String(), "[+] Updating 1 container(s)...") {
		t.Fatalf("expected plain UI output on TERM=dumb, got:\n%s", buf.String())
	}
}

func TestDisplayWidthHelpers(t *testing.T) {
	t.Run("truncate handles ASCII, CJK, and non-positive maxWidth", func(t *testing.T) {
		tests := []struct {
			s        string
			maxWidth int
			want     string
		}{
			{"hello", 0, ""},
			{"hello", -3, ""},
			{"hello", 1, "…"},
			{"hello", 5, "hello"},
			{"hello world", 5, "hell…"},
			{"中文测试", 8, "中文测试"},
			{"中文测试", 5, "中文…"},
			{"中文测试", 4, "中…"},
			{"中文测试", 2, "…"},
			{"café-service", 6, "café-…"},
		}
		for _, tc := range tests {
			got := truncate(tc.s, tc.maxWidth)
			if got != tc.want {
				t.Errorf("truncate(%q, %d) = %q, want %q", tc.s, tc.maxWidth, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("truncate(%q, %d) produced invalid UTF-8: %q", tc.s, tc.maxWidth, got)
			}
			if tc.maxWidth > 0 && lipgloss.Width(got) > tc.maxWidth {
				t.Errorf("truncate(%q, %d) width %d exceeds maxWidth %d", tc.s, tc.maxWidth, lipgloss.Width(got), tc.maxWidth)
			}
		}
	})

	t.Run("computeTUINameWidth measures N==1 without indent and N>1 with 2-space indent", func(t *testing.T) {
		// 6 CJK chars = 12 display cells (18 bytes); single-container target gets no +2 indent.
		single := []PullTarget{
			{DisplayName: "中文容器名称", Containers: []ContainerInfo{{Name: "中文容器名称"}}},
		}
		if got := computeTUINameWidth(single); got != 12 {
			t.Fatalf("computeTUINameWidth(single) = %d, want 12", got)
		}

		shared := []PullTarget{
			{
				DisplayName: "img:1",
				Containers:  []ContainerInfo{{Name: "中文容器名称"}, {Name: "a"}},
			},
		}
		if got := computeTUINameWidth(shared); got != 14 {
			t.Fatalf("computeTUINameWidth(shared) = %d, want 14", got)
		}
	})

	t.Run("computePlainNameWidth measures container names only", func(t *testing.T) {
		targets := []PullTarget{
			{
				DisplayName: "very-long-display-name-ignored",
				Containers:  []ContainerInfo{{Name: "中文容器名称"}, {Name: "web-a"}},
			},
		}
		if got := computePlainNameWidth(targets); got != 12 {
			t.Fatalf("computePlainNameWidth() = %d, want 12", got)
		}
	})

	t.Run("padRight pads by display cell width", func(t *testing.T) {
		got := padRight("中文", 6) // width 4 -> needs 2 spaces
		if got != "中文  " || lipgloss.Width(got) != 6 {
			t.Fatalf("padRight(%q, 6) = %q (width %d), want %q (width 6)", "中文", got, lipgloss.Width(got), "中文  ")
		}
	})
}
