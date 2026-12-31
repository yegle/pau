# Podman Auto-Update CLI (`pau`)

*   **Author:** Yuchen Ying
*   **Status:** Approved
*   **Date:** 2026-12-30

--------------------------------------------------------------------------------

## Overview

`pau` (Podman Auto-Update) is a standalone open-source Go CLI wrapper (`github.com/yegle/pau`, MIT license) for updating systemd-managed Podman containers. It discovers running containers labeled with `io.containers.autoupdate` and `PODMAN_SYSTEMD_UNIT`, deduplicates registry image pulls by `Image` (giving explicit per-container `io.containers.autoupdate.authfile` labels precedence over the default authfile and warning on `stderr` when distinct explicit labels conflict), pulls images concurrently while rendering live per-image byte progress in a Bubble Tea v2 TUI (or plain text when non-interactive), and restarts stale systemd units sequentially per image target—keeping single-row rendering for single-container images (`N == 1`), expanding shared-image targets (`N > 1`) into a parent image row plus indented per-container child rows, checking and restarting `local`-policy containers in a background goroutine concurrently with registry pulls, buffering restart/rollback errors until the UI exits, rolling back to the previous image ID if a unit restart fails, and skipping remaining unstarted siblings referencing a reverted image tag.

## The Problem

Podman's built-in `podman auto-update` command checks and pulls container images sequentially and provides no live per-image download progress when run interactively. On a host running many systemd-managed containers (including multiple containers sharing the same image tag), operators face three recurring friction points:

1.  **Slow serial pulls**: Checking and downloading images one by one wastes wall-clock time when multiple registries or large layers are involved.
2.  **Opaque progress**: Without a live multi-row progress view, operators cannot see which images are actively downloading, how many bytes remain, or which targets are already up to date.
3.  **Rootful `sudo` ergonomics**: Running rootful updates from a non-root shell requires manually invoking `sudo` while preserving `REGISTRY_AUTH_FILE`, which `sudo`'s default `env_reset` strips.

`pau` addresses these issues as a thin CLI orchestrator around the existing `podman` and `systemctl` binaries rather than reimplementing container runtime or registry logic.

## Goals

*   Discover running containers with `io.containers.autoupdate` (`registry` or `local`) and `PODMAN_SYSTEMD_UNIT` labels using `podman ps --filter label=io.containers.autoupdate --format json`, matching Podman's core filtering rules.
*   Deduplicate registry pulls by `Image` alone (explicit per-container `io.containers.autoupdate.authfile` labels override the default authfile, emitting a deterministic `stderr` warning before UI start if distinct explicit labels conflict), and run `podman pull` concurrently with a worker pool bounded by `runtime.NumCPU()`.
*   Restart each updated `registry` target's stale systemd units sequentially per unit immediately after its pull finishes (releasing the pull semaphore first so slow restarts do not block in-flight pulls), while a single background goroutine inspects and restarts `local`-policy containers sequentially concurrently with registry pulls.
*   Coordinate concurrent restarts with per-unit locking (`unitUpdater.UpdateUnits`), optional rollback (`podman tag <oldImageID> <image>` + unit restart, enabled by default), loop-local tag-revert short-circuiting (`ContainerSkipped`, omitted from `updateReport`), and buffered error collection so stderr output never corrupts an active TUI.
*   Drive both single-container (`N == 1`) and shared-image (`N > 1`) targets from a single pull-plus-container state model (`PullSnapshot` + `ContainerSnapshot`) and lifecycle callback (`UnitEventFunc`): preserve single-row rendering for `N == 1`, expand `N > 1` into a short-image-name parent row (disambiguated to full `Image` on cross-registry collision) above alphabetically sorted 2-space-indented child rows, count individual containers in both TUI and `--plain` headers/summaries, sanitize rendered names and error strings via `sanitizeLine`, show live yellow `Rolling back...` states, switch header verbs to `Updating`/`Updated` when restarts are enabled (`Pulling`/`Pulled` when `--no-restart` is set), collapse up-to-date containers individually, and fall back to plain flat per-container line-by-line output when `stdin` or the UI output stream is not a TTY, `TERM` is unset/`dumb`, or `--plain` is set.
*   Make the final summary report opt-in via `--format` (`table` or `json`, routing UI progress to `stderr` and emitting `[]` on zero results for `json`), printing only compact one-line summaries for `local`-policy containers when `--format` is omitted, and return consistent exit codes (`0`, `1`, `2`, `130`).
*   Automatically re-exec via `/usr/bin/sudo` (with `"--"` separator, interactive TTY `stderr` notice, and actionable missing-`sudo` error) when invoked as non-root without `--rootless` (defaulting from `PAU_ROOTLESS=1`), forwarding an absolutized `REGISTRY_AUTH_FILE` as `--authfile` when `--authfile` is unset, while handling `--version`, positional argument rejection, and `--format` validation before elevation.
*   Ensure locale, terminal, and packaging portability: pin `LC_ALL=C` on `podman pull`, measure/pad UI columns by UTF-8 display-cell width (and truncate columns in the interactive TUI), provide `DESTDIR` staging without embedded `sudo` in `Makefile`, and publish static `CGO_ENABLED=0` Linux binaries (`linux/amd64`, `linux/arm64`) with `SHA256SUMS` via GitHub Actions.

## Non-Goals

*   **Reimplementing `--dry-run`**: `--dry-run` is delegated directly to `podman auto-update --dry-run`.
*   **Direct Podman API / library integration**: The tool shells out to `podman` and `systemctl` rather than calling the Podman REST/varlink socket or embedding `containers/image`.
*   **Managing non-systemd or stopped containers**: Containers without `PODMAN_SYSTEMD_UNIT`, or containers not currently running, are ignored.
*   **Image pruning**: Old or dangling images left behind after an update are not automatically removed.
*   **Full upstream `podman auto-update` edge-case parity**: Pod-wide rollback semantics, `io.containers.autoupdate.image` overrides, and custom Go template `--format` strings in normal (non-`--dry-run`) mode are out of scope (`--dry-run` forwards Go templates directly to `podman auto-update --dry-run`).
*   **Rendering `local`-policy containers inside the Bubble Tea TUI**: Local containers run in a background goroutine and report after `RunUI` completes; adding them as TUI rows is out of scope.
*   **Systemd dependency graph ordering**: `unitUpdater` locks per unit name and restarts distinct units concurrently; enforcing cross-unit restart ordering beyond systemd's own unit dependencies is out of scope.
*   **Single-restart deduplication across distinct images sharing one `.kube` unit**: Standard Quadlet `.container` units are 1:1 with systemd units, so each container has its own `PODMAN_SYSTEMD_UNIT`. Coalescing restarts across multiple `PullTarget`s sharing one multi-container `.kube` unit is out of scope (per-unit locking serializes them instead).
*   **Rootless-by-default privilege mode**: Rootful-by-default auto-elevation is intentionally retained; users can opt into rootless mode via `--rootless` or `PAU_ROOTLESS=1`.
*   **Supporting `doas`, `run0`, `pkexec`, or multi-distro `sudo` path probing**: Auto-elevation invokes `/usr/bin/sudo` exclusively to avoid `PATH`-hijacking risks and distro-specific path maintenance; users on NixOS, Guix, or non-`sudo` setups can invoke `sudo pau` directly, run as root, or pass `--rootless`.
*   **Downgrading Go or `encoding/json/v2`**: The module remains on `go 1.27` with `encoding/json/v2`; prebuilt static binaries on GitHub Releases cover hosts without Go 1.27 installed.
*   **Adding `--jobs` or capping `runtime.NumCPU()` pull concurrency**: Concurrency remains `max(runtime.NumCPU(), 1)` for homelab hosts.
*   **Adding `//go:build linux` constraints across Go files**: Linux-only status (and openness to contributions) is documented in `README.md` instead.
*   **Group-wide transactional rollback of already-healthy siblings**: Failing to restart one container keeps already-restarted healthy siblings running and skips only remaining unstarted siblings referencing the reverted image tag.
*   **Live healthcheck retry counters (`N/M`)**: Displaying live startup healthcheck retry counts during `Restarting...` and `Rolling back...` is deferred to `### Future Improvements`.
*   **Pre-pull "catch up" restarts or replacing `podman tag` rollback with transient systemd drop-ins**: `pau` does not run a preliminary restart pass to unify starting `ImageID`s and keeps upstream-aligned `podman tag <oldImageID> <image>` + `systemctl [--user] restart <unit>` rollback.

## Open Questions

*   **`--dry-run` parity**: Delegating `--dry-run` directly to `podman auto-update --dry-run` avoids reimplementing remote digest checks, but can diverge from this tool's `Discover` filtering. Is direct delegation acceptable permanently?
*   **Rollback failure handling**: In `rollbackUnit`, if `podman tag <oldImageID> <image>` fails, the error is buffered for stderr reporting and `systemctl restart` still runs against the new image. Should rollback abort the restart when re-tagging fails, and should rollback cover unchanged sibling containers sharing the same unit?
*   **PTY progress parsing durability**: Live byte progress and pulled-image ID extraction rely on regexes over `containers/image` `mpb` terminal output inside a 40×200 PTY. If upstream changes progress formatting, should this stay a best-effort parser or migrate to a structured Podman API?

## Critical User Journeys (CUJs)

### CUJ 1: Interactive Rootful Update (Single-Container and Shared-Image Targets)

*   **Given**: A host running multiple rootful systemd-managed Podman containers labeled `io.containers.autoupdate=registry` and `PODMAN_SYSTEMD_UNIT=<unit>` (including single-container targets and a shared-image group such as `web-a` and `web-b` sharing `docker.io/library/nginx:latest`), invoked from a non-root interactive TTY.
*   **When**: The operator runs `pau`.
*   **Then**: The binary prints a one-line `stderr` notice and re-execs itself under `/usr/bin/sudo --` (preserving an absolutized `REGISTRY_AUTH_FILE` as `--authfile` if set), pulls deduplicated images in parallel while displaying live per-image progress bars under container-counted `[+] Updating X/Y`, renders single-container targets on one row and shared-image targets as a short-image-name parent row (freezing at green `✔ Pulled`) above 2-space-indented alphabetically sorted child rows (`· <name> (pending)` → `⠋ <name> Restarting...` → `✔ <name> Updated` sequentially), hides up-to-date containers individually behind `· Z up to date`, and exits without printing a duplicate summary table (unless `--format` is specified).

### CUJ 2: Non-Interactive or Scripted Update

