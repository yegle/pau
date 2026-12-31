package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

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
	styleBold   = lipgloss.NewStyle().Bold(true)
	styleDim    = lipgloss.NewStyle().Faint(true)
	styleRed    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	styleGreen  = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	styleYellow = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	styleCyan   = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
)

type pullUpdateMsg struct {
	targetIdx  int
	snap       PullSnapshot
	containers []ContainerSnapshot
}

type containerUpdateMsg struct {
	targetIdx    int
	containerIdx int
	snap         ContainerSnapshot
}

type pullsDoneMsg struct{}

type pullModel struct {
	targets   []PullTarget
	pullSnaps []PullSnapshot
	ctrSnaps  [][]ContainerSnapshot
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
	pullSnaps := make([]PullSnapshot, len(targets))
	ctrSnaps := make([][]ContainerSnapshot, len(targets))
	for i, t := range targets {
		pullSnaps[i] = PullSnapshot{State: StatePending, Stage: "Waiting"}
		ctrSnaps[i] = make([]ContainerSnapshot, len(t.Containers))
	}

	s := spinner.New(
		spinner.WithSpinner(spinner.MiniDot),
	)
	b := progress.New(
		progress.WithWidth(barWidth),
		progress.WithoutPercentage(),
		progress.WithDefaultBlend(),
	)

	return pullModel{
		targets:   targets,
		pullSnaps: pullSnaps,
		ctrSnaps:  ctrSnaps,
		nameWidth: computeTUINameWidth(targets),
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
		if msg.targetIdx >= 0 && msg.targetIdx < len(m.pullSnaps) {
			m.pullSnaps[msg.targetIdx] = msg.snap
			if msg.containers != nil && len(msg.containers) == len(m.ctrSnaps[msg.targetIdx]) {
				m.ctrSnaps[msg.targetIdx] = msg.containers
			}
		}
		return m, nil
	case containerUpdateMsg:
		if msg.targetIdx >= 0 && msg.targetIdx < len(m.ctrSnaps) &&
			msg.containerIdx >= 0 && msg.containerIdx < len(m.ctrSnaps[msg.targetIdx]) {
			m.ctrSnaps[msg.targetIdx][msg.containerIdx] = msg.snap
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

	totalContainers := 0
	doneContainers := 0
	upToDateContainers := 0
	for i := range m.ctrSnaps {
		for _, cs := range m.ctrSnaps[i] {
			totalContainers++
			switch cs.State {
			case ContainerPulled, ContainerUpdated, ContainerSkipped, ContainerError:
				doneContainers++
			case ContainerUpToDate:
				doneContainers++
				upToDateContainers++
			}
		}
	}

	headerVerb := "Updating"
	if m.noRestart {
		headerVerb = "Pulling"
	}
	if doneContainers == totalContainers {
		if m.noRestart {
			headerVerb = "Pulled"
		} else {
			headerVerb = "Updated"
		}
	}
	meta := fmt.Sprintf("(%.1fs)", time.Since(m.startedAt).Seconds())
	if upToDateContainers > 0 {
		meta = fmt.Sprintf("· %d up to date (%.1fs)", upToDateContainers, time.Since(m.startedAt).Seconds())
	}
	fmt.Fprintf(&b, "%s %s\n",
		styleBold.Render(fmt.Sprintf("[+] %s %d/%d", headerVerb, doneContainers, totalContainers)),
		styleDim.Render(meta),
	)

	spinView := m.spinner.View()
	maxWidth := max(m.width-1, 40)
	for i, t := range m.targets {
		switch len(t.Containers) {
		case 0:
			continue
		case 1:
			cs := m.ctrSnaps[i][0]
			if cs.State == ContainerUpToDate {
				continue
			}
			if cs.State != ContainerPending && m.pullSnaps[i].State != StateError {
				b.WriteString(m.formatContainerRow(t.DisplayName, false, cs, false, spinView, maxWidth))
			} else {
				b.WriteString(m.formatRow(t.DisplayName, m.pullSnaps[i], false, spinView, maxWidth))
			}
			b.WriteByte('\n')
		default:
			allUpToDate := true
			for _, cs := range m.ctrSnaps[i] {
				if cs.State != ContainerUpToDate {
					allUpToDate = false
					break
				}
			}
			if allUpToDate {
				continue
			}
			pullFailed := m.pullSnaps[i].State == StateError
			b.WriteString(m.formatRow(t.DisplayName, m.pullSnaps[i], true, spinView, maxWidth))
			b.WriteByte('\n')
			for j, c := range t.Containers {
				cs := m.ctrSnaps[i][j]
				if cs.State == ContainerUpToDate {
					continue
				}
				if cs.State == ContainerPending && cs.StartedAt.IsZero() {
					cs.StartedAt = m.pullSnaps[i].StartedAt
				}
				b.WriteString(m.formatContainerRow(c.Name, true, cs, pullFailed, spinView, maxWidth))
				b.WriteByte('\n')
			}
		}
	}

	return tea.NewView(b.String())
}

func (m pullModel) formatRow(name string, snap PullSnapshot, isParent bool, spinView string, maxWidth int) string {
	var icon, detail string
	var styleDetail func(...string) string
	switch snap.State {
	case StatePending:
		icon = styleDim.Render("·")
		detail = styleDim.Render("Waiting")
		styleDetail = styleDim.Render
	case StateRunning:
		icon = styleCyan.Render(spinView)
		detail = m.formatRunningDetail(snap)
	case StatePulled:
		icon = styleGreen.Render("✔")
		detail = styleGreen.Render("Pulled")
		styleDetail = styleGreen.Render
	case StateError:
		icon = styleRed.Render("✗")
		msg := sanitizeLine(snap.ErrorMsg)
		if isParent {
			if msg == "" {
				detail = styleRed.Render("pull failed")
			} else {
				detail = styleRed.Render("pull failed: " + msg)
			}
		} else {
			if msg == "" {
				msg = "pull failed"
			}
			detail = styleRed.Render("Error: " + msg)
		}
		styleDetail = styleRed.Render
	}

	return m.formatAlignedRow(name, false, icon, detail, styleDetail, snap.StartedAt, snap.FinishedAt, maxWidth)
}

func (m pullModel) formatContainerRow(name string, indented bool, snap ContainerSnapshot, pullFailed bool, spinView string, maxWidth int) string {
	var icon, detail string
	var styleDetail func(...string) string
	if pullFailed {
		icon = styleRed.Render("✗")
		detail = styleRed.Render("aborted, nothing changed")
		styleDetail = styleRed.Render
	} else {
		switch snap.State {
		case ContainerPending:
			icon = styleDim.Render("·")
			detail = styleDim.Render("(pending)")
			styleDetail = styleDim.Render
		case ContainerRestarting:
			icon = styleCyan.Render(spinView)
			detail = styleCyan.Render("Restarting...")
			styleDetail = styleCyan.Render
		case ContainerRollingBack:
			icon = styleYellow.Render(spinView)
			detail = styleYellow.Render("Rolling back...")
			styleDetail = styleYellow.Render
		case ContainerPulled:
			icon = styleGreen.Render("✔")
			detail = styleGreen.Render("Pulled")
			styleDetail = styleGreen.Render
		case ContainerUpdated:
			icon = styleGreen.Render("✔")
			detail = styleGreen.Render("Updated")
			styleDetail = styleGreen.Render
		case ContainerSkipped:
			icon = styleDim.Render("·")
			detail = styleDim.Render("Skipped")
			styleDetail = styleDim.Render
		case ContainerError:
			icon = styleRed.Render("✗")
			msg := sanitizeLine(snap.Detail)
			if msg == "" {
				msg = "pull failed"
			}
			detail = styleRed.Render("Error: " + msg)
			styleDetail = styleRed.Render
		}
	}

	return m.formatAlignedRow(name, indented, icon, detail, styleDetail, snap.StartedAt, snap.FinishedAt, maxWidth)
}

func (m pullModel) formatAlignedRow(
	name string,
	indented bool,
	icon string,
	detail string,
	styleDetail func(...string) string,
	startedAt, finishedAt time.Time,
	maxWidth int,
) string {
	lead := " "
	nameCol := m.nameWidth
	if indented {
		// 2-space child indent preserves identical prefixWidth = 5 + m.nameWidth.
		lead = "   "
		nameCol = max(m.nameWidth-2, 1)
	}
	dispName := truncate(sanitizeLine(name), nameCol)
	paddedName := padRight(dispName, nameCol)

	timeStr := ""
	if !startedAt.IsZero() {
		timeStr = fmt.Sprintf("%.1fs", elapsed(startedAt, finishedAt).Seconds())
	}

	prefixWidth := len(lead) + 1 + 1 + nameCol + 2
	timeWidth := len(timeStr)
	availDetail := max(maxWidth-prefixWidth-timeWidth-2, 8)

	detailWidth := lipgloss.Width(detail)
	if detailWidth > availDetail {
		plain := truncate(ansiRE.ReplaceAllString(detail, ""), availDetail)
		if styleDetail != nil {
			detail = styleDetail(plain)
		} else {
			detail = plain
		}
		detailWidth = lipgloss.Width(detail)
	}

	gap := max(maxWidth-prefixWidth-detailWidth-timeWidth, 1)

	return fmt.Sprintf("%s%s %s  %s%s%s",
		lead, icon, paddedName, detail, strings.Repeat(" ", gap), styleDim.Render(timeStr))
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
	runWorkers func(
		onPull func(targetIdx int, snap PullSnapshot, containers []ContainerSnapshot),
		onContainer func(targetIdx, containerIdx int, snap ContainerSnapshot),
	),
) (pullSnaps []PullSnapshot, canceled bool, err error) {
	pullSnaps = make([]PullSnapshot, len(targets))
	var snapsMu sync.Mutex

	if !shouldUseTUI(out, os.Stdin, plain, os.Getenv("TERM")) {
		runPlainUI(out, targets, noRestart, func(onContainer func(int, int, ContainerSnapshot)) {
			runWorkers(
				func(targetIdx int, snap PullSnapshot, containers []ContainerSnapshot) {
					snapsMu.Lock()
					pullSnaps[targetIdx] = snap
					snapsMu.Unlock()
					for containerIdx, cs := range containers {
						onContainer(targetIdx, containerIdx, cs)
					}
				},
				onContainer,
			)
		})
		return pullSnaps, ctx.Err() != nil, nil
	}

	model := newPullModel(targets, cancel, noRestart)
	p := tea.NewProgram(model, tea.WithOutput(out), tea.WithContext(ctx))

	var workerWG sync.WaitGroup
	workerWG.Go(func() {
		runWorkers(
			func(targetIdx int, snap PullSnapshot, containers []ContainerSnapshot) {
				snapsMu.Lock()
				pullSnaps[targetIdx] = snap
				snapsMu.Unlock()
				p.Send(pullUpdateMsg{targetIdx: targetIdx, snap: snap, containers: containers})
			},
			func(targetIdx, containerIdx int, snap ContainerSnapshot) {
				p.Send(containerUpdateMsg{targetIdx: targetIdx, containerIdx: containerIdx, snap: snap})
			},
		)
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
	return pullSnaps, canceled, runErr
}

func runPlainUI(
	out io.Writer,
	targets []PullTarget,
	noRestart bool,
	runWorkers func(onContainer func(targetIdx, containerIdx int, snap ContainerSnapshot)),
) {
	nameWidth := computePlainNameWidth(targets)
	totalContainers := 0
	prevStates := make([][]ContainerState, len(targets))
	for i, t := range targets {
		totalContainers += len(t.Containers)
		prevStates[i] = make([]ContainerState, len(t.Containers))
	}

	verb := "Updating"
	if noRestart {
		verb = "Pulling"
	}
	fmt.Fprintf(out, "[+] %s %d container(s)...\n", verb, totalContainers)

	var mu sync.Mutex
	upToDate := 0

	runWorkers(func(targetIdx, containerIdx int, snap ContainerSnapshot) {
		mu.Lock()
		defer mu.Unlock()
		prev := prevStates[targetIdx][containerIdx]
		if snap.State == prev {
			return
		}
		prevStates[targetIdx][containerIdx] = snap.State
		name := padRight(sanitizeLine(targets[targetIdx].Containers[containerIdx].Name), nameWidth)
		dur := elapsed(snap.StartedAt, snap.FinishedAt).Seconds()

		switch snap.State {
		case ContainerUpToDate:
			upToDate++
		case ContainerPulled:
			fmt.Fprintf(out, "  ✔ %s Pulled (%.1fs)\n", name, dur)
		case ContainerUpdated:
			fmt.Fprintf(out, "  ✔ %s Updated (%.1fs)\n", name, dur)
		case ContainerSkipped:
			fmt.Fprintf(out, "  · %s Skipped (%.1fs)\n", name, dur)
		case ContainerError:
			msg := sanitizeLine(snap.Detail)
			if msg == "" {
				msg = "pull failed"
			}
			fmt.Fprintf(out, "  ✗ %s Error: %s (%.1fs)\n", name, msg, dur)
		}
	})

	if upToDate > 0 {
		fmt.Fprintf(out, "  (%d up to date)\n", upToDate)
	}
}

func computeTUINameWidth(targets []PullTarget) int {
	nameWidth := 0
	for _, t := range targets {
		if n := lipgloss.Width(sanitizeLine(t.DisplayName)); n > nameWidth {
			nameWidth = n
		}
		if len(t.Containers) > 1 {
			for _, c := range t.Containers {
				if n := 2 + lipgloss.Width(sanitizeLine(c.Name)); n > nameWidth {
					nameWidth = n
				}
			}
		}
	}
	if nameWidth > maxNameColumn {
		nameWidth = maxNameColumn
	}
	return max(nameWidth, 10)
}

func computePlainNameWidth(targets []PullTarget) int {
	nameWidth := 0
	for _, t := range targets {
		for _, c := range t.Containers {
			if n := lipgloss.Width(sanitizeLine(c.Name)); n > nameWidth {
				nameWidth = n
			}
		}
	}
	if nameWidth > maxNameColumn {
		nameWidth = maxNameColumn
	}
	return max(nameWidth, 10)
}

func sanitizeLine(s string) string {
	s = ansiRE.ReplaceAllString(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func padRight(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func elapsed(startedAt, finishedAt time.Time) time.Duration {
	if startedAt.IsZero() {
		return 0
	}
	if !finishedAt.IsZero() {
		return finishedAt.Sub(startedAt)
	}
	return time.Since(startedAt)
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
