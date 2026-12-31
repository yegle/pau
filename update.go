package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
)

type updateReport struct {
	Unit      string `json:"Unit"`
	Container string `json:"Container"`
	Image     string `json:"Image"`
	Policy    string `json:"Policy"`
	Updated   string `json:"Updated"`
}

func partitionTargetContainers(t PullTarget, snap PullSnapshot) (stale []ContainerInfo, staleIdx []int, upToDateIdx []int) {
	if snap.State != StatePulled {
		return nil, nil, nil
	}
	pulledID := normalizeImageID(snap.PulledImageID)
	for i, c := range t.Containers {
		if pulledID != "" && normalizeImageID(c.ImageID) == pulledID {
			upToDateIdx = append(upToDateIdx, i)
			continue
		}
		stale = append(stale, c)
		staleIdx = append(staleIdx, i)
	}
	return stale, staleIdx, upToDateIdx
}

func inspectLocalImageID(ctx context.Context, podmanBin, image string) (string, error) {
	cmd := exec.CommandContext(ctx, podmanBin, "image", "inspect", "--format", "{{.Id}}", image)
	raw, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return normalizeImageID(string(raw)), nil
}

func selectUpdatedLocalContainers(ctx context.Context, podmanBin string, locals []ContainerInfo) []ContainerInfo {
	var out []ContainerInfo
	cache := make(map[string]string)
	for _, c := range locals {
		localID, ok := cache[c.Image]
		if !ok {
			id, err := inspectLocalImageID(ctx, podmanBin, c.Image)
			if err != nil {
				continue
			}
			localID = id
			cache[c.Image] = localID
		}
		if localID != "" && localID != normalizeImageID(c.ImageID) {
			out = append(out, c)
		}
	}
	return out
}

// unitUpdater coordinates concurrent per-target systemd unit restarts with
// per-unit locking, rollback-on-failure, and buffered report/error collection
// so stderr output never corrupts an active TUI.
type unitUpdater struct {
	cfg      config
	mu       sync.Mutex
	unitMu   map[string]*sync.Mutex
	reports  []updateReport
	errLines []string
	failed   bool
}

func newUnitUpdater(cfg config) *unitUpdater {
	return &unitUpdater{
		cfg:    cfg,
		unitMu: make(map[string]*sync.Mutex),
	}
}

func (u *unitUpdater) lockUnit(unit string) func() {
	u.mu.Lock()
	m, ok := u.unitMu[unit]
	if !ok {
		m = &sync.Mutex{}
		u.unitMu[unit] = m
	}
	u.mu.Unlock()

	m.Lock()
	return m.Unlock
}

// UnitEventFunc receives per-unit lifecycle transitions emitted by UpdateUnits.
type UnitEventFunc func(unit string, state ContainerState, detail string)