*   **Given**: A cron job, systemd timer, or piped shell (non-TTY stdout) or an explicit `--plain` flag.
*   **When**: The operator runs `pau --plain --format json` (or redirects stdout).
*   **Then**: The tool skips the Bubble Tea TUI, routes `[+] Updating N container(s)...` (or `Pulling` with `--no-restart`) and flat per-container completion/skipped/error lines to `stderr` when `--format json` is active, restarts changed units per target sequentially (and across distinct images concurrently), and emits strictly valid JSON (`[]` on zero updates/discovery, omitting untouched skipped siblings) to `stdout` (or an aligned table for `--format table`) sorted by `(Unit, Container)`.

### CUJ 3: Failed Restart with Automatic Rollback and Tag-Revert Short-Circuiting

*   **Given**: Three stale containers (`app-a`, `app-b`, `app-c`) share `ghcr.io/org/app:latest`, `--rollback` is true (default), `app-a.service` restarts cleanly, and `app-b.service` fails `systemctl restart` while other targets may still be pulling.
*   **When**: `unitUpdater.UpdateUnits` restarts the group sequentially.
*   **Then**: `app-a` transitions to `✔ Updated` and stays running; `unitUpdater` acquires `app-b.service`'s per-unit mutex, emits `ContainerRollingBack` (yellow `Rolling back...`), re-tags `app-b`'s previous `ImageID` back to `ghcr.io/org/app:latest` via `podman tag`, restarts `app-b.service` again, buffers all error lines instead of writing to stderr, updates `app-b`'s row to `✗ Error: rolled back (restart failed)` (or `✗ Error: rollback failed` if the rollback restart fails), records `rolled back` (or `failed`) in the report, records `ghcr.io/org/app:latest` as reverted so unstarted `app-c` emits `ContainerSkipped` (`· app-c Skipped`, omitted from `updateReport` and never passed to `systemctl`), flushes all buffered error lines to stderr after `RunUI` exits, and exits with code `1`. Under `--rollback=false`, `app-b` finishes as `✗ Error: restart failed: <err>` (`"failed"` in reports) without rolling back, and `app-c` proceeds to restart independently.

### CUJ 4: Local-Policy Container Update

*   **Given**: A running systemd-managed container labeled `io.containers.autoupdate=local` whose image tag in local storage was rebuilt to a new `ImageID`.
*   **When**: The operator runs `pau` without `--no-restart`.
*   **Then**: A background goroutine (`localWG`) runs concurrently with registry pulls, compares `podman image inspect --format '{{.Id}}' <image>` against each container's running `ImageID` sequentially, restarts stale systemd units sequentially via `unitUpdater.UpdateUnits(ctx, staleLocals, nil)` (skipping any subsequent unit sharing an image tag rolled back within that local batch while continuing unrelated local images), and prints a compact one-line status (`  ✔ <12-char ID> (<name>) Updated (local)` or `  ✗ <12-char ID> (<name>) <status> (local)`) when `--format` is omitted—or includes it in the `--format table`/`json` report.

### CUJ 5: Dry-Run and Pull-Only Modes

*   **Given**: An operator wanting to preview updates or pre-pull images without restarting services.
*   **When**: The operator runs `pau --dry-run` or `pau --no-restart`.
*   **Then**: `--dry-run` forwards flags to `podman auto-update --dry-run` and exits with its exit code; `--no-restart` runs concurrent pulls using `Pulling`/`Pulled` header verbs, finishes stale containers as `✔ Pulled` (hiding up-to-date containers individually), and exits `0` (or `1` if any pull failed) without calling `systemctl`.

### CUJ 6: Recovery After an Aborted or Pull-Only Run

*   **Given**: A prior run pulled a new image ID (via `--no-restart` or a `Ctrl+C`-interrupted run) so the local image store already holds every layer, while the running container still uses the previous `ImageID`.
*   **When**: The operator runs `pau`.
*   **Then**: `podman pull <image>` skips existing blobs and emits the 64-character lowercase hex image ID (with optional `sha256:` prefix); if no image ID line is parsed from PTY output, `RunPull` falls back to `podman image inspect --format '{{.Id}}' <image>`. Because `target.HasSameImageID(pulledImageID)` is false, `isUpToDate` returns false, the pull snapshot finishes as `StatePulled`, and the stale container transitions to `ContainerRestarting` (directly for `N == 1`, or after the atomic terminal handoff for `N > 1`) and its unit is restarted.

### CUJ 7: Partially or Fully Up-to-Date Targets Collapse Out of Progress View

*   **Given**: A running container labeled `io.containers.autoupdate=registry` whose registry image matches the running container's `ImageID`, or a shared-image target where `partitionTargetContainers` finds some or zero stale containers.
*   **When**: `pau` checks the target in an interactive TTY or plain mode.
*   **Then**: Each container matching the pulled `ImageID` transitions to `ContainerUpToDate`, disappears from the Bubble Tea TUI body, and increments the header counter (`· Z up to date`). For shared-image targets, the parent row remains visible while at least one child is stale; when all children are up to date, the entire block hides. In plain mode (`--plain` or non-TTY), no per-container line is printed for up-to-date containers, and they are counted in the final `  (Z up to date)` summary line.

### CUJ 8: First-Time Rootless User Invoking `pau`

*   **Given**: A Linux user running rootless Podman containers (managed via Podman Quadlet with `AutoUpdate=registry`) who runs `pau` from an interactive TTY without flags.
*   **When**: The user runs `pau`.
*   **Then**: Instead of hitting an unexplained `sudo` prompt and seeing only an empty discovery message, the operator sees a `stderr` notice before elevation (`pau: elevating via sudo for rootful Podman (use --rootless or PAU_ROOTLESS=1 for rootless)`). If zero rootful containers exist, `stdout` prints the empty-discovery message followed by `Checked rootful Podman; if your containers are rootless, re-run with --rootless or set PAU_ROOTLESS=1.`. Setting `PAU_ROOTLESS=1` makes subsequent `pau` runs rootless without repeating `--rootless`.

### CUJ 9: Version Check, Invalid Arguments, and Missing `/usr/bin/sudo`

*   **Given**: A non-root user running `pau --version`, `pau --help`, `pau help`, `pau --format yaml`, or running `pau` on a host without `/usr/bin/sudo`.
*   **When**: The operator invokes the command.
*   **Then**: `pau --version` prints `pau <version>` to `stdout` and exits `0` without elevating; `pau --help` prints the custom synopsis, rootful-by-default note, plain-English flag descriptions, and exit codes; unexpected positional arguments (`pau help`) and invalid formats (`pau --format yaml`) fail immediately before elevation on `stderr` with exit `2`; and when `/usr/bin/sudo` is absent, `pau` prints `error: /usr/bin/sudo not found; run via sudo directly, as root, or pass --rootless` to `stderr` and exits `1`.

## Technical Plan (Architecture)

`pau` is a single-package Go binary (`package main`, `module github.com/yegle/pau`, Go `1.27` with `encoding/json/v2`) split into five source files by pipeline stage: CLI orchestration, container discovery, PTY pull parsing, terminal UI, and systemd unit update/rollback.

### End-to-End Data Flow

```mermaid
flowchart TD
    Start["main(): default rootless from PAU_ROOTLESS, custom flag.Usage, flag.Parse()"] --> VerCheck{"--version?"}
    VerCheck -->|Yes| PrintVer["Print 'pau ' + resolveVersion() to stdout; exit 0"]
    VerCheck -->|No| ArgCheck{"flag.NArg() > 0?"}
    ArgCheck -->|Yes| ErrArgs["Print unexpected args + help hint to stderr; exit 2"]
    ArgCheck -->|No| FmtCheck{"parseFormat(format, dryRun) ok?"}
    FmtCheck -->|No| ErrFmt["Print invalid format error to stderr; exit 2"]
    FmtCheck -->|Yes| SudoCheck{"!rootless && euid != 0?"}
    SudoCheck -->|Yes| Reexec["reexecWithSudo(): checkSudoPath, TTY notice, syscall.Exec /usr/bin/sudo --"]
    SudoCheck -->|No| DryCheck{"--dry-run?"}
    DryCheck -->|Yes| DryRun["runPodmanAutoUpdate(): podman auto-update --dry-run (omit 'table')"]
    DryCheck -->|No| Discover["Discover(): group by Image (explicit authfile overrides default + Warnings), disambiguate colliding shortImageName"]
    Discover --> DiscErr{"Discover err?"}
    DiscErr -->|Yes & ctx canceled| Exit130
    DiscErr -->|Yes| ExitDiscErr["Print err to stderr; exit 1"]
    DiscErr -->|No| PrintWarn["Print discovered.Warnings to stderr"]
    PrintWarn --> EmptyCheck{"0 targets && 0 local?"}
    EmptyCheck -->|Yes| EmptyOut["writeEmptyDiscovery(): '[]' if jsonMode, else message (+ --rootless hint if !rootless)"]
    EmptyCheck -->|No| Updater["newUnitUpdater(cfg); uiOut = stderr if jsonMode else stdout"]
    Updater --> LocalBG["If !noRestart && len(LocalContainers) > 0: localWG.Go(selectUpdatedLocalContainers -> updater.UpdateUnits(..., nil))"]
    Updater --> TargetCheck{"len(Targets) > 0?"}
    TargetCheck -->|No| WaitLocalOnly["localWG.Wait()"]
    LocalBG -.->|completes| WaitLocalOnly
    LocalBG -.->|completes| WaitBoth
    TargetCheck -->|Yes| RunUI["RunUI(uiOut) tracks PullSnapshot + ContainerSnapshot"]
    subgraph Workers["runTargetWorker(): Per-Target Worker Goroutine"]
        direction TD
        Sem["Acquire CPU semaphore (cap = max(NumCPU, 1))"] --> Pull["RunPull() inside 40x200 PTY (LC_ALL=C), tick onPull(s, nil), release semaphore via defer"]
        Pull --> PullOut{"Pull Result"}
        PullOut -->|StateError| FailAll["Atomic onPull(snap, all ContainerError with Detail = ErrorMsg)"]
        PullOut -->|StateUpToDate| HideAll["Atomic onPull(snap, all ContainerUpToDate)"]
        PullOut -->|StatePulled| Part["partitionTargetContainers(target, snap)"]
        Part --> ZeroStale{"len(stale) == 0?"}
        ZeroStale -->|Yes| HideAll
        ZeroStale -->|No| NoRestart{"--no-restart?"}
        NoRestart -->|Yes| EndPull["Atomic onPull(snap, upToDate + ContainerPulled)"]
        NoRestart -->|No| CtxCheck{"ctx.Err() != nil?"}
        CtxCheck -->|Yes| EndPend["Atomic onPull(snap, upToDate + ContainerPending)"]
        CtxCheck -->|No| Handoff["Atomic onPull(snap, upToDate + ContainerRestarting if N==1 else ContainerPending)"]
        Handoff --> UpdateGrp["updater.UpdateUnits(ctx, stale, onUnitEvent): sequential per-unit, loop-local reverted-image skip, rollback if ctx ok"]
    end
    RunUI --> Sem
    FailAll --> WaitBoth["RunUI returns; localWG.Wait()"]
    HideAll --> WaitBoth
    EndPull --> WaitBoth
    EndPend --> WaitBoth
    UpdateGrp --> WaitBoth
    WaitLocalOnly --> FlushErrs["Print updater.Errors() to stderr"]
    WaitBoth --> FlushErrs
    FlushErrs --> CancelCheck{"canceled || ctx.Err() != nil?"}
    CancelCheck -->|Yes| Exit130["Exit 130"]
    CancelCheck -->|No| UIErrCheck{"uiErr != nil?"}
    UIErrCheck -->|Yes| ExitUIErr["Print uiErr to stderr; exit 1"]
    UIErrCheck -->|No| JsonCheck{"jsonMode?"}
    JsonCheck -->|Yes| PrintJson["printUpdateReports(stdout, reports, 'json') (emits '[]' if empty)"]
    JsonCheck -->|No| ReportsCheck{"len(reports) > 0?"}
    ReportsCheck -->|No| ExitCode["Exit 1 if pullErrors > 0 || updater.Failed(), else 0"]
    ReportsCheck -->|Yes| FormatCheck{"--format == 'table'?"}
    FormatCheck -->|Yes| PrintTable["printUpdateReports(stdout, reports, 'table')"]
    FormatCheck -->|No| PrintLocal["Print one-line status for local reports only"]
    PrintJson --> ExitCode
    PrintTable --> ExitCode
    PrintLocal --> ExitCode
```

