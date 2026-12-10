package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/term"
)

const (
	barWidth      = 20
	maxNameColumn = 28
)

var (
	styleBold  = lipgloss.NewStyle().Bold(true)
	styleDim   = lipgloss.NewStyle().Faint(true)
	styleRed   = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	styleGreen = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	styleCyan  = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
)

type pullUpdateMsg struct {
	idx  int
	snap PullSnapshot
}

type pullsDoneMsg struct{}

type pullModel struct {
	targets   []PullTarget
	snaps     []PullSnapshot
	nameWidth int
	width     int
	startedAt time.Time
	spinner   spinner.Model
	bar       progress.Model
	cancel    context.CancelFunc
	noRestart bool
	done      bool
	canceled  bool
}

func newPullModel(targets []PullTarget, cancel context.CancelFunc, noRestart bool) pullModel {
	snaps := make([]PullSnapshot, len(targets))
	for i := range snaps {
		snaps[i] = PullSnapshot{State: StatePending, Stage: "Waiting"}
	}

	s := spinner.New(
		spinner.WithSpinner(spinner.MiniDot),
		spinner.WithStyle(styleCyan),
	)
	b := progress.New(
		progress.WithWidth(barWidth),
		progress.WithoutPercentage(),
		progress.WithDefaultBlend(),
	)

	return pullModel{
		targets:   targets,
		snaps:     snaps,
		nameWidth: computeNameWidth(targets),
		width:     100,
		startedAt: time.Now(),
		spinner:   s,
		bar:       b,
		cancel:    cancel,
		noRestart: noRestart,
	}
}

func (m pullModel) Init() tea.Cmd {
	return m.spinner.Tick
}

func (m pullModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.canceled = true
			if m.cancel != nil {
				m.cancel()
			}
			return m, tea.Quit
		}
	case tea.WindowSizeMsg:
		if msg.Width > 20 {
			m.width = msg.Width
		}
		return m, nil
	case spinner.TickMsg:
		if m.done {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case pullUpdateMsg:
		if msg.idx >= 0 && msg.idx < len(m.snaps) {
			m.snaps[msg.idx] = msg.snap
		}
		return m, nil
	case pullsDoneMsg:
		m.done = true
		return m, tea.Quit
	}
	return m, nil
}

func (m pullModel) View() tea.View {
	var b strings.Builder

	doneCount := 0
	upToDateCount := 0
	for _, s := range m.snaps {
		switch s.State {
		case StatePulled, StateUpdated, StateError:
			doneCount++
		case StateUpToDate:
			doneCount++
			upToDateCount++
		}
	}

	headerVerb := "Updating"
	if m.noRestart {
		headerVerb = "Pulling"
	}
	if doneCount == len(m.targets) {
		if m.noRestart {
			headerVerb = "Pulled"
		} else {
			headerVerb = "Updated"
		}
	}
	meta := fmt.Sprintf("(%.1fs)", time.Since(m.startedAt).Seconds())
	if upToDateCount > 0 {
		meta = fmt.Sprintf("· %d up to date (%.1fs)", upToDateCount, time.Since(m.startedAt).Seconds())
	}
	fmt.Fprintf(&b, "%s %s\n",
		styleBold.Render(fmt.Sprintf("[+] %s %d/%d", headerVerb, doneCount, len(m.targets))),
		styleDim.Render(meta),
	)

	spinView := m.spinner.View()
	maxWidth := max(m.width-1, 40)
	for i, t := range m.targets {
		if m.snaps[i].State == StateUpToDate {
			continue
		}
		b.WriteString(m.formatRow(t.DisplayName, m.snaps[i], spinView, maxWidth))
		b.WriteByte('\n')
	}

	return tea.NewView(b.String())
}

func (m pullModel) formatRow(name string, snap PullSnapshot, spinView string, maxWidth int) string {
	dispName := truncate(name, m.nameWidth)
	paddedName := padRight(dispName, m.nameWidth)

	var icon, detail string
	switch snap.State {
	case StatePending:
		icon = styleDim.Render("·")
		detail = styleDim.Render("Waiting")
	case StateRunning:
		icon = spinView
		detail = m.formatRunningDetail(snap)
	case StateRestarting:
		icon = spinView
		detail = styleCyan.Render("Restarting...")
	case StatePulled:
		icon = styleGreen.Render("✔")
		detail = styleGreen.Render("Pulled")
	case StateUpdated:
		icon = styleGreen.Render("✔")
		detail = styleGreen.Render("Updated")
	case StateError:
		icon = styleRed.Render("✗")
		msg := snap.ErrorMsg
		if msg == "" {
			msg = "pull failed"
		}
		detail = styleRed.Render("Error: " + msg)
	}

	timeStr := ""
	if !snap.StartedAt.IsZero() {
		timeStr = fmt.Sprintf("%.1fs", elapsed(snap).Seconds())
	}

	// Layout: " <icon> <paddedName>  <detail> ... <timeStr>"
	prefixWidth := 1 + 1 + 1 + m.nameWidth + 2
	timeWidth := len(timeStr)
	availDetail := max(maxWidth-prefixWidth-timeWidth-2, 8)

	detailWidth := lipgloss.Width(detail)
	if detailWidth > availDetail {
		plain := truncate(ansiRE.ReplaceAllString(detail, ""), availDetail)
		switch snap.State {
		case StateError:
			detail = styleRed.Render(plain)
		case StatePulled, StateUpdated:
			detail = styleGreen.Render(plain)
		case StateRestarting:
			detail = styleCyan.Render(plain)
		default:
			detail = plain
		}
		detailWidth = lipgloss.Width(detail)
	}

	gap := max(maxWidth-prefixWidth-detailWidth-timeWidth, 1)

	return fmt.Sprintf(" %s %s  %s%s%s",
		icon, paddedName, detail, strings.Repeat(" ", gap), styleDim.Render(timeStr))
}

