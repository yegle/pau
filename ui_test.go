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
		{DisplayName: "nginx", Image: "docker.io/library/nginx:latest"},
		{DisplayName: "redis", Image: "docker.io/library/redis:latest"},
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
		idx: 0,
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
		idx: 1,
		snap: PullSnapshot{
			State:      StateUpToDate,
			StartedAt:  now,
			FinishedAt: now.Add(500 * time.Millisecond),
		},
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

	// Transition nginx to Restarting, then Updated
	next, _ = m.Update(pullUpdateMsg{
		idx: 0,
		snap: PullSnapshot{
			State:     StateRestarting,
			Stage:     "Restarting",
			StartedAt: now,
		},
	})
	m = next.(pullModel)
	view = m.View().Content
	if !strings.Contains(view, "Restarting...") {
		t.Fatalf("expected 'Restarting...' in view, got:\n%s", view)
	}
	if !strings.Contains(view, "[+] Updating 1/2") {
		t.Fatalf("expected restarting target to not count as done yet, got:\n%s", view)
	}

	next, _ = m.Update(pullUpdateMsg{
		idx: 0,
		snap: PullSnapshot{
			State:      StateUpdated,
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
		idx: 1,
		snap: PullSnapshot{
			State:      StateUpToDate,
			StartedAt:  now,
			FinishedAt: now.Add(500 * time.Millisecond),
		},
	})
	mNoRestart = next.(pullModel)
	view = mNoRestart.View().Content
	if !strings.Contains(view, "[+] Pulling 1/2") {
		t.Fatalf("expected header '[+] Pulling 1/2' with noRestart=true, got:\n%s", view)
	}
	next, _ = mNoRestart.Update(pullUpdateMsg{
		idx: 0,
		snap: PullSnapshot{
			State:      StatePulled,
			StartedAt:  now,
			FinishedAt: now.Add(time.Second),
		},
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

func TestRunPlainUIHeaderAndUpdates(t *testing.T) {
	targets := []PullTarget{
		{DisplayName: "nginx", Image: "docker.io/library/nginx:latest"},
		{DisplayName: "redis", Image: "docker.io/library/redis:latest"},
		{DisplayName: "caddy", Image: "docker.io/library/caddy:latest"},
	}
	now := time.Now()

	t.Run("noRestart false uses Updating header and Updated lines", func(t *testing.T) {
		var buf bytes.Buffer
		runPlainUI(&buf, targets, false, func(onUpdate func(idx int, snap PullSnapshot)) {
			var wg sync.WaitGroup
			wg.Go(func() {
				onUpdate(0, PullSnapshot{State: StateRunning, StartedAt: now})
				onUpdate(0, PullSnapshot{State: StateRestarting, StartedAt: now})
				onUpdate(0, PullSnapshot{State: StateUpdated, StartedAt: now, FinishedAt: now.Add(time.Second)})
			})
			wg.Go(func() {
				onUpdate(1, PullSnapshot{State: StateUpToDate, StartedAt: now, FinishedAt: now.Add(500 * time.Millisecond)})
			})
			wg.Go(func() {
				onUpdate(2, PullSnapshot{State: StateError, ErrorMsg: "restart failed", StartedAt: now, FinishedAt: now.Add(2 * time.Second)})
			})
			wg.Wait()
		})

		got := buf.String()
		if !strings.Contains(got, "[+] Updating 3 image(s)...\n") {
			t.Fatalf("expected Updating header, got:\n%s", got)
		}
		if !strings.Contains(got, "nginx") || !strings.Contains(got, "Updated") {
			t.Fatalf("expected nginx Updated line, got:\n%s", got)
		}
		if !strings.Contains(got, "caddy") || !strings.Contains(got, "Error: restart failed") {
			t.Fatalf("expected caddy error line, got:\n%s", got)
		}
		if !strings.Contains(got, "  (1 up to date)\n") {
			t.Fatalf("expected up-to-date summary line, got:\n%s", got)
		}
	})

	t.Run("noRestart true uses Pulling header and Pulled lines", func(t *testing.T) {
		var buf bytes.Buffer
		runPlainUI(&buf, targets[:2], true, func(onUpdate func(idx int, snap PullSnapshot)) {
			var wg sync.WaitGroup
			wg.Go(func() {
				onUpdate(0, PullSnapshot{State: StatePulled, StartedAt: now, FinishedAt: now.Add(time.Second)})
			})
			wg.Go(func() {
				onUpdate(1, PullSnapshot{State: StateUpToDate, StartedAt: now, FinishedAt: now.Add(500 * time.Millisecond)})
			})
			wg.Wait()
		})

		got := buf.String()
		if !strings.Contains(got, "[+] Pulling 2 image(s)...\n") {
			t.Fatalf("expected Pulling header, got:\n%s", got)
		}
		if !strings.Contains(got, "nginx") || !strings.Contains(got, "Pulled") {
			t.Fatalf("expected nginx Pulled line, got:\n%s", got)
		}
		if !strings.Contains(got, "  (1 up to date)\n") {
			t.Fatalf("expected up-to-date summary line, got:\n%s", got)
		}
	})

	t.Run("empty ErrorMsg falls back to pull failed", func(t *testing.T) {
		var buf bytes.Buffer
		runPlainUI(&buf, targets[:1], false, func(onUpdate func(idx int, snap PullSnapshot)) {
			onUpdate(0, PullSnapshot{State: StateError, ErrorMsg: "", StartedAt: now, FinishedAt: now.Add(time.Second)})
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
	targets := []PullTarget{{DisplayName: "nginx", Image: "docker.io/library/nginx:latest"}}
	now := time.Now()

	snaps, canceled, err := RunUI(context.Background(), nil, &buf, targets, false, false, func(onUpdate func(int, PullSnapshot)) {
		onUpdate(0, PullSnapshot{State: StateUpdated, StartedAt: now, FinishedAt: now.Add(time.Second)})
	})
	if err != nil {
		t.Fatalf("RunUI() unexpected error: %v", err)
	}
	if canceled {
		t.Fatalf("expected canceled=false")
	}
	if len(snaps) != 1 || snaps[0].State != StateUpdated {
		t.Fatalf("unexpected snaps: %+v", snaps)
	}
	if !strings.Contains(buf.String(), "[+] Updating 1 image(s)...") {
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

	t.Run("computeNameWidth measures terminal cell width", func(t *testing.T) {
		// 6 CJK chars = 12 display cells (18 bytes)
		targets := []PullTarget{
			{DisplayName: "中文容器名称"},
		}
		if got := computeNameWidth(targets); got != 12 {
			t.Fatalf("computeNameWidth() = %d, want 12", got)
		}
	})

	t.Run("padRight pads by display cell width", func(t *testing.T) {
		got := padRight("中文", 6) // width 4 -> needs 2 spaces
		if got != "中文  " || lipgloss.Width(got) != 6 {
			t.Fatalf("padRight(%q, 6) = %q (width %d), want %q (width 6)", "中文", got, lipgloss.Width(got), "中文  ")
		}
	})
}