### Component Breakdown

#### 1. CLI Entry, Privilege Elevation, and Signals ([main.go](../../main.go))

*   **Configuration (`config`)**: Parses standard `flag` options: `--authfile`, `--dry-run`, `--format` (default `""`; optional `table` or `json`, or Go templates in `--dry-run`), `--rollback` (default `true`), `--tls-verify` (default `true`), `--no-restart`, `--plain`, `--rootless` (defaulting from `parseEnvBool(os.Getenv("PAU_ROOTLESS"))`, which calls `strconv.ParseBool(strings.ToLower(strings.TrimSpace(raw)))` and defaults invalid values such as `"yes"` to `false`), `--version`, `--podman` (default `"podman"`), and `--systemctl` (default `"systemctl"`). Registers a custom `flag.Usage` with synopsis, rootful-by-default note, and exit codes. Before elevation, handles `--version` (`resolveVersion()` / `formatVersion()` — precedence: ldflags `version` → non-`"(devel)"` `debug.BuildInfo.Main.Version` → 12-char `vcs.revision` with `"-dirty"` if `vcs.modified == "true"` → `"dev"`), rejects unexpected positional arguments (exit `2`), and normalizes/validates `--format` via `parseFormat` (lowercasing `table`/`json` even under `--dry-run`, preserving trimmed casing for Go templates under `--dry-run`, and returning `invalid --format %q: must be "table" or "json" (Go templates are only supported with --dry-run)` with exit `2` on invalid values).
*   **Privilege Elevation (`reexecWithSudo`)**: When `--rootless` is false and `os.Geteuid() != 0`, verifies `/usr/bin/sudo` exists (`checkSudoPath`, returning an actionable error on `os.ErrNotExist` and passing through other `os.Stat` errors verbatim), resolves the current binary via `os.Executable()` and `filepath.EvalSymlinks()`, constructs `argv` via `buildSudoArgs` with `"--"` separating `sudo` flags from the executable and forwarding an absolutized `REGISTRY_AUTH_FILE` as `--authfile` when `--authfile` is unset, prints a one-line `stderr` notice when `stdin` is a TTY, and replaces the process via `syscall.Exec("/usr/bin/sudo", argv, os.Environ())` (leaving environment scrubbing to `sudo`).
*   **Dry-Run Delegation (`runPodmanAutoUpdate`)**: When `--dry-run` is set, executes `podman auto-update` with inherited stdin/stdout/stderr, forwarding `--authfile`, `--dry-run`, `--format` (omitted when normalized to `"table"`), `--rollback=false`, and `--tls-verify=false`, returning `130` on context cancellation, `ee.ExitCode()` (or `1` if signal-killed), or `0`.
*   **Concurrent Pull-and-Restart Orchestration**:
    *   If `Discover` returns an error, exits `130` when `ctx.Err() != nil`; otherwise prints the error to `os.Stderr` and exits `1`.
    *   Immediately after `Discover` succeeds (before `RunUI` starts), prints each pre-prefixed entry in `discovered.Warnings` verbatim to `os.Stderr`.
    *   If `Discover` returns zero registry targets and zero local containers, calls `writeEmptyDiscovery`: prints `[]` to `stdout` in `--format json` mode, or prints `No running containers with io.containers.autoupdate (and PODMAN_SYSTEMD_UNIT) found.` (plus a `--rootless` / `PAU_ROOTLESS=1` hint when running rootful) and exits `0`.
    *   Instantiates a shared `updater := newUnitUpdater(cfg)`. When `!cfg.noRestart && len(discovered.LocalContainers) > 0`, launches a single background goroutine (`localWG.Go`) running `selectUpdatedLocalContainers` and `updater.UpdateUnits(ctx, staleLocals, nil)` concurrently with `RunUI`.
    *   When `len(discovered.Targets) > 0`, routes `RunUI` to `os.Stderr` when `--format json` is active (else `os.Stdout`), fanning out one `runTargetWorker` goroutine per `PullTarget` sharing `sem` (`cap = max(runtime.NumCPU(), 1)`).
    *   `runTargetWorker` acquires `sem` (when non-nil, returning immediately without calling `onPull`/`onContainer` if `ctx.Done()` fires while waiting, leaving the target at `StatePending`/`ContainerPending`), runs `pullFn` (`RunPull`) inside a closure with `defer func() { <-sem }()` so restart latency never starves in-flight pulls (streaming ticks via `onPull(s, nil)`), and then allocates a fresh `[]ContainerSnapshot` slice for one atomic terminal `onPull(snap, containers)` handoff (never mutating it after sending):
        *   On `StateError`: populates all entries with `ContainerError` (`Detail: snap.ErrorMsg` verbatim) and returns.
        *   On `StateUpToDate`: populates all entries with `ContainerUpToDate` and returns.
        *   On `StatePulled`: calls `partitionTargetContainers(target, snap)` before calling `onPull`. If zero stale containers remain, downgrades `snap.State = StateUpToDate` and sets all containers to `ContainerUpToDate`. Otherwise marks up-to-date indices `ContainerUpToDate`, marks stale indices `ContainerPulled` under `--no-restart` (or `ContainerPending` if `ctx.Err() != nil`), or—when proceeding to restart—sets `containers[0]` to `ContainerRestarting` directly for `N == 1` and stale indices to `ContainerPending` for `N > 1`, emits `onPull(snap, containers)`, and calls `updater.UpdateUnits(ctx, stale, onUnitEvent)`, fanning each unit event to every stale index matching `unit` (setting `StartedAt: snap.StartedAt`, and `FinishedAt: time.Now()` on `ContainerUpdated`, `ContainerSkipped`, and `ContainerError`).
*   **Post-UI Flushing, Reporting, and Exit Codes**:
    *   After `RunUI` (if run) and `localWG.Wait()` complete, flushes every line in `updater.Errors()` to `os.Stderr` *before* checking cancellation (`canceled || ctx.Err() != nil` → exit `130`) or `uiErr != nil` (print to stderr → exit `1`).
    *   Counts `StateError` snapshots in `pullSnaps` (`pullErrors`, covering pull failures), combined with `updater.Failed()` (covering restart/rollback failures) for exit code `1`.
    *   In `--format json` mode, unconditionally calls `printUpdateReports(os.Stdout, reports, "json")` (emitting `[]` when empty) before checking error exit codes. Otherwise, when `len(reports) > 0`: calls `printUpdateReports` for `"table"` (preceded by a blank line when `len(discovered.Targets) > 0`), or prints compact one-line `✔`/`✗` summaries only for `Policy == "local"` reports when `--format` is omitted.
    *   Exits `1` if `pullErrors > 0 || updater.Failed()`, or `0` otherwise.

#### 2. Container Discovery and Deduplication ([discover.go](../../discover.go))

*   **Query**: `Discover` runs `podman ps --filter label=io.containers.autoupdate --format json` (formatting `*exec.ExitError` as `podman ps failed: %s` with trimmed `ee.Stderr`) and unmarshals the JSON array into `[]listContainer` (`Id`, `Image`, `ImageID`, `Labels`, `Names`) using `encoding/json/v2`. Empty output or `null` returns an empty `DiscoverResult`. When `defaultAuthfile == ""`, `parseContainers` reads `os.Getenv("REGISTRY_AUTH_FILE")`.
*   **Filtering**: Mirrors Podman's `pkg/autoupdate.assembleTasks` core rules:
    *   Requires non-empty (trimmed) `PODMAN_SYSTEMD_UNIT` label and non-empty `Image`; falls back `ContainerInfo.Name` to `shortImageName(c.Image)` when `c.Names` is empty or `c.Names[0] == ""`.
    *   Routes `io.containers.autoupdate=local` containers into `DiscoverResult.LocalContainers` (preserving `podman ps` order, not sorted).
    *   Routes `io.containers.autoupdate=registry` containers into `DiscoverResult.Targets`; ignores any other policy value.
    *   Normalizes `ImageID` by trimming whitespace and stripping any `sha256:` prefix.
*   **Deduplication, Authfile Precedence & Naming**: Groups `registry` containers by `Image` alone, collecting explicit non-empty `io.containers.autoupdate.authfile` labels (checked via raw `v != ""`, without `strings.TrimSpace`) separately from `defaultAuthfile`. When any container in a group sets an explicit label, `parseContainers` deduplicates and sorts those labels, sets `PullTarget.Authfile` to the lexicographically first explicit label, and appends a deterministic pre-prefixed warning (`warning: conflicting io.containers.autoupdate.authfile labels for <image>: using <chosen> (ignoring <rest>)`) to `DiscoverResult.Warnings` (sorted) when multiple distinct explicit labels exist; otherwise it falls back to `defaultAuthfile`. Within each `PullTarget`, containers are sorted by `Name`. `formatDisplayName` sets `DisplayName` to `containers[0].Name` for `N == 1` and `shortImageName(image)` for `N > 1`; if two or more `N > 1` targets share the same `shortImageName`, all colliding targets overwrite `DisplayName` with full `Image`. Targets sort deterministically by `(DisplayName, Image)`.

