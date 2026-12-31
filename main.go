package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

const defaultSudoPath = "/usr/bin/sudo"

var version = ""

type config struct {
	authfile     string
	dryRun       bool
	format       string
	rollback     bool
	tlsVerify    bool
	noRestart    bool
	plain        bool
	rootless     bool
	showVersion  bool
	podmanBin    string
	systemctlBin string
}

func main() {
	var cfg config
	defaultRootless := parseEnvBool(os.Getenv("PAU_ROOTLESS"))

	flag.StringVar(&cfg.authfile, "authfile", "", "Path to the authentication file (defaults to REGISTRY_AUTH_FILE)")
	flag.BoolVar(&cfg.dryRun, "dry-run", false, "Check for pending updates without pulling or restarting")
	flag.StringVar(&cfg.format, "format", "", "Optional output format for final update report (table or json)")
	flag.BoolVar(&cfg.rollback, "rollback", true, "Rollback to previous image if update fails")
	flag.BoolVar(&cfg.tlsVerify, "tls-verify", true, "Require HTTPS and verify certificates when contacting registries")
	flag.BoolVar(&cfg.noRestart, "no-restart", false, "Only pull images; skip restarting updated systemd units")
	flag.BoolVar(&cfg.plain, "plain", false, "Use plain line-by-line output instead of interactive progress UI")
	flag.BoolVar(&cfg.rootless, "rootless", defaultRootless, "Run as current user without elevating via sudo (or set PAU_ROOTLESS=1)")
	flag.BoolVar(&cfg.showVersion, "version", false, "Print version and exit")
	flag.StringVar(&cfg.podmanBin, "podman", "podman", "Path to podman executable")
	flag.StringVar(&cfg.systemctlBin, "systemctl", "systemctl", "Path to systemctl executable")

	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintln(out, "Usage: pau [flags]")
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Update systemd-managed Podman containers in parallel with live progress bars.")
		fmt.Fprintln(out)
		fmt.Fprintln(out, "By default, pau elevates via /usr/bin/sudo to update rootful Podman containers.")
		fmt.Fprintln(out, "Pass --rootless or set PAU_ROOTLESS=1 to update rootless containers.")
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Flags:")
		flag.PrintDefaults()
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Exit codes:")
		fmt.Fprintln(out, "  0    Success (or --version / --help)")
		fmt.Fprintln(out, "  1    Runtime, pull, restart, or elevation error")
		fmt.Fprintln(out, "  2    Invalid flags, unknown --format, or unexpected positional arguments")
		fmt.Fprintln(out, "  130  Interrupted by SIGINT or SIGTERM")
	}

	flag.Parse()

	if cfg.showVersion {
		fmt.Fprintf(os.Stdout, "pau %s\n", resolveVersion())
		return
	}

	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "error: unexpected arguments: %s; run 'pau --help' for usage\n", strings.Join(flag.Args(), " "))
		os.Exit(2)
	}

	parsedFormat, err := parseFormat(cfg.format, cfg.dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	cfg.format = parsedFormat

	if !cfg.rootless && os.Geteuid() != 0 {
		os.Exit(reexecWithSudo(cfg.authfile))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if cfg.dryRun {
		os.Exit(runPodmanAutoUpdate(ctx, cfg))
	}

	jsonMode := cfg.format == "json"

	discovered, err := Discover(ctx, cfg.podmanBin, cfg.authfile)
	if err != nil {
		if ctx.Err() != nil {
			os.Exit(130)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	for _, w := range discovered.Warnings {
		fmt.Fprintln(os.Stderr, w)
	}

	if len(discovered.Targets) == 0 && len(discovered.LocalContainers) == 0 {
		writeEmptyDiscovery(os.Stdout, jsonMode, cfg.rootless)
		return
	}

	updater := newUnitUpdater(cfg)

	var localWG sync.WaitGroup
	if !cfg.noRestart && len(discovered.LocalContainers) > 0 {
		localWG.Go(func() {
			staleLocals := selectUpdatedLocalContainers(ctx, cfg.podmanBin, discovered.LocalContainers)
			if len(staleLocals) > 0 {
				updater.UpdateUnits(ctx, staleLocals, nil)
			}
		})
	}

	uiOut := os.Stdout
	if jsonMode {
		uiOut = os.Stderr
	}

	var snaps []PullSnapshot
	var canceled bool
	var uiErr error
	if len(discovered.Targets) > 0 {
		snaps, canceled, uiErr = RunUI(ctx, cancel, uiOut, discovered.Targets, cfg.plain, cfg.noRestart,
			func(onPull func(int, PullSnapshot, []ContainerSnapshot), onContainer func(int, int, ContainerSnapshot)) {
				sem := make(chan struct{}, max(runtime.NumCPU(), 1))
				pullFn := func(ctx context.Context, t PullTarget, onTick func(PullSnapshot)) PullSnapshot {
					return RunPull(ctx, cfg.podmanBin, t, cfg.tlsVerify, onTick)
				}
				var wg sync.WaitGroup

				for i, target := range discovered.Targets {
					wg.Go(func() {
						runTargetWorker(ctx, cfg, sem, target, pullFn, updater,
							func(s PullSnapshot, ctrs []ContainerSnapshot) {
								onPull(i, s, ctrs)
							},
							func(ctrIdx int, cs ContainerSnapshot) {
								onContainer(i, ctrIdx, cs)
							},
						)
					})
				}

				wg.Wait()
			},
		)
	}
	localWG.Wait()

	for _, msg := range updater.Errors() {
		fmt.Fprintln(os.Stderr, msg)
	}

	if canceled || ctx.Err() != nil {
		os.Exit(130)
	}
	if uiErr != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", uiErr)
		os.Exit(1)
	}

	pullErrors := 0
	for _, s := range snaps {
		if s.State == StateError {
			pullErrors++
		}
	}

	reports := updater.Reports()
	if jsonMode {
		if err := printUpdateReports(os.Stdout, reports, cfg.format); err != nil {
			fmt.Fprintf(os.Stderr, "error formatting output: %v\n", err)
			os.Exit(1)
		}
	} else if len(reports) > 0 {
		if cfg.format == "table" {
			if len(discovered.Targets) > 0 {
				fmt.Println()
			}
			if err := printUpdateReports(os.Stdout, reports, cfg.format); err != nil {
				fmt.Fprintf(os.Stderr, "error formatting output: %v\n", err)
				os.Exit(1)
			}
		} else {
			for _, r := range reports {
				if r.Policy != "local" {
					continue
				}
				if r.Updated == "true" {
					fmt.Fprintf(os.Stdout, "  ✔ %s Updated (local)\n", r.Container)
				} else {
					fmt.Fprintf(os.Stdout, "  ✗ %s %s (local)\n", r.Container, r.Updated)
				}
			}
		}
	}

	if pullErrors > 0 || updater.Failed() {
		os.Exit(1)
	}
}

func runTargetWorker(
	ctx context.Context,
	cfg config,
	sem chan struct{},
	target PullTarget,
	pullFn func(context.Context, PullTarget, func(PullSnapshot)) PullSnapshot,
	updater *unitUpdater,
	onPull func(PullSnapshot, []ContainerSnapshot),
	onContainer func(int, ContainerSnapshot),
) {
	if sem != nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
	}

	snap := func() PullSnapshot {
		if sem != nil {
			defer func() { <-sem }()
		}
		return pullFn(ctx, target, func(s PullSnapshot) {
			onPull(s, nil)
		})
	}()

	containers := make([]ContainerSnapshot, len(target.Containers))
	switch snap.State {
	case StateError:
		cs := ContainerSnapshot{
			State:      ContainerError,
			Detail:     snap.ErrorMsg,
			StartedAt:  snap.StartedAt,
			FinishedAt: snap.FinishedAt,
		}
		for i := range containers {
			containers[i] = cs
		}
		onPull(snap, containers)
		return
	case StateUpToDate:
		cs := ContainerSnapshot{
			State:      ContainerUpToDate,
			StartedAt:  snap.StartedAt,
			FinishedAt: snap.FinishedAt,
		}
		for i := range containers {
			containers[i] = cs
		}
		onPull(snap, containers)
		return
	case StatePulled:
		stale, staleIdx, upToDateIdx := partitionTargetContainers(target, snap)
		if len(stale) == 0 {
			snap.State = StateUpToDate
			cs := ContainerSnapshot{
				State:      ContainerUpToDate,
				StartedAt:  snap.StartedAt,
				FinishedAt: snap.FinishedAt,
			}
			for i := range containers {
				containers[i] = cs
			}
			onPull(snap, containers)
			return
		}

		for _, idx := range upToDateIdx {
			containers[idx] = ContainerSnapshot{
				State:      ContainerUpToDate,
				StartedAt:  snap.StartedAt,
				FinishedAt: snap.FinishedAt,
			}
		}

		if cfg.noRestart {
			for _, idx := range staleIdx {
				containers[idx] = ContainerSnapshot{
					State:      ContainerPulled,
					StartedAt:  snap.StartedAt,
					FinishedAt: snap.FinishedAt,
				}
			}
			onPull(snap, containers)
			return
		}

		if ctx.Err() != nil {
			for _, idx := range staleIdx {
				containers[idx] = ContainerSnapshot{
					State:     ContainerPending,
					StartedAt: snap.StartedAt,
				}
			}
			onPull(snap, containers)
			return
		}

		if len(target.Containers) == 1 {
			containers[0] = ContainerSnapshot{
				State:     ContainerRestarting,
				StartedAt: snap.StartedAt,
			}
		} else {
			for _, idx := range staleIdx {
				containers[idx] = ContainerSnapshot{
					State:     ContainerPending,
					StartedAt: snap.StartedAt,
				}
			}
		}
		onPull(snap, containers)

		updater.UpdateUnits(ctx, stale, func(unit string, state ContainerState, detail string) {
			var finishedAt time.Time
			switch state {
			case ContainerUpdated, ContainerSkipped, ContainerError:
				finishedAt = time.Now()
			}
			cs := ContainerSnapshot{
				State:      state,
				Detail:     detail,
				StartedAt:  snap.StartedAt,
				FinishedAt: finishedAt,
			}
			for _, idx := range staleIdx {
				if target.Containers[idx].Unit == unit {
					onContainer(idx, cs)
				}
			}
		})
	}
}

func parseEnvBool(raw string) bool {
	v, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(raw)))
	if err != nil {
		return false
	}
	return v
}