// UpdateUnits restarts the systemd units associated with containers whose image
// changed sequentially in sorted unit-name order, mirroring Podman's
// rollback-on-failure behavior (pkg/autoupdate/autoupdate.go: updateUnit). If a
// unit rolls back an image tag, subsequent unstarted units referencing that
// image emit ContainerSkipped without restarting onto the reverted tag.
func (u *unitUpdater) UpdateUnits(ctx context.Context, containers []ContainerInfo, onEvent UnitEventFunc) {
	emit := func(unit string, state ContainerState, detail string) {
		if onEvent != nil {
			onEvent(unit, state, detail)
		}
	}

	byUnit := make(map[string][]ContainerInfo)
	for _, c := range containers {
		byUnit[c.Unit] = append(byUnit[c.Unit], c)
	}

	units := make([]string, 0, len(byUnit))
	for unit := range byUnit {
		units = append(units, unit)
	}
	slices.Sort(units)

	revertedImages := make(map[string]bool)
	var localReports []updateReport
	var localErrs []string
	failed := false

	appendReports := func(unit string, ctrs []ContainerInfo, status string) {
		for _, c := range ctrs {
			shortID := c.ID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			localReports = append(localReports, updateReport{
				Unit:      unit,
				Container: fmt.Sprintf("%s (%s)", shortID, c.Name),
				Image:     c.Image,
				Policy:    c.Policy,
				Updated:   status,
			})
		}
	}

	for _, unit := range units {
		if ctx.Err() != nil {
			break
		}
		ctrs := byUnit[unit]
		reverted := false
		for _, c := range ctrs {
			if revertedImages[c.Image] {
				reverted = true
				break
			}
		}
		if reverted {
			emit(unit, ContainerSkipped, "")
			continue
		}

		unlock := u.lockUnit(unit)
		if ctx.Err() != nil {
			unlock()
			break
		}

		emit(unit, ContainerRestarting, "")
		if err := restartSystemdUnit(ctx, u.cfg.systemctlBin, unit, u.cfg.rootless); err != nil {
			failed = true
			localErrs = append(localErrs, fmt.Sprintf("error restarting unit %s: %v", unit, err))
			if u.cfg.rollback && ctx.Err() == nil {
				emit(unit, ContainerRollingBack, "")
				status, rbErrs := rollbackUnit(ctx, u.cfg, unit, ctrs)
				localErrs = append(localErrs, rbErrs...)
				appendReports(unit, ctrs, status)
				unitErrMsg := "rollback failed"
				if status == "rolled back" {
					unitErrMsg = "rolled back (restart failed)"
				}
				for _, c := range ctrs {
					revertedImages[c.Image] = true
				}
				unlock()
				emit(unit, ContainerError, unitErrMsg)
				continue
			}

			appendReports(unit, ctrs, "failed")
			unitErrMsg := "restart failed: " + err.Error()
			unlock()
			emit(unit, ContainerError, unitErrMsg)
			if ctx.Err() != nil {
				break
			}
			continue
		}

		appendReports(unit, ctrs, "true")
		unlock()
		emit(unit, ContainerUpdated, "")
	}

	u.mu.Lock()
	u.reports = append(u.reports, localReports...)
	u.errLines = append(u.errLines, localErrs...)
	if failed {
		u.failed = true
	}
	u.mu.Unlock()
}

func (u *unitUpdater) Reports() []updateReport {
	u.mu.Lock()
	out := slices.Clone(u.reports)
	u.mu.Unlock()
	slices.SortFunc(out, func(a, b updateReport) int {
		if c := strings.Compare(a.Unit, b.Unit); c != 0 {
			return c
		}
		return strings.Compare(a.Container, b.Container)
	})
	return out
}

func (u *unitUpdater) Errors() []string {
	u.mu.Lock()
	out := slices.Clone(u.errLines)
	u.mu.Unlock()
	return out
}

func (u *unitUpdater) Failed() bool {
	u.mu.Lock()
	failed := u.failed
	u.mu.Unlock()
	return failed
}

func rollbackUnit(ctx context.Context, cfg config, unit string, ctrs []ContainerInfo) (string, []string) {
	var errLines []string
	for _, c := range ctrs {
		if c.ImageID == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, cfg.podmanBin, "tag", c.ImageID, c.Image)
		if raw, err := cmd.CombinedOutput(); err != nil {
			errLines = append(errLines, fmt.Sprintf("error rolling back image %s for %s: %v (%s)",
				c.Image, c.Name, err, strings.TrimSpace(string(raw))))
		}
	}
	if err := restartSystemdUnit(ctx, cfg.systemctlBin, unit, cfg.rootless); err != nil {
		errLines = append(errLines, fmt.Sprintf("error restarting unit %s during rollback: %v", unit, err))
		return "failed", errLines
	}
	return "rolled back", errLines
}

func restartSystemdUnit(ctx context.Context, systemctlBin, unit string, rootless bool) error {
	args := []string{}
	if rootless {
		args = append(args, "--user")
	}
	args = append(args, "restart", unit)
	cmd := exec.CommandContext(ctx, systemctlBin, args...)
	if raw, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(raw))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func printUpdateReports(out io.Writer, reports []updateReport, format string) error {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		if reports == nil {
			reports = []updateReport{}
		}
		raw, err := json.Marshal(reports)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n", raw)
		return err
	case "table":
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "UNIT\tCONTAINER\tIMAGE\tPOLICY\tUPDATED")
		for _, r := range reports {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Unit, r.Container, r.Image, r.Policy, r.Updated)
		}
		return tw.Flush()
	default:
		return fmt.Errorf("unsupported format %q", format)
	}
}