#### 3. PTY Execution and Progress Parsing ([progress.go](../../progress.go))

*   **PTY Pull (`RunPull`)**: Emits an initial `StateRunning`/`"Resolving"` snapshot via `onUpdate`, then launches `podman pull [--authfile ...] [--tls-verify=false] <image>` with `LC_ALL=C` pinned inside a 40×200 PTY via `github.com/creack/pty` (`pty.StartWithSize`; immediate `StateError` with `err.Error()` if starting fails). Using a PTY forces `containers/image` to emit live `mpb` byte-level progress bars, and the 200-column width prevents line wrapping mid-token. Reads 4 KiB chunks until any non-nil read error (`io.EOF` or `syscall.EIO` expected on Linux when the PTY slave closes), feeding each chunk to `pullParser` and emitting updated `PullSnapshot` values via `onUpdate`. If `cmd.Wait()` fails with empty `ErrorMsg`, sets `"canceled"` when `ctx.Err() != nil` or `waitErr.Error()` otherwise.
*   **Stream Parser (`pullParser`)**:
    *   Strips ANSI CSI/OSC escape sequences (`ansiRE`), normalizes `\r` to `\n`, and carries incomplete trailing lines in `partial` until the next chunk or `Flush()`.
    *   Tracks coarse stages from known `containers/image` prefixes: `Trying to pull ` → `"Resolving"`, `Getting image source signatures` → `"Checking"`, blob copy activity → `"Downloading"` (unconditionally on `sizePairRE`, or from `"Resolving"`/`"Checking"` on `done`), `Copying config ` / `Writing manifest to image destination` → `"Finalizing"`.
    *   Extracts `Error:` lines into `lastError` and standalone 64-character lowercase hex lines (with optional `sha256:` prefix via `hexIDRE`) into `pulledImageID` (normalized via `normalizeImageID`).
    *   Parses `Copying blob <8-64 lowercase hex> <rest>` lines (`copyBlobRE`) into per-blob `blobProgress` records (`current`, `total`, `done`, `skipped`), handling `skipped: already exists`, byte pairs (`sizePairRE` matches `[KMGTP]?i?[bB]`, while `parseByteSize` converts IEC `KiB`/`MiB`/`GiB`/`TiB` and SI `KB`/`MB`/`GB`/`TB`, falling back to multiplier `1` for `PiB`/`PB` or unknown units; `current` grows monotonically and clamps to `total`), and `done` markers.
    *   `Snapshot()` aggregates total/current bytes across non-skipped blobs with known totals plus completed/skipped/total blob counts; `formatBytes(b int64) string` formats byte counts as `GiB`, `MiB`, `KiB`, or `B`.
*   **Pull & Container States (`PullState`, `ContainerState`, `ContainerSnapshot`)**: `PullState` covers image-pull lifecycle only: `StatePending`, `StateRunning`, `StatePulled`, `StateUpToDate`, and `StateError`. Per-container lifecycle lives in `ContainerState` (`ContainerPending`, `ContainerRestarting`, `ContainerRollingBack`, `ContainerPulled`, `ContainerUpdated`, `ContainerUpToDate`, `ContainerSkipped`, `ContainerError`) and the value struct `ContainerSnapshot` (`State`, `Detail`, `StartedAt`, `FinishedAt` — no reference fields).
*   **Up-to-Date Detection (`isUpToDate`)**: After `podman pull` exits cleanly (falling back to `podman image inspect --format '{{.Id}}'` if no hex ID was parsed from PTY output), marks `StateUpToDate` if `pulledImageID` is known and `target.HasSameImageID(pulledImageID)` is true for every container in the target. Only when `pulledImageID` is unavailable does it fall back to checking `!sawDownload && len(p.blobs) > 0` with every seen blob marked `skipped`. Otherwise marks `StatePulled`.

#### 4. Terminal UI ([ui.go](../../ui.go))

*   **Mode Selection (`RunUI`)**: `RunUI(ctx, cancel, out, targets, plain, noRestart, runWorkers) ([]PullSnapshot, bool, error)` accepts `runWorkers func(onPull func(targetIdx int, snap PullSnapshot, containers []ContainerSnapshot), onContainer func(targetIdx, containerIdx int, snap ContainerSnapshot))` and calls `shouldUseTUI(out, os.Stdin, plain, os.Getenv("TERM"))`, requiring `!plain`, `TERM` non-empty and not `"dumb"`, and both `out` and `stdin` to be `*os.File` terminals. Non-TTY, dumb-terminal, and `--plain` runs use `runPlainUI` (where `RunUI`'s `onPull` wrapper records `pullSnaps[targetIdx]` under `snapsMu` and forwards non-nil `containers` entries to `runPlainUI`'s `onContainer` callback); interactive TTYs use Bubble Tea v2. Both modes sanitize rendered names and error messages via `sanitizeLine` (stripping `ansiRE`, replacing `unicode.IsControl` runes with `' '`, and collapsing whitespace runs before empty-check `"pull failed"` fallback), measure/pad widths by UTF-8 display cells via `lipgloss.Width`, and share `elapsed(startedAt, finishedAt)`. Truncation and Lip Gloss styling apply only in `pullModel.formatAlignedRow` (`runPlainUI` pads names with `padRight` without truncating or ANSI-styling).
*   **Bubble Tea v2 TUI (`pullModel`)**:
    *   Constructed via `newPullModel(targets, cancel, noRestart)` (`barWidth = 20`, initial `width: 100`; `WindowSizeMsg` ignores `Width <= 20`), storing `pullSnaps []PullSnapshot` and `ctrSnaps [][]ContainerSnapshot` (initialized to `ContainerPending` per container). Runs `tea.NewProgram(model, tea.WithOutput(out), tea.WithContext(ctx))` on the main goroutine while `workerWG.Go` executes `runWorkers` and sends `pullUpdateMsg{targetIdx, snap, containers}`, `containerUpdateMsg{targetIdx, containerIdx, snap}`, and `pullsDoneMsg{}` via `p.Send`.
    *   Uses an unstyled `MiniDot` spinner so `formatRow` / `formatContainerRow` apply `styleCyan` (running/restarting) or `styleYellow` (rolling back) directly at render time. `formatRunningDetail` renders `"%-11s %s %s / %s"` when `TotalBytes > 0`, `Stage + "..."` when `Stage != ""`, or `"Working..."`.
    *   Header counts individual containers across `m.ctrSnaps` (never counting parent image rows): `[+] Updating X/Y · Z up to date (T.Ts)` → `[+] Updated X/Y` when `!noRestart`, or `[+] Pulling X/Y` → `[+] Pulled X/Y` when `noRestart` is true. `ContainerPulled`, `ContainerUpdated`, `ContainerSkipped`, `ContainerError`, and `ContainerUpToDate` count toward `doneContainers`; `ContainerPending`, `ContainerRestarting`, and `ContainerRollingBack` stay excluded until finished.
    *   Body layout (`maxWidth = max(m.width-1, 40)`, skipping targets with `len(t.Containers) == 0`): `N == 1` hides when `ContainerUpToDate`, renders `formatContainerRow(..., indented=false, pullFailed=false)` when `State != ContainerPending && pullSnap.State != StateError`, and otherwise renders `formatRow(..., isParent=false)` (so if `ctx.Err() != nil` after `StatePulled` leaves an `N == 1` container in `ContainerPending`, it renders green `✔ Pulled` whereas `N > 1` renders `· <name> (pending)`). `N > 1` hides the entire block only when every child is `ContainerUpToDate`; otherwise it renders the parent row via `formatRow(..., isParent=true)` followed by 2-space-indented child rows via `formatContainerRow(..., indented=true, pullFailed=pullSnap.State==StateError)` for each non-`ContainerUpToDate` child (`ContainerPending` children inherit `pullSnaps[i].StartedAt`).
    *   Shared `formatAlignedRow` keeps `prefixWidth = 5 + m.nameWidth` identical for top-level (`" <icon> <paddedName>  <detail>"`) and indented (`"   <icon> <paddedName>  <detail>"` with `nameCol = max(m.nameWidth-2, 1)`) rows, right-aligns elapsed time (`availDetail = max(maxWidth-prefixWidth-timeWidth-2, 8)`), and re-applies `styleDetail` on `WindowSizeMsg` truncation for single-color states (`StateRunning` leaves `styleDetail = nil`, so truncating an overflowing `m.bar.ViewAs(pct)` strips its ANSI gradient). `computeTUINameWidth` measures `t.DisplayName` for all targets and `2 + c.Name` only for `N > 1` targets, clamped to `[10, maxNameColumn]`.
    *   Pressing `Ctrl+C` sets `m.canceled = true`, invokes `cancel()` to stop in-flight pulls and restarts, and emits `tea.Quit`.
*   **Plain Output (`runPlainUI`)**: `runPlainUI(out, targets, noRestart, runWorkers)` computes `computePlainNameWidth(targets)` (container names only, clamped to `[10, maxNameColumn]`), prints `[+] Updating N container(s)...` (or `Pulling` when `noRestart` is true), tracks `prevStates [][]ContainerState` and `upToDate` under `mu` (`defer mu.Unlock()`), skips consecutive equal states (`snap.State == prev`), emits one flat `padRight`-aligned line with trailing ` (%.1fs)` per terminal container transition (`  ✔ <name> Pulled (T.Ts)`, `  ✔ <name> Updated (T.Ts)`, `  · <name> Skipped (T.Ts)`, `  ✗ <name> Error: <detail> (T.Ts)` with `"pull failed"` fallback), and appends `  (%d up to date)` if any containers were unchanged.

