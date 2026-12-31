package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
)

type PullState int

const (
	StatePending PullState = iota
	StateRunning
	StatePulled
	StateUpToDate
	StateError
)

type PullSnapshot struct {
	State          PullState
	Stage          string
	CurrentBytes   int64
	TotalBytes     int64
	CompletedBlobs int
	TotalBlobs     int
	SkippedBlobs   int
	PulledImageID  string
	ErrorMsg       string
	StartedAt      time.Time
	FinishedAt     time.Time
}

type ContainerState int

const (
	ContainerPending ContainerState = iota
	ContainerRestarting
	ContainerRollingBack
	ContainerPulled
	ContainerUpdated
	ContainerUpToDate
	ContainerSkipped
	ContainerError
)

type ContainerSnapshot struct {
	State      ContainerState
	Detail     string
	StartedAt  time.Time
	FinishedAt time.Time
}

type blobProgress struct {
	current int64
	total   int64
	done    bool
	skipped bool
}

var (
	// Matches ANSI CSI and OSC escape sequences emitted by mpb on a PTY.
	ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	// Matches containers/image mpb progress lines from copy/progress_bars.go:
	//   Copying blob 1234567890ab [===>   ] 12.3MiB / 45.6MiB | 10.2 MiB/s
	//   Copying blob 1234567890ab done   |
	//   Copying blob 1234567890ab skipped: already exists
	copyBlobRE = regexp.MustCompile(`^Copying blob ([0-9a-f]{8,64})\s+(.*)$`)
	sizePairRE = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)\s*([KMGTP]?i?[bB])\s*/\s*([0-9]+(?:\.[0-9]+)?)\s*([KMGTP]?i?[bB])`)
	hexIDRE    = regexp.MustCompile(`^(?:sha256:)?[0-9a-f]{64}$`)
)

type pullParser struct {
	stage         string
	blobs         map[string]*blobProgress
	pulledImageID string
	lastError     string
	sawDownload   bool
	partial       string
}

func newPullParser() *pullParser {
	return &pullParser{
		stage: "Resolving",
		blobs: make(map[string]*blobProgress),
	}
}

func (p *pullParser) Feed(chunk []byte) {
	cleaned := ansiRE.ReplaceAll(chunk, nil)
	// PTY progress updates use \r to overwrite lines; treat both \r and \n as separators.
	cleaned = bytes.ReplaceAll(cleaned, []byte("\r"), []byte("\n"))
	text := p.partial + string(cleaned)
	lines := strings.Split(text, "\n")
	p.partial = lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		p.parseLine(strings.TrimSpace(line))
	}
}

func (p *pullParser) Flush() {
	if s := strings.TrimSpace(p.partial); s != "" {
		p.parseLine(s)
	}
	p.partial = ""
}

func (p *pullParser) parseLine(line string) {
	if line == "" {
		return
	}

	switch {
	case strings.HasPrefix(line, "Trying to pull "):
		p.stage = "Resolving"
		return
	case strings.HasPrefix(line, "Getting image source signatures"):
		p.stage = "Checking"
		return
	case strings.HasPrefix(line, "Copying config "),
		strings.HasPrefix(line, "Writing manifest to image destination"):
		p.stage = "Finalizing"
		return
	case strings.HasPrefix(line, "Error:"):
		p.lastError = strings.TrimSpace(strings.TrimPrefix(line, "Error:"))
		return
	case hexIDRE.MatchString(line):
		p.pulledImageID = normalizeImageID(line)
		return
	}

	m := copyBlobRE.FindStringSubmatch(line)
	if m == nil {
		return
	}
	id, rest := m[1], m[2]
	b, ok := p.blobs[id]
	if !ok {
		b = &blobProgress{}
		p.blobs[id] = b
	}

	if strings.Contains(rest, "skipped: already exists") {
		b.skipped = true
		b.done = true
		return
	}

	if sm := sizePairRE.FindStringSubmatch(rest); sm != nil {
		cur := parseByteSize(sm[1], sm[2])
		tot := parseByteSize(sm[3], sm[4])
		if tot > 0 {
			b.total = tot
		}
		if cur > b.current {
			b.current = cur
		}
		if b.total > 0 && b.current > b.total {
			b.current = b.total
		}
		p.sawDownload = true
		p.stage = "Downloading"
	}

	if strings.HasPrefix(rest, "done") || strings.Contains(rest, " done") {
		b.done = true
		if b.total > 0 {
			b.current = b.total
		}
		p.sawDownload = true
		if p.stage == "Resolving" || p.stage == "Checking" {
			p.stage = "Downloading"
		}
	}
}

func (p *pullParser) Snapshot(state PullState, startedAt, finishedAt time.Time) PullSnapshot {
	snap := PullSnapshot{
		State:         state,
		Stage:         p.stage,
		PulledImageID: p.pulledImageID,
		ErrorMsg:      p.lastError,
		StartedAt:     startedAt,
		FinishedAt:    finishedAt,
	}
	for _, b := range p.blobs {
		snap.TotalBlobs++
		if b.skipped {
			snap.SkippedBlobs++
		}
		if b.done {
			snap.CompletedBlobs++
		}
		if !b.skipped && b.total > 0 {
			snap.TotalBytes += b.total
			if b.done {
				snap.CurrentBytes += b.total
			} else {
				snap.CurrentBytes += b.current
			}
		}
	}
	return snap
}

func parseByteSize(numStr, unit string) int64 {
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0
	}
	// IEC binary units (1024-based) as emitted by mpb decor.SizeB1024, plus SI fallback.
	var mult float64
	switch strings.ToLower(unit) {
	case "b":
		mult = 1
	case "kib":
		mult = 1 << 10
	case "mib":
		mult = 1 << 20
	case "gib":
		mult = 1 << 30
	case "tib":
		mult = 1 << 40
	case "kb":
		mult = 1e3
	case "mb":
		mult = 1e6
	case "gb":
		mult = 1e9
	case "tb":
		mult = 1e12
	default:
		mult = 1
	}
	return int64(v * mult)
}

func formatBytes(b int64) string {
	const (
		kib = 1 << 10
		mib = 1 << 20
		gib = 1 << 30
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/gib)
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/mib)
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/kib)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// RunPull executes `podman pull` inside a PTY so containers/image emits live
// mpb byte-level progress bars, streaming StateRunning snapshots to onUpdate
// and returning the final snapshot (StatePulled, StateUpToDate, or StateError).
func RunPull(ctx context.Context, podmanBin string, target PullTarget, tlsVerify bool, onUpdate func(PullSnapshot)) PullSnapshot {
	startedAt := time.Now()
	parser := newPullParser()
	onUpdate(parser.Snapshot(StateRunning, startedAt, time.Time{}))

	args := []string{"pull"}
	if target.Authfile != "" {
		args = append(args, "--authfile", target.Authfile)
	}
	if !tlsVerify {
		args = append(args, "--tls-verify=false")
	}
	args = append(args, target.Image)

	cmd := exec.CommandContext(ctx, podmanBin, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	// Wide PTY prevents mpb from wrapping blob progress lines mid-token.
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 200})
	if err != nil {
		snap := parser.Snapshot(StateError, startedAt, time.Now())
		snap.ErrorMsg = err.Error()
		return snap
	}
	defer ptmx.Close()

	buf := make([]byte, 4096)
	for {
		n, rerr := ptmx.Read(buf)
		if n > 0 {
			parser.Feed(buf[:n])
			onUpdate(parser.Snapshot(StateRunning, startedAt, time.Time{}))
		}
		if rerr != nil {
			// On Linux, reading from a PTY master returns EIO when the slave closes.
			if errors.Is(rerr, io.EOF) || errors.Is(rerr, syscall.EIO) {
				break
			}
			break
		}
	}
	parser.Flush()

	waitErr := cmd.Wait()
	finishedAt := time.Now()

	if waitErr != nil {
		snap := parser.Snapshot(StateError, startedAt, finishedAt)
		if snap.ErrorMsg == "" {
			if ctx.Err() != nil {
				snap.ErrorMsg = "canceled"
			} else {
				snap.ErrorMsg = waitErr.Error()
			}
		}
		return snap
	}

	if parser.pulledImageID == "" {
		if id, err := inspectLocalImageID(ctx, podmanBin, target.Image); err == nil && id != "" {
			parser.pulledImageID = id
		}
	}

	finalState := StatePulled
	if isUpToDate(target, parser) {
		finalState = StateUpToDate
	}
	return parser.Snapshot(finalState, startedAt, finishedAt)
}

func isUpToDate(target PullTarget, p *pullParser) bool {
	if normalizeImageID(p.pulledImageID) != "" {
		return target.HasSameImageID(p.pulledImageID)
	}
	if !p.sawDownload && len(p.blobs) > 0 {
		for _, b := range p.blobs {
			if !b.skipped {
				return false
			}
		}
		return true
	}
	return false
}