func resolveVersion() string {
	info, _ := debug.ReadBuildInfo()
	return formatVersion(version, info)
}

func formatVersion(override string, info *debug.BuildInfo) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if info != nil {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
		var rev string
		var modified bool
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = strings.TrimSpace(s.Value)
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if rev != "" {
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if modified {
				return rev + "-dirty"
			}
			return rev
		}
	}
	return "dev"
}

func parseFormat(raw string, dryRun bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "":
		return "", nil
	case "table":
		return "table", nil
	case "json":
		return "json", nil
	}
	if dryRun {
		return trimmed, nil
	}
	return "", fmt.Errorf("invalid --format %q: must be \"table\" or \"json\" (Go templates are only supported with --dry-run)", trimmed)
}

func writeEmptyDiscovery(out io.Writer, jsonMode, rootless bool) {
	if jsonMode {
		fmt.Fprintln(out, "[]")
		return
	}
	fmt.Fprintln(out, "No running containers with io.containers.autoupdate (and PODMAN_SYSTEMD_UNIT) found.")
	if !rootless {
		fmt.Fprintln(out, "Checked rootful Podman; if your containers are rootless, re-run with --rootless or set PAU_ROOTLESS=1.")
	}
}

func runPodmanAutoUpdate(ctx context.Context, cfg config) int {
	args := []string{"auto-update"}
	if cfg.authfile != "" {
		args = append(args, "--authfile", cfg.authfile)
	}
	if cfg.dryRun {
		args = append(args, "--dry-run")
	}
	if cfg.format != "" && cfg.format != "table" {
		args = append(args, "--format", cfg.format)
	}
	if !cfg.rollback {
		args = append(args, "--rollback=false")
	}
	if !cfg.tlsVerify {
		args = append(args, "--tls-verify=false")
	}

	cmd := exec.CommandContext(ctx, cfg.podmanBin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return 130
		}
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			if code := ee.ExitCode(); code > 0 {
				return code
			}
			return 1
		}
		fmt.Fprintf(os.Stderr, "error running podman auto-update: %v\n", err)
		return 1
	}
	return 0
}