| Outcome | TUI (`N == 1`) | TUI (`N > 1` Parent) | TUI (`N > 1` Child) | `--plain` | `--format table` / `json` (`Updated`) |
| :--- | :--- | :--- | :--- | :--- | :--- |
| Up to date | *(hidden; `+1` header)* | *(hidden if all children up to date)* | *(hidden; `+1` header)* | *(omitted; `+1` summary)* | *(omitted)* |
| Pulling | `⠋ <name> Downloading ...` | `⠋ <image> Downloading ...` | `· <name> (pending)` *(dim)* | *(none)* | *(n/a)* |
| Pull succeeded (`--no-restart`) | `✔ <name> Pulled` *(green)* | `✔ <image> Pulled` *(green, frozen)* | `✔ <name> Pulled` *(green)* | `  ✔ <name> Pulled (T.Ts)` | *(omitted)* |
| Pull failed | `✗ <name> Error: <err>` *(red)* | `✗ <image> pull failed: <err>` *(red; `pull failed` if empty)* | `✗ <name> aborted, nothing changed` *(red)* | `  ✗ <name> Error: <err> (T.Ts)` | *(omitted)* |
| Restarting | `⠋ <name> Restarting...` *(cyan)* | `✔ <image> Pulled` *(green, frozen)* | `⠋ <name> Restarting...` *(cyan)* | *(none)* | *(n/a)* |
| Rolling back | `⠋ <name> Rolling back...` *(yellow)* | `✔ <image> Pulled` *(green, frozen)* | `⠋ <name> Rolling back...` *(yellow)* | *(none)* | *(n/a)* |
| Updated | `✔ <name> Updated` *(green)* | `✔ <image> Pulled` *(green, frozen)* | `✔ <name> Updated` *(green)* | `  ✔ <name> Updated (T.Ts)` | `"true"` |
| Failed (`--rollback=false`) | `✗ <name> Error: restart failed: <err>` *(red)* | `✔ <image> Pulled` *(green, frozen)* | `✗ <name> Error: restart failed: <err>` *(red)* | `  ✗ <name> Error: restart failed: <err> (T.Ts)` | `"failed"` |
| Failed (rolled back) | `✗ <name> Error: rolled back (restart failed)` *(red)* | `✔ <image> Pulled` *(green, frozen)* | `✗ <name> Error: rolled back (restart failed)` *(red)* | `  ✗ <name> Error: rolled back (restart failed) (T.Ts)` | `"rolled back"` |
| Failed (rollback failed) | `✗ <name> Error: rollback failed` *(red)* | `✔ <image> Pulled` *(green, frozen)* | `✗ <name> Error: rollback failed` *(red)* | `  ✗ <name> Error: rollback failed (T.Ts)` | `"failed"` |
| Skipped (after tag revert) | *(n/a)* | `✔ <image> Pulled` *(green, frozen)* | `· <name> Skipped` *(dim)* | `  · <name> Skipped (T.Ts)` | *(omitted)* |

#### 5. Unit Restart, Rollback, and Reporting ([update.go](../../update.go))

*   **Change Selection**:
    *   `partitionTargetContainers(t, snap) (stale, staleIdx, upToDateIdx)`: For a target in `StatePulled`, splits `t.Containers` into stale vs. up-to-date slices and indices by comparing `normalizeImageID(c.ImageID)` against `normalizeImageID(snap.PulledImageID)` (treating all containers as stale when `pulledID == ""`), returning `nil, nil, nil` for non-`StatePulled` snapshots.
    *   `selectUpdatedLocalContainers`: For `local`-policy containers, runs `podman image inspect --format '{{.Id}}' <image>` (memoizing successful lookups per image; failed inspections are not cached) and includes containers whose running `ImageID` differs from the local image ID.
*   **Sequential Per-Target Restart, Rollback & Short-Circuiting (`unitUpdater`, `rollbackUnit`)**:
    *   `unitUpdater` (`newUnitUpdater(cfg)`) maintains per-unit mutexes (`unitMu map[string]*sync.Mutex`) via `lockUnit(unit)` (releasing `u.mu` before locking the unit mutex), plus mutex-protected `reports`, `errLines`, and `failed` fields exposed via `Reports()` (cloned and sorted by `(Unit, Container)`), `Errors()`, and `Failed()`.
    *   `UpdateUnits(ctx, containers, onEvent)` (`UnitEventFunc`) groups `containers` by sorted `Unit` name and tracks a loop-local `revertedImages map[string]bool`. For each unit, it checks `ctx.Err() != nil` before and immediately after acquiring `lockUnit(unit)` (exiting cleanly without rollback or `ContainerSkipped` when canceled). If any container in the unit references an image in `revertedImages`, it emits `ContainerSkipped` without appending `updateReport` entries and skips restarting that unit. Otherwise it emits `ContainerRestarting`, runs `systemctl [--user] restart <unit>` (`restartSystemdUnit`, appending trimmed combined output as `"%w: %s"` when non-empty), and:
        *   On success: records `"true"`, unlocks, and emits `ContainerUpdated`.
        *   On failure: sets `failed = true`, buffers the error, and—when `u.cfg.rollback && ctx.Err() == nil`—emits `ContainerRollingBack`, calls `rollbackUnit`, records `"rolled back"` or `"failed"`, marks every container's `Image` in `revertedImages`, unlocks, and emits `ContainerError` with `"rolled back (restart failed)"` or `"rollback failed"`. Otherwise (no rollback or canceled context), records `"failed"`, unlocks, emits `ContainerError` with `"restart failed: " + err.Error()`, and breaks if `ctx.Err() != nil` (continuing to the next unit under `--rollback=false`).
    *   `rollbackUnit(ctx, cfg, unit, ctrs) (string, []string)` runs `podman tag <oldImageID> <image>` (skipping containers with `c.ImageID == ""`) and restarts the unit, returning `(status, errLines)` instead of writing directly to stderr.
*   **Output Formatting (`printUpdateReports`)**: Trims and lowercases `format` and emits either a JSON array of `updateReport` (`Unit`, `Container` as `<12-char ID> (<name>)`, `Image`, `Policy`, `Updated`; normalizing `nil` slices to `[]`) when `"json"`, or an aligned `text/tabwriter` (`NewWriter(out, 0, 0, 2, ' ', 0)`) table with header `UNIT\tCONTAINER\tIMAGE\tPOLICY\tUPDATED` when `"table"`, returning an error for unrecognized formats.

### Key Data Types and Exit Codes

| Type / Contract | Role |
| :--- | :--- |
| `DiscoverResult` | Separates deduplicated `Targets []PullTarget` (`registry`) from `LocalContainers []ContainerInfo` (`local`), plus non-fatal `Warnings []string`. |
| `PullTarget` | Deduplicated `Image` pull job with resolved `Authfile`, sorted `Containers`, and `DisplayName`. |
| `PullSnapshot` | Immutable image-pull progress state (`PullState`, `Stage`, byte/blob counters, `PulledImageID`, `ErrorMsg`, timestamps). |
| `ContainerSnapshot` | Immutable per-container lifecycle value struct (`ContainerState`, `Detail`, `StartedAt`, `FinishedAt`). |
| `UnitEventFunc` | Callback (`func(unit string, state ContainerState, detail string)`) reporting per-unit lifecycle transitions from `UpdateUnits`. |
| `unitUpdater` | Thread-safe per-unit restart coordinator with per-unit locking, rollback, tag-revert short-circuiting, and buffered reports/errors. |
| `updateReport` | Per-container restart/rollback result serialized to table or JSON (omitting `ContainerSkipped`). |
| Exit codes | `0`: all pulls and restarts succeeded (or `--version`/`--help`); `1`: discovery, pull, restart, UI, elevation, or formatting error; `2`: invalid flags, unknown `--format`, or unexpected positional args; `130`: `Ctrl+C` / signal cancellation. |

## Alternatives Considered

### Alternative A: Embed `containers/image` and `containers/storage` as Go Libraries

*   **Pros**: Direct in-process Go callbacks for layer progress and pulled image digests, eliminating PTY allocation and regex scraping of `mpb` output.
*   **Cons**: Writing pulled layers into Podman's local store requires embedding both `containers/image` and `containers/storage`, which introduces CGO and native C library dependencies (`gpgme`, `btrfs`, `devmapper`, etc.) or fragile build tags. It also requires replicating host `storage.conf`, `registries.conf`, `policy.json`, and rootless user-namespace setup, risking lock contention or storage-format skew against the host's installed `podman` binary.
*   **Reason for Rejection**: Rejected by author: keeping a pure-Go build and avoiding `containers/storage` version skew outweigh the fragility of PTY progress parsing.

### Alternative B: Podman Unix Socket REST API (`POST /libpod/images/pull`)

*   **Pros**: Pure-Go HTTP client over `/run/podman/podman.sock` (or `$XDG_RUNTIME_DIR/podman/podman.sock`) with no CGO and no direct storage coupling.
*   **Cons**: Requires `podman.socket` to be enabled and running (not guaranteed on minimal or rootless hosts). Podman's libpod pull endpoint streams JSON objects containing raw `stream` text lines rather than structured per-blob byte counts, so text parsing is still required for progress bars.
*   **Reason for Rejection**: Rejected by author: adds a `podman.socket` daemon dependency without providing structured per-blob byte progress.

### Alternative C: Wrap `podman auto-update` Directly

*   **Pros**: Full behavioral parity with upstream Podman (pods, `io.containers.autoupdate.image`, rollback edge cases, and custom Go template formats) with minimal code.
*   **Cons**: Upstream `podman auto-update` pulls images sequentially and provides no live multi-row per-image byte progress UI.
*   **Reason for Rejection**: Rejected by author: serial pulls and lack of live interactive progress are the core problems this tool exists to solve (direct delegation is retained only for `--dry-run`).

### Alternative D: Run `podman pull` with Standard Pipes (No PTY)

*   **Pros**: Avoids `github.com/creack/pty`, Linux `EIO` read handling, and ANSI escape-sequence stripping.
*   **Cons**: `containers/image` suppresses `mpb` byte-level progress bars when stdout/stderr is not attached to a TTY, leaving only coarse start/end lines.
*   **Reason for Rejection**: Rejected by author: non-TTY pipes eliminate live per-blob byte progress.

### Alternative E: Two-Phase Pull-Then-Restart with a Second TUI Phase

*   **Pros**: Guarantees all restarts run sequentially in sorted unit-name order and eliminates the possibility of restarting a shared `.kube` unit twice across two targets.
*   **Cons**: Fast-pulling targets sit idle waiting for the slowest registry pull before restarting; `local`-policy containers also wait until all registry pulls complete.
*   **Reason for Rejection**: Overlapping restarts with slow registry pulls reduces end-to-end wall-clock update time and gives immediate per-service feedback in a single progress view.

### Alternative F: Global Mutex Around All `systemctl restart` Calls

*   **Pros**: Serializes all unit restarts while still allowing them to start as soon as individual pulls finish, avoiding concurrent systemd restart spikes.
*   **Cons**: One slow-starting service (e.g., a database with a 30s health check or slow shutdown) blocks restarts for unrelated services whose images already finished pulling.
*   **Reason for Rejection**: Per-unit mutexes (`unitMu[unit]`) prevent concurrent restarts of the same unit without serializing independent units.