func (m pullModel) formatRunningDetail(snap PullSnapshot) string {
	if snap.TotalBytes > 0 {
		pct := min(float64(snap.CurrentBytes)/float64(snap.TotalBytes), 1)
		return fmt.Sprintf("%-11s %s %s / %s",
			snap.Stage, m.bar.ViewAs(pct), formatBytes(snap.CurrentBytes), formatBytes(snap.TotalBytes))
	}
	if snap.Stage == "" {
		return "Working..."
	}
	return snap.Stage + "..."
}

func shouldUseTUI(out io.Writer, in *os.File, plain bool, termEnv string) bool {
	if plain || termEnv == "" || termEnv == "dumb" {
		return false
	}
	f, ok := out.(*os.File)
	if !ok || f == nil || !term.IsTerminal(int(f.Fd())) {
		return false
	}
	if in == nil || !term.IsTerminal(int(in.Fd())) {
		return false
	}
	return true
}

// RunUI runs the pull workers with either the Bubble Tea v2 TUI (when both
// stdin and out are interactive TTYs with a supported TERM and plain is false)
// or plain line-by-line progress output, returning the final PullSnapshot for
// each target.
func RunUI(
	ctx context.Context,
	cancel context.CancelFunc,
	out io.Writer,
	targets []PullTarget,
	plain bool,
	noRestart bool,
	runWorkers func(onUpdate func(idx int, snap PullSnapshot)),
) (snaps []PullSnapshot, canceled bool, err error) {
	snaps = make([]PullSnapshot, len(targets))
	var snapsMu sync.Mutex

	if !shouldUseTUI(out, os.Stdin, plain, os.Getenv("TERM")) {
		runPlainUI(out, targets, noRestart, func(onUpdate func(int, PullSnapshot)) {
			runWorkers(func(idx int, snap PullSnapshot) {
				snapsMu.Lock()
				snaps[idx] = snap
				snapsMu.Unlock()
				onUpdate(idx, snap)
			})
		})
		return snaps, ctx.Err() != nil, nil
	}

	model := newPullModel(targets, cancel, noRestart)
	p := tea.NewProgram(model, tea.WithOutput(out), tea.WithContext(ctx))

	var workerWG sync.WaitGroup
	workerWG.Go(func() {
		runWorkers(func(idx int, snap PullSnapshot) {
			snapsMu.Lock()
			snaps[idx] = snap
			snapsMu.Unlock()
			p.Send(pullUpdateMsg{idx: idx, snap: snap})
		})
		p.Send(pullsDoneMsg{})
	})

	finalModel, runErr := p.Run()
	workerWG.Wait()

	if fm, ok := finalModel.(pullModel); ok && fm.canceled {
		canceled = true
	}
	if ctx.Err() != nil {
		canceled = true
	}
	return snaps, canceled, runErr
}

func runPlainUI(out io.Writer, targets []PullTarget, noRestart bool, runWorkers func(onUpdate func(idx int, snap PullSnapshot))) {
	nameWidth := computeNameWidth(targets)
	verb := "Updating"
	if noRestart {
		verb = "Pulling"
	}
	fmt.Fprintf(out, "[+] %s %d image(s)...\n", verb, len(targets))

	var mu sync.Mutex
	prevStates := make([]PullState, len(targets))
	upToDate := 0

	runWorkers(func(idx int, snap PullSnapshot) {
		mu.Lock()
		defer mu.Unlock()
		prev := prevStates[idx]
		prevStates[idx] = snap.State
		if snap.State != prev && snap.State == StateUpToDate {
			upToDate++
		}

		if snap.State == prev {
			return
		}
		switch snap.State {
		case StatePulled:
			fmt.Fprintf(out, "  ✔ %s Pulled (%.1fs)\n", padRight(targets[idx].DisplayName, nameWidth), elapsed(snap).Seconds())
		case StateUpdated:
			fmt.Fprintf(out, "  ✔ %s Updated (%.1fs)\n", padRight(targets[idx].DisplayName, nameWidth), elapsed(snap).Seconds())
		case StateError:
			msg := snap.ErrorMsg
			if msg == "" {
				msg = "pull failed"
			}
			fmt.Fprintf(out, "  ✗ %s Error: %s (%.1fs)\n", padRight(targets[idx].DisplayName, nameWidth), msg, elapsed(snap).Seconds())
		}
	})

	if upToDate > 0 {
		fmt.Fprintf(out, "  (%d up to date)\n", upToDate)
	}
}

func computeNameWidth(targets []PullTarget) int {
	nameWidth := 0
	for _, t := range targets {
		if n := lipgloss.Width(t.DisplayName); n > nameWidth {
			nameWidth = n
		}
	}
	if nameWidth > maxNameColumn {
		nameWidth = maxNameColumn
	}
	return max(nameWidth, 10)
}

func padRight(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func elapsed(snap PullSnapshot) time.Duration {
	if snap.StartedAt.IsZero() {
		return 0
	}
	if !snap.FinishedAt.IsZero() {
		return snap.FinishedAt.Sub(snap.StartedAt)
	}
	return time.Since(snap.StartedAt)
}

func truncate(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxWidth {
		return s
	}
	limit := maxWidth - 1
	var b strings.Builder
	width := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if width+rw > limit {
			break
		}
		b.WriteRune(r)
		width += rw
	}
	b.WriteRune('…')
	return b.String()
}