func checkSudoPath(path string) error {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s not found; run via sudo directly, as root, or pass --rootless", path)
		}
		return err
	}
	return nil
}

func buildSudoArgs(sudoPath, exePath, authfile, envAuthfile string, origArgs []string) []string {
	argv := []string{sudoPath, "--", exePath}
	// Preserve REGISTRY_AUTH_FILE across sudo's env_reset if --authfile wasn't passed.
	if authfile == "" && envAuthfile != "" {
		forwarded := envAuthfile
		if abs, err := filepath.Abs(envAuthfile); err == nil {
			forwarded = abs
		}
		argv = append(argv, "--authfile", forwarded)
	}
	argv = append(argv, origArgs...)
	return argv
}

func reexecWithSudo(authfile string) int {
	if err := checkSudoPath(defaultSudoPath); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error resolving executable path: %v\n", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}

	argv := buildSudoArgs(defaultSudoPath, exe, authfile, os.Getenv("REGISTRY_AUTH_FILE"), os.Args[1:])

	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintln(os.Stderr, "pau: elevating via sudo for rootful Podman (use --rootless or PAU_ROOTLESS=1 for rootless)")
	}

	if err := syscall.Exec(defaultSudoPath, argv, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "error elevating with %s: %v\n", defaultSudoPath, err)
		return 1
	}
	return 0
}