### Alternative G: Bounded Restart Semaphore (Concurrency = `K`)

*   **Pros**: Prevents a large simultaneous `systemctl restart` burst after cached or `--no-restart` pulls without letting a single slow service block all other units.
*   **Cons**: Introduces a concurrency tuning knob (hard-coded or CLI flag) that adds complexity for single-host Quadlet deployments where registry pull times naturally stagger restarts.
*   **Reason for Rejection**: Single-host Quadlet deployments typically update a handful of units at once; unbounded per-unit mutexes keep the implementation minimal while leaving a bounded semaphore straightforward to add later if restart contention appears at scale.

### Alternative H: Always Print the Final Summary Table by Default

*   **Pros**: Preserves backward compatibility for scripts expecting table output on stdout without passing `--format table`.
*   **Cons**: Duplicates every updated and failed registry container right below the finished TUI or plain progress lines during normal interactive use.
*   **Reason for Rejection**: The TUI and plain output already show per-target outcomes; opting into `--format table` or `--format json` keeps interactive output concise while preserving structured output for scripts.

### Alternative I: Switch to Rootless-by-Default or Probe `PATH` / Multi-Distro `sudo` Paths

*   **Pros**: Rootless-by-default matches upstream `podman auto-update` privilege semantics; probing `PATH` or distro-specific paths (`/run/wrappers/bin/sudo`, `/run/privileged/bin/sudo`) supports NixOS/Guix without manual `sudo pau`.
*   **Cons**: Rootless-by-default breaks zero-flag rootful homelab workflows; consulting bare `PATH` introduces a privilege-escalation vector and maintaining distro-specific paths adds platform-specific verification complexity.
*   **Reason for Rejection**: Rejected: rootful-by-default with `/usr/bin/sudo`, `PAU_ROOTLESS=1`, an interactive TTY `stderr` notice, an empty-result `--rootless` hint, and an actionable missing-`sudo` error keeps elevation simple and safe.

### Alternative J: Restructure into `cmd/pau/` and `internal/` Packages or Downgrade `encoding/json/v2`

*   **Pros**: `cmd/pau/` matches multi-binary Go repo layouts; downgrading to `encoding/json` builds on older Go toolchains.
*   **Cons**: `/cmd/pau` breaks clean `go install github.com/yegle/pau@latest`; downgrading adds unnecessary stdlib churn when prebuilt static `CGO_ENABLED=0` binaries on GitHub Releases remove the local Go requirement.
*   **Reason for Rejection**: Rejected: flat root `package main` with `go 1.27`, `encoding/json/v2`, and GitHub Release binaries gives the cleanest install experience.

### Alternative K: Keep `SUDO ?= sudo` in `Makefile` or Add `//go:build linux` Tags

*   **Pros**: `SUDO ?= sudo` lets users run `make install` without typing `sudo`; `//go:build linux` fails non-Linux builds with a single constraint diagnostic.
*   **Cons**: Embedded `$(SUDO)` breaks unprivileged `DESTDIR` staging and `PREFIX=~/.local` installs and compiles as root under `sudo make install`; `//go:build linux` adds boilerplate to every file when the project welcomes cross-platform contributions.
*   **Reason for Rejection**: Rejected: standard `DESTDIR`/`PREFIX` `Makefile` conventions without `$(SUDO)` and documenting Linux-only status in `README.md` are cleaner.

### Alternative L: Shared-Image Alternatives (Transactional Rollback, Flat Leader Bar, Concurrent Restarts, Pre-Pull Catch-Up, Drop-Ins, and `(Image, Authfile)` Keys)

*   **Group-wide transactional rollback**: Rejected because unrelated services sharing a base image (e.g., `postgres:16`) should not incur extra downtime when one sibling fails; per-unit completion with tag-revert skipping avoids tag-clobbering restarts and lets `--plain` flush immediately.
*   **Flat leader pull bar (`(waiting for <leader>...)`)**: Rejected because it arbitrarily elevates the first container name, causing churn if that container turns out to be up to date; a dedicated `shortImageName` parent row identifies the shared image cleanly.
*   **Concurrent shared-image restarts**: Rejected because a rollback running `podman tag <oldImageID> <image>` mid-flight would silently restart siblings onto the old image while reporting `Updated: "true"`.
*   **Pre-pull catch-up restarts / transient systemd drop-ins**: Rejected to avoid double-restart side effects on happy paths or mutating `/run/systemd/system/` units with `daemon-reload`.
*   **Keying `PullTarget` by `(Image, Authfile)` with cross-target image locks**: Rejected because deduplicating by `Image` alone (explicit label precedence + `stderr` warning on conflict) eliminates multi-tier lock hierarchies and pull-vs-rollback races.

--------------------------------------------------------------------------------

## Non-Functional Requirements

*   **Security & Privilege Boundary**:
    *   Auto-elevation invokes `/usr/bin/sudo` exclusively by absolute path (never consulting `PATH`), passes `"--"` before the `os.Executable()` + `filepath.EvalSymlinks()` target, and prints an actionable error if `/usr/bin/sudo` is absent.
    *   `REGISTRY_AUTH_FILE` is preserved across `sudo`'s `env_reset` by forwarding its `filepath.Abs` path as `--authfile` rather than requesting `sudo -E`.
    *   `--tls-verify` defaults to `true`.
    *   `--podman` and `--systemctl` accept arbitrary executable paths; `README.md` explicitly warns operators not to grant unrestricted `NOPASSWD` `sudoers` rules for `pau` to untrusted users.
*   **Performance & Concurrency**:
    *   Registry pulls run concurrently up to `max(runtime.NumCPU(), 1)` workers and are deduplicated by `Image` alone.
    *   Workers release the pull semaphore via `defer` inside the pull closure before invoking `updater.UpdateUnits`, preventing slow unit restarts from starving remaining image pulls.
    *   `PullSnapshot` and `ContainerSnapshot` contain no reference fields; streaming ticks pass `nil` container slices and terminal pull completion transfers ownership of a freshly allocated `[]ContainerSnapshot` slice.
    *   `unitUpdater` releases `u.mu` before acquiring a per-unit mutex and acquires/releases one unit mutex at a time in sorted unit-name order, guaranteeing deadlock freedom while allowing independent images' units to restart concurrently and keeping shared-image unit restarts sequential.
*   **Terminal Output Integrity**:
    *   No non-UI goroutine writes directly to `os.Stderr` or `os.Stdout` while `RunUI` owns `out`; `unitUpdater` buffers all restart/rollback errors until `main()` flushes them after `RunUI` and `localWG.Wait()` complete.
    *   `ui.go` normalizes all rendered target/container names and error strings via `sanitizeLine` (stripping ANSI escapes, replacing control characters with spaces, and collapsing whitespace) so multi-line or escape-laden subprocess output never breaks Bubble Tea height accounting or splits `--plain` lines, while `updater.Errors()` preserves full multi-line diagnostics for post-UI `stderr` flushing.
    *   In plain mode, `runPlainUI` serializes all `fmt.Fprintf(out, ...)` writes under its mutex so concurrent worker callbacks remain race-free and line-atomic.
*   **Platform, Distribution & Packaging**:
    *   Targets Linux (relies on Linux PTY master `syscall.EIO` behavior, `/usr/bin/sudo`, `podman`, and `systemctl`). Builds as a pure-Go binary (`CGO_ENABLED=0`), published for `linux/amd64` and `linux/arm64` with `SHA256SUMS` via tag-triggered GitHub Releases, and supports `DESTDIR` / `PREFIX` staging in `Makefile` without embedded `sudo`.
*   **Backward Compatibility**:
    *   Callers relying on a tabular summary on stdout must pass `--format table` explicitly (or `--format json` for machine-readable output).

## Risks & Mitigations

*   **Unbounded Concurrent Restarts (Scalability Limit)**: Releasing the pull semaphore before `UpdateUnits` means up to `len(Targets) + 1` `systemctl restart` calls (one per registry target worker plus the single `localWG` goroutine) can run concurrently (e.g., after a `--no-restart` pre-pull or when all layers are cached). At single-host Quadlet scale this is handled cleanly by systemd and `containers/storage`; if contention appears on larger hosts, a bounded restart semaphore can be added inside `unitUpdater` without changing its interface.
*   **Cancellation During Active Restarts/Rollbacks (Failure Mode)**: `Ctrl+C` or `SIGTERM` cancels `ctx`, terminating in-flight `systemctl restart` subprocesses while systemd's server-side job may continue asynchronously. `UpdateUnits` checks `ctx.Err() != nil` before and immediately after `lockUnit` (exiting cleanly without emitting `ContainerSkipped` or starting unstarted units), skips `rollbackUnit` when `ctx.Err() != nil` (recording `"failed"` and breaking out of the loop), `runTargetWorker` leaves stale containers `ContainerPending` if `ctx.Err() != nil` before restarts begin, and `main()` flushes `updater.Errors()` to `os.Stderr` before exiting `130`.
*   **Global Tag Rollback Drift for Already-Updated Siblings**: Because Podman resolves tags globally in local storage, if sibling A is already running `newID` (either up to date before the run or restarted earlier in the loop) and sibling B fails and rolls back `<image>` to `oldID`, sibling A keeps running `newID` in memory, but a future crash-restart or manual restart resolves `oldID`. Unstarted siblings are skipped immediately, `pau` exits `1` with buffered `stderr` errors, and the next successful `pau` run restores `<image>` to `newID`.
*   **Conflicting Explicit Authfiles & Mixed Policy on One Image**: If two containers set distinct non-empty `io.containers.autoupdate.authfile` labels for the same `Image` and only the second has valid credentials, picking the lexicographically first label fails with an auth error (mitigated by `DiscoverResult.Warnings` printed to `stderr` before `RunUI` starts). Likewise, mixing `AutoUpdate=local` and `AutoUpdate=registry` on the same image tag can overlap `localWG` with a registry pull or rollback; configuring one policy per image tag avoids cross-policy races.
*   **Inline TUI Height & Long Colliding Image Names**: Expanding `N > 1` groups into `1 + N` rows increases vertical height in Bubble Tea's inline view (up-to-date children collapse immediately into the header), and colliding full image paths longer than `maxNameColumn` (28 cells) right-truncate identically (indented child names underneath remain distinct).
*   **Shared-Unit Partial-Rollback Hazard for `.kube` Pods (Scope Limit)**: Per-unit locking serializes concurrent restarts of a multi-image `.kube` unit, but if Target A restarts the shared unit after Target B has already pulled its new image and the restart fails, Target A's `rollbackUnit` only re-tags Target A's image. Coalescing shared-unit restarts across targets is tracked under `### Future Improvements`.
*   **Silent Skip of Local Image Inspection Errors (Known Limitation)**: `selectUpdatedLocalContainers` skips containers whose `podman image inspect` fails (e.g., an untagged or removed local tag) so a stale local tag does not abort unrelated registry updates.
*   **Security & Privilege Boundary**: Rootful `systemctl restart` and `podman tag` execute with root privileges after `reexecWithSudo`. Unit names and image references come strictly from local `podman ps --format json` output on the host, with no untrusted network input interpolated into shell commands (`exec.CommandContext` invokes binaries directly without a shell). Root-squashed NFS home directories or restrictive SELinux policies can still prevent root from reading a user-owned forwarded `REGISTRY_AUTH_FILE` (documented in `README.md`).
*   **Non-Interactive Non-Root Invocations**: Because the elevation notice is only printed when `stdin` is a TTY, non-root cron/CI runs without `--rootless` or `PAU_ROOTLESS=1` invoke `sudo` non-interactively and fail; `README.md` documents explicit `--rootless` / `PAU_ROOTLESS=1` for `systemd --user` timers and running as root for system timers.
*   **`--format json` Failure & TTY Edge Cases**: Discovery errors, `RunUI` errors (exit `1`), and cancellations (exit `130`) emit no JSON to `stdout`, so pipelines must check exit status before parsing `stdout`. When `stdout` is piped in an interactive session where both `stdin` and `stderr` remain TTYs, Bubble Tea renders on `stderr`; headless scripts can pass `--plain` for plain `stderr` logs.

--------------------------------------------------------------------------------

### Future Improvements

*   **Coalesce shared-unit restarts for `.kube` pods**: Track how many `PullTarget`s reference each `PODMAN_SYSTEMD_UNIT` and defer the unit restart until all member targets have finished pulling.
*   **Bounded restart concurrency**: Add an optional restart semaphore inside `unitUpdater` if large hosts experience D-Bus or `containers/storage` contention during cached-layer bursts.
*   **Include `local`-policy targets in TUI**: Optionally display local-policy containers as rows in `pullModel` when running interactively.
*   **Image pruning (`--prune`)**: Add a `--prune` flag to remove old/dangling images after updates succeed (deferring pruning until after unit restarts complete so rollback retains the previous `ImageID`).
*   **Hardened rollback**: In `rollbackUnit`, abort the rollback `systemctl restart` if `podman tag <oldImageID> <image>` fails, and consider how to handle units with unchanged sibling containers.
*   **Configurable pull concurrency (`--jobs`)**: Allow capping concurrent pulls independently of `runtime.NumCPU()` for rate-limited registries.
*   **Live healthcheck retry counts (`N/M`) during `Restarting...` and `Rolling back...`**: Emit startup healthcheck retry progress through `UnitEventFunc` into `ContainerSnapshot.Detail` without changing the row layout or message types.
*   **Optional collapse of completed shared-image blocks on small terminals**: Collapse finished `N > 1` blocks into a summary line once all children reach terminal states.
*   **Native `--dry-run` parity**: Replace or supplement `podman auto-update --dry-run` delegation with `Discover`-aligned checks so dry-run output cannot diverge from real runs.

--------------------------------------------------------------------------------

## Detailed Implementation Plan

Because this document backfills an as-built design, the file inventory below enumerates every source, test, documentation, CI, and build file that comprises the `pau` repository.

### Implementation File Inventory

#### 1. [go.mod](../../go.mod) and [go.sum](../../go.sum) (Module & Dependencies)

*   **Type / Scope**: Go module manifest (`module github.com/yegle/pau`, Go `1.27`).
*   **Responsibilities & Rationale**: Pins the direct pure-Go dependencies required for PTY execution, TTY detection, and Bubble Tea v2 rendering: `charm.land/bubbletea/v2`, `charm.land/bubbles/v2`, `charm.land/lipgloss/v2`, `github.com/creack/pty`, and `golang.org/x/term`. Uses Go's `encoding/json/v2` standard library package for JSON parsing and marshaling.

#### 2. [Makefile](../../Makefile) and [.gitignore](../../.gitignore) (Build & Installation)

*   **Type / Scope**: Build automation and VCS hygiene.
*   **Responsibilities & Rationale**: `Makefile` defines `BINARY := pau`, `PREFIX ?= /usr/local`, `BINDIR ?= $(PREFIX)/bin`, `DESTDIR ?=`, `build` (`go build -o pau .`), `test` (`go test -race ./...` and `go vet ./...`), decoupled `install` (installs binary with mode `0755` into `"$(DESTDIR)$(BINDIR)"` without embedded `sudo`), `uninstall`, and `clean`. `.gitignore` excludes `/pau` from version control.

#### 3. [main.go](../../main.go) and [main_test.go](../../main_test.go) (CLI Entry, Elevation, and Orchestration)

*   **Type / Scope**: Core CLI entry point and unit tests (`package main`).
*   **Responsibilities & Rationale**:
    *   Defines `config`, `version`, custom `flag.Usage`, and parses CLI flags (`--authfile`, `--dry-run`, `--format` default `""`, `--rollback`, `--tls-verify`, `--no-restart`, `--plain`, `--rootless` defaulting from `PAU_ROOTLESS`, `--version`, `--podman`, `--systemctl`).
    *   Handles `--version` (`resolveVersion` / `formatVersion`), unexpected positional arguments (exit `2`), and `--format` normalization/validation (`parseFormat`, exit `2`) before elevation.
    *   Implements `reexecWithSudo(authfile string) int` with `checkSudoPath("/usr/bin/sudo")`, `buildSudoArgs` (`"--"` separator + absolutized `REGISTRY_AUTH_FILE` forwarding), interactive TTY `stderr` notice, and `syscall.Exec("/usr/bin/sudo", ...)`.
    *   Implements `runPodmanAutoUpdate(ctx, cfg) int` to delegate `--dry-run` directly to `podman auto-update` (omitting `"table"` and mapping cancellation to `130` and signal-killed exits to `1`).
    *   Coordinates `Discover` → print `discovered.Warnings` to `stderr` → `writeEmptyDiscovery` (emitting `[]` for JSON or rootless hint for rootful empty runs) → shared `newUnitUpdater(cfg)` + background `localWG` (`updater.UpdateUnits(ctx, staleLocals, nil)`) + `RunUI` (routed to `stderr` in `--format json` mode, launching `runTargetWorker` per target) → post-UI `updater.Errors()` stderr flush → JSON/table/local reporting, enforcing exit codes `0`, `1`, `2`, and `130`.
    *   `runTargetWorker` manages semaphore acquire/release via `defer` inside the pull closure, calls `partitionTargetContainers` before terminal atomic `onPull(snap, containers)` handoff, propagates `snap.ErrorMsg` verbatim on `StateError`, transitions `N == 1` directly into `ContainerRestarting` (and `N > 1` stale containers from `ContainerPending`), and fans `UpdateUnits` events out to matching `staleIdx` entries sharing `unit`.
    *   `main_test.go` covers `formatVersion`, `parseEnvBool`, `parseFormat`, `buildSudoArgs`, `checkSudoPath`, `runPodmanAutoUpdate`, `writeEmptyDiscovery`, and `runTargetWorker` (`TestRunTargetWorker`).

#### 4. [discover.go](../../discover.go) (Container Discovery and Deduplication)

*   **Type / Scope**: Discovery module (`package main`).
*   **Responsibilities & Rationale**:
    *   Defines `ContainerInfo`, `PullTarget` (with `HasSameImageID(imageID string) bool`), and `DiscoverResult` (including `Warnings []string`).
    *   Implements `Discover(ctx, podmanBin, defaultAuthfile) (DiscoverResult, error)` shelling out to `podman ps --filter label=io.containers.autoupdate --format json` and delegating JSON decoding and grouping to `parseContainers`.
    *   Filters for non-empty `PODMAN_SYSTEMD_UNIT` and `Image`, splits `local` vs. `registry` policies, deduplicates `registry` containers by `Image` alone (explicit per-container `io.containers.autoupdate.authfile` labels override `defaultAuthfile`, choosing the lexicographically first label and recording deterministic `Warnings` on distinct conflicting explicit labels), normalizes `ImageID` (stripping `sha256:`), sets `DisplayName` via `formatDisplayName` (container name for `N == 1`, `shortImageName(image)` for `N > 1`, disambiguated to full `Image` on colliding `N > 1` targets), and sorts containers and targets deterministically.

#### 5. [discover_test.go](../../discover_test.go) (Discovery Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestParseContainers` verifies `parseContainers` across shared-image deduplication (`nginx:latest`), per-container `io.containers.autoupdate.authfile` override vs. default authfile, conflicting explicit authfile label warning and lexicographical selection, cross-registry `shortImageName` disambiguation across `N > 1` targets, `local` policy separation, exclusion of containers lacking `PODMAN_SYSTEMD_UNIT`, and deterministic target sorting.

#### 6. [progress.go](../../progress.go) (PTY Pull Execution and Stream Parser)

*   **Type / Scope**: Subprocess PTY runner and parser (`package main`).
*   **Responsibilities & Rationale**:
    *   Defines `PullState` (`StatePending`, `StateRunning`, `StatePulled`, `StateUpToDate`, `StateError`), `PullSnapshot`, `ContainerState` (`ContainerPending`, `ContainerRestarting`, `ContainerRollingBack`, `ContainerPulled`, `ContainerUpdated`, `ContainerUpToDate`, `ContainerSkipped`, `ContainerError`), and `ContainerSnapshot`.
    *   Implements `pullParser` (`Feed`, `Flush`, `Snapshot`) to strip ANSI CSI/OSC sequences, split `\r`/`\n` lines, track stage transitions (`Resolving`, `Checking`, `Downloading`, `Finalizing`), parse `Copying blob` byte pairs (`sizePairRE` matches `[KMGTP]?i?[bB]`; `parseByteSize` converts IEC/SI units up to `TiB`/`TB`, falling back to `1` for `PiB`/`PB`) and `skipped: already exists` / `done` markers, and capture `Error:` lines and 64-hex-char `PulledImageID` (with optional `sha256:` prefix via `hexIDRE`), plus `formatBytes`.
    *   Implements `RunPull(ctx, podmanBin, target, tlsVerify, onUpdate) PullSnapshot` launching `podman pull` with `LC_ALL=C` pinned (`cmd.Env = append(os.Environ(), "LC_ALL=C")`) in a 40×200 PTY via `creack/pty`, reading until any non-nil read error (`io.EOF`/`syscall.EIO` expected on slave close), falling back to `inspectLocalImageID` when needed, and classifying `StateUpToDate` vs. `StatePulled` via `isUpToDate`.

#### 7. [progress_test.go](../../progress_test.go) (Parser & Up-to-Date Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestPullParserProgressAndDone` verifies ANSI stripping, skipped blob counting, multi-blob byte aggregation, `"Downloading"` stage detection, and 64-hex-char `PulledImageID` extraction. `TestIsUpToDate` covers matching IDs, stale containers after aborted runs, mixed-version containers with `sha256:`-prefixed IDs, and skipped-blob fallback when `pulledImageID` is unavailable. `TestRunPullInspectFallbackAfterAbortedUpdate` verifies `RunPull`'s `podman image inspect` fallback and `partitionTargetContainers` selection and indices.

#### 8. [ui.go](../../ui.go) (Bubble Tea v2 TUI and Plain Fallback)

*   **Type / Scope**: Terminal presentation layer (`package main`).
*   **Responsibilities & Rationale**:
    *   Implements `shouldUseTUI(out, os.Stdin, plain, os.Getenv("TERM"))` (requiring `!plain`, `TERM` non-empty and not `"dumb"`, and both `out` and `stdin` to be `*os.File` terminals) and `RunUI(ctx, cancel, out, targets, plain, noRestart, runWorkers) ([]PullSnapshot, bool, error)` dispatching between `pullModel` and `runPlainUI` (passing `onPull` and `onContainer` callbacks).
    *   `pullModel` (`newPullModel`, `Init`, `Update`, `View`, `formatRow`, `formatContainerRow`, `formatAlignedRow`) stores `pullSnaps` and `ctrSnaps`, counts individual containers in the header (`[+] Updating X/Y` → `Updated`, or `Pulling`/`Pulled` with `noRestart`, plus `· Z up to date`), hides `ContainerUpToDate` rows (and full `N > 1` blocks when all children are up to date), renders `N == 1` on one row and `N > 1` as a parent image row above 2-space-indented child rows with identical `prefixWidth = 5 + m.nameWidth`, applies `styleCyan` / `styleYellow` to an unstyled `MiniDot` spinner, handles `pull failed: <err>` / `aborted, nothing changed` / `Skipped` / `Rolling back...` / rollback error wording, preserves single-color state ANSI colors on `WindowSizeMsg` truncation (`StateRunning` strips progress-bar gradient ANSI if truncated), and cancels context on `Ctrl+C`.
    *   `runPlainUI(out, targets, noRestart, runWorkers)` prints `[+] Updating N container(s)...` (or `Pulling` when `noRestart` is true), serializes `fmt.Fprintf` writes under `mu` (`defer mu.Unlock()`), tracks `prevStates [][]ContainerState`, emits `padRight`-aligned flat per-container terminal lines with trailing ` (%.1fs)` (`Pulled`, `Updated`, `Skipped`, `Error: <detail>` with `"pull failed"` fallback), and appends `  (%d up to date)`.
    *   Provides `sanitizeLine` (stripping `ansiRE`, replacing `unicode.IsControl` runes with `' '`, collapsing whitespace), generalized `elapsed(startedAt, finishedAt)`, `computeTUINameWidth`, `computePlainNameWidth`, `padRight`, and `truncate` (with `maxWidth <= 0` guard).

#### 9. [ui_test.go](../../ui_test.go) (TUI & Plain UI Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestPullModelUpdateAndView` verifies `N == 1` atomic handoff, `WindowSizeMsg`, byte progress, up-to-date hiding, `ContainerRestarting` → `ContainerUpdated`, `noRestart` header verbs, `pullsDoneMsg`, and `Ctrl+C`. `TestPullModelSharedImageRowsAndStates` covers `N > 1` parent+child pulling, `StartedAt` inheritance for pending children, 2-space-indented display-cell alignment, partial and full up-to-date hiding, yellow `Rolling back...`, `Skipped`, rollback error strings, pull failure wording (`pull failed: <err>` / `pull failed` / `aborted, nothing changed`), and `sanitizeLine` control-character stripping + whitespace-only fallback. `TestRunPlainUIHeaderAndUpdates` verifies container-counted headers, flat per-container lines (including `Skipped` and sanitized errors / `"pull failed"` fallback), up-to-date counts, and concurrent writes under `-race`. `TestShouldUseTUI`, `TestRunUIFallsBackToPlainOnDumbTerm`, and `TestDisplayWidthHelpers` verify TTY/`TERM` gating, `computeTUINameWidth` (`N == 1` vs `N > 1`), `computePlainNameWidth`, `padRight`, and `truncate`.

#### 10. [update.go](../../update.go) (Unit Selection, Sequential Per-Target Restart, Rollback, and Reporting)

*   **Type / Scope**: Systemd update and output module (`package main`).
*   **Responsibilities & Rationale**:
    *   Implements `partitionTargetContainers(t, snap) (stale, staleIdx, upToDateIdx)` and `selectUpdatedLocalContainers` (memoizes `podman image inspect --format '{{.Id}}'` for `local`-policy containers).
    *   Implements `UnitEventFunc` and `unitUpdater` (`newUnitUpdater`, `lockUnit`, `UpdateUnits`, `Reports`, `Errors`, `Failed`) to coordinate sequential per-unit `systemctl [--user] restart <unit>` calls within each call (concurrent across distinct images' workers) with cancellation guards before/after `lockUnit`, loop-local `revertedImages` short-circuiting (`ContainerSkipped`, omitted from reports), conditional `rollbackUnit` (`u.cfg.rollback && ctx.Err() == nil`) returning buffered `(status, errLines)`, and deterministic `(Unit, Container)` report sorting.
    *   Implements `printUpdateReports` for aligned `text/tabwriter` table output (`--format table`) or JSON array output (`--format json`, normalizing `nil` slices to `[]`), returning an error for unrecognized formats.

#### 11. [update_test.go](../../update_test.go) (Update Selection & Updater Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestPartitionTargetContainers` covers mixed stale/matching `ImageID`s, `StateUpToDate`, and empty `PulledImageID` including `staleIdx` and `upToDateIdx`. `TestUnitUpdaterConcurrentAndRollback` verifies concurrent independent updates, per-unit rollback and buffered `u.Errors()`, `rollback=false`, rollback failure (`"rollback failed"`), mid-restart cancellation (skipping `rollbackUnit`), and already-canceled contexts. `TestUnitUpdaterUpdateUnits` covers 3-unit success sequences, 3-unit shared-image rollback skipping remaining siblings, rollback restart failure, `rollback=false` continuation, mixed-image `local` batches, mid-restart cancel, and already-canceled contexts. `TestPrintUpdateReports` verifies `nil`/empty slice JSON `[]` encoding, JSON round-tripping, aligned table headers/rows, and errors on unrecognized formats.

#### 12. [README.md](../../README.md), [LICENSE](../../LICENSE), and `.github/workflows/` (Public Docs & Automation)

*   **Type / Scope**: Open-source repository documentation, MIT license (`Copyright (c) 2026 Yuchen Ying`), and GitHub Actions workflows ([ci.yml](../../.github/workflows/ci.yml) and [release.yml](../../.github/workflows/release.yml)).
*   **Responsibilities & Rationale**: Documents installation, Quadlet usage, shared-image parent+child TUI layout and sequential per-unit restart/skip behavior, privilege/authfile/`NOPASSWD` guidance, flags, and exit codes; `ci.yml` runs `go test -race ./...`, `go vet ./...`, and `go build .` on push/PR; and `release.yml` runs `go test ./...` (without `-race`) and `go vet ./...`, and publishes static `CGO_ENABLED=0` `linux/amd64` and `linux/arm64` binaries built with `-ldflags "-s -w -X main.version=${GITHUB_REF_NAME}"` alongside `SHA256SUMS` on `v*` tags.

### Verification Plan

*   **Compilation / Build**: `make build` (`go build -o pau .`) succeeds with zero CGO dependencies, and `make build && make install DESTDIR=/tmp/pau-stage PREFIX=/usr` stages the binary without `sudo`.
*   **Unit Tests, Static Analysis & Idiom Hygiene**: `make test` runs `go test -race ./...` (all unit tests across `main_test.go`, `discover_test.go`, `progress_test.go`, `ui_test.go`, and `update_test.go` pass under the race detector) and `go vet ./...` reports zero warnings; `go fix -diff ./...` produces empty output.
*   **Manual / Integration Checks**:
    *   Interactive rootful TTY run: verify `/usr/bin/sudo` re-exec preserves `REGISTRY_AUTH_FILE`, live progress bars render under container-counted `Updating`/`Updated`, single-container targets remain single-row while shared-image targets render a frozen green `✔ Pulled` parent row above 2-space-indented child rows, up-to-date containers collapse individually into the header count, and no duplicate summary table prints when `--format` is omitted.
    *   Pre-elevation CLI contracts: verify non-root `./pau --version` prints `pau <version>` and exits `0`, `./pau --help` prints custom synopsis/flags/exit codes and exits `0`, `./pau help` and `./pau --format yaml` exit `2` on `stderr` without prompting for `sudo`, `PAU_ROOTLESS=1 ./pau --dry-run` runs rootless without elevation, and `PAU_ROOTLESS=0 ./pau` on an interactive TTY prints the `stderr` elevation notice before invoking `sudo`.
    *   Non-interactive / scripted run: verify `--plain --format table` prints container-counted plain progress followed by a sorted table on `stdout`, and `--format json` (piped to `jq .`) routes warnings and flat per-container progress lines to `stderr` while emitting strictly valid JSON (including `[]` on empty discovery or zero updates, and omitting untouched skipped siblings) on `stdout`.
    *   Mode flags: verify `--dry-run` delegates to `podman auto-update --dry-run` and `--no-restart` uses `Pulling`/`Pulled` headers while skipping `systemctl`.
    *   Rollback and cancellation paths: verify a failing unit restart with `--rollback=true` keeps the TUI uncorrupted, transitions through yellow `Rolling back...` to `✗ Error: rolled back (restart failed)` (or `rollback failed`), skips remaining unstarted siblings referencing the reverted image (`· <name> Skipped`), flushes buffered errors to stderr, and exits `1`; verify `Ctrl+C` during an active restart skips rollback, flushes buffered errors, and exits `130`.

--------------------------------------------------------------------------------

*Drafted with EGM*
