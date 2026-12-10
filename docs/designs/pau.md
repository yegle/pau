# Podman Auto-Update CLI (`pau`)

*   **Author:** Yuchen Ying
*   **Status:** Approved
*   **Date:** 2026-12-21

--------------------------------------------------------------------------------

## Overview

`pau` is a standalone open-source Go CLI wrapper (`github.com/yegle/pau`, MIT license) for updating systemd-managed Podman containers. It discovers running containers labeled with `io.containers.autoupdate` and `PODMAN_SYSTEMD_UNIT`, deduplicates registry image pulls by `(image, authfile)`, pulls images concurrently while rendering live per-image byte progress in a Bubble Tea v2 TUI (or plain text when non-interactive), and streams systemd unit restarts concurrently as each updated image finishes pulling—checking `local`-policy containers in parallel, buffering restart/rollback errors until the UI exits, and rolling back to the previous image ID if a unit restart fails.

## The Problem

Podman's built-in `podman auto-update` command checks and pulls container images sequentially and provides no live per-image download progress when run interactively. On a host running many systemd-managed containers (including multiple containers sharing the same image tag), operators face three recurring friction points:

1.  **Slow serial pulls**: Checking and downloading images one by one wastes wall-clock time when multiple registries or large layers are involved.
2.  **Opaque progress**: Without a live multi-row progress view, operators cannot see which images are actively downloading, how many bytes remain, or which targets are already up to date.
3.  **Rootful `sudo` ergonomics**: Running rootful updates from a non-root shell requires manually invoking `sudo` while preserving `REGISTRY_AUTH_FILE`, which `sudo`'s default `env_reset` strips.

`pau` addresses these issues as a thin CLI orchestrator around the existing `podman` and `systemctl` binaries rather than reimplementing container runtime or registry logic.

## Goals

*   Discover running containers with `io.containers.autoupdate` (`registry` or `local`) and `PODMAN_SYSTEMD_UNIT` labels using `podman ps --format json`, matching Podman's core filtering rules.
*   Deduplicate registry pulls by `(image, authfile)` and run `podman pull` concurrently with a worker pool bounded by `runtime.NumCPU()`.
*   Restart each updated `registry` target's systemd units immediately after its pull finishes (releasing the pull semaphore first so slow restarts do not block in-flight pulls), while checking and restarting `local`-policy containers concurrently in the background.
*   Coordinate concurrent restarts with per-unit locking (`unitUpdater`), optional rollback (`podman tag <oldImageID> <image>` + unit restart, enabled by default), and buffered error collection so stderr output never corrupts an active TUI.
*   Render live per-image stage, byte-level progress bars, and restart states (`StateRestarting`, `StateUpdated`, `StateError`) in interactive TTYs via Bubble Tea v2—switching header verbs to `Updating`/`Updated` when restarts are enabled (`Pulling`/`Pulled` when `--no-restart` is set) and collapsing up-to-date targets into a header counter—and fall back to plain line-by-line output when `stdin` or the UI output stream is not a TTY, `TERM` is unset/`dumb`, or `--plain` is set.
*   Make the final summary report opt-in via `--format` (`table` or `json`, routing UI progress to `stderr` and emitting `[]` on zero results for `json`), printing only compact one-line summaries for `local`-policy containers when `--format` is omitted, and return consistent exit codes (`0`, `1`, `2`, `130`).
*   Automatically re-exec via `/usr/bin/sudo` (with `"--"` separator, interactive TTY `stderr` notice, and actionable missing-`sudo` error) when invoked as non-root without `--rootless` (defaulting from `PAU_ROOTLESS=1`), forwarding an absolutized `REGISTRY_AUTH_FILE` as `--authfile` when `--authfile` is unset, while handling `--version`, positional argument rejection, and `--format` validation before elevation.
*   Ensure locale, terminal, and packaging portability: pin `LC_ALL=C` on `podman pull`, measure/pad/truncate UI columns by UTF-8 display-cell width, provide `DESTDIR` staging without embedded `sudo` in `Makefile`, and publish static `CGO_ENABLED=0` Linux binaries (`linux/amd64`, `linux/arm64`) with `SHA256SUMS` via GitHub Actions.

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

## Open Questions

*   **`--dry-run` parity**: Delegating `--dry-run` directly to `podman auto-update --dry-run` avoids reimplementing remote digest checks, but can diverge from this tool's `Discover` filtering. Is direct delegation acceptable permanently?
*   **Rollback failure handling**: In `rollbackUnit`, if `podman tag <oldImageID> <image>` fails, the error is buffered for stderr reporting and `systemctl restart` still runs against the new image. Should rollback abort the restart when re-tagging fails, and should rollback cover unchanged sibling containers sharing the same unit?
*   **PTY progress parsing durability**: Live byte progress and pulled-image ID extraction rely on regexes over `containers/image` `mpb` terminal output inside a 40×200 PTY. If upstream changes progress formatting, should this stay a best-effort parser or migrate to a structured Podman API?

## Critical User Journeys (CUJs)

### CUJ 1: Interactive Rootful Update

*   **Given**: A host running multiple rootful systemd-managed Podman containers labeled `io.containers.autoupdate=registry` and `PODMAN_SYSTEMD_UNIT=<unit>`, invoked from a non-root interactive TTY.
*   **When**: The operator runs `pau`.
*   **Then**: The binary prints a one-line `stderr` notice and re-execs itself under `/usr/bin/sudo --` (preserving an absolutized `REGISTRY_AUTH_FILE` as `--authfile` if set), pulls deduplicated images in parallel while displaying live per-image progress bars under `[+] Updating X/Y`, hides up-to-date targets behind `· Z up to date`, immediately transitions each updated target to `Restarting...` → `✔ Updated` while other images continue pulling, and exits without printing a duplicate summary table (unless `--format` is specified).

### CUJ 2: Non-Interactive or Scripted Update

*   **Given**: A cron job, systemd timer, or piped shell (non-TTY stdout) or an explicit `--plain` flag.
*   **When**: The operator runs `pau --plain --format json` (or redirects stdout).
*   **Then**: The tool skips the Bubble Tea TUI, routes `[+] Updating N image(s)...` (or `Pulling` with `--no-restart`) and per-target completion/error lines to `stderr` when `--format json` is active, restarts changed units concurrently, and emits strictly valid JSON (`[]` on zero updates/discovery) to `stdout` (or an aligned table for `--format table`) sorted by `(Unit, Container)`.

### CUJ 3: Failed Restart with Automatic Rollback

*   **Given**: A container's image was updated, `--rollback` is true (default), and `systemctl restart <unit>` fails while other targets may still be pulling.
*   **When**: `unitUpdater.UpdateContainers` attempts to restart the unit.
*   **Then**: `unitUpdater` acquires the per-unit mutex, re-tags the container's previous `ImageID` back to the container's `Image` reference via `podman tag`, restarts the unit again, buffers all error lines instead of writing to stderr, updates the TUI row to `✗ Error: restart failed (rolled back)` (or `restart and rollback failed`), records `rolled back` (or `failed`) in the report, flushes all buffered error lines to stderr after `RunUI` exits, and exits with code `1`.

### CUJ 4: Local-Policy Container Update

*   **Given**: A running systemd-managed container labeled `io.containers.autoupdate=local` whose image tag in local storage was rebuilt to a new `ImageID`.
*   **When**: The operator runs `pau` without `--no-restart`.
*   **Then**: A background goroutine (`localWG`) runs concurrently with registry pulls, compares `podman image inspect --format '{{.Id}}' <image>` against the container's running `ImageID`, restarts its systemd unit via `unitUpdater` if they differ, and prints a compact one-line status (`  ✔ <container> Updated (local)` or `  ✗ <container> <status> (local)`) when `--format` is omitted—or includes it in the `--format table`/`json` report.

### CUJ 5: Dry-Run and Pull-Only Modes

*   **Given**: An operator wanting to preview updates or pre-pull images without restarting services.
*   **When**: The operator runs `pau --dry-run` or `pau --no-restart`.
*   **Then**: `--dry-run` forwards flags to `podman auto-update --dry-run` and exits with its exit code; `--no-restart` runs concurrent pulls using `Pulling`/`Pulled` header verbs and exits `0` (or `1` if any pull failed) without calling `systemctl`.

### CUJ 6: Recovery After an Aborted or Pull-Only Run

*   **Given**: A prior run pulled a new image ID (via `--no-restart` or a `Ctrl+C`-interrupted run) so the local image store already holds every layer, while the running container still uses the previous `ImageID`.
*   **When**: The operator runs `pau`.
*   **Then**: `podman pull <image>` skips existing blobs and emits the 64-character lowercase hex image ID (with optional `sha256:` prefix); if no image ID line is parsed from PTY output, `RunPull` falls back to `podman image inspect --format '{{.Id}}' <image>`. Because `target.HasSameImageID(pulledImageID)` is false, `isUpToDate` returns false, the target transitions to `StatePulled` → `StateRestarting`, and the stale container's unit is restarted.

### CUJ 7: Up-to-Date Target Collapses Out of Progress View

*   **Given**: A running container labeled `io.containers.autoupdate=registry` whose registry image matches the running container's `ImageID` (or a multi-container target where `selectUpdatedContainersForTarget` finds zero stale containers).
*   **When**: `pau` checks the target in an interactive TTY or plain mode.
*   **Then**: Once the target reaches `StateUpToDate`, its progress row disappears from the Bubble Tea TUI body and is counted in the header (`· Z up to date`). In plain mode (`--plain` or non-TTY), no per-target line is printed for it, and it is counted in the final `  (Z up to date)` summary line.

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
    DryCheck -->|No| Discover["Discover(): split registry targets & local containers"]
    Discover --> EmptyCheck{"0 targets && 0 local?"}
    EmptyCheck -->|Yes| EmptyOut["writeEmptyDiscovery(): '[]' if jsonMode, else message (+ --rootless hint if !rootless)"]
    EmptyCheck -->|No| Updater["newUnitUpdater(cfg); uiOut = stderr if jsonMode else stdout"]
    Updater --> LocalBG["If !noRestart && len(LocalContainers) > 0: localWG.Go(selectUpdatedLocalContainers -> updater.UpdateContainers)"]
    Updater --> TargetCheck{"len(Targets) > 0?"}
    TargetCheck -->|No| WaitLocalOnly["localWG.Wait()"]
    LocalBG -.->|completes| WaitLocalOnly
    LocalBG -.->|completes| WaitBoth
    TargetCheck -->|Yes| RunUI["RunUI(uiOut) launches worker goroutines"]
    subgraph Workers["Per-Target Worker Goroutine"]
        direction TD
        Sem["Acquire CPU semaphore (cap = max(NumCPU, 1))"] --> Pull["RunPull() inside 40x200 PTY (LC_ALL=C), then release semaphore"]
        Pull --> PullCheck{"StatePulled && !noRestart && ctx ok?"}
        PullCheck -->|No| EmitPull["onUpdate(snap)"]
        PullCheck -->|Yes| SelectTarget["selectUpdatedContainersForTarget(t, snap)"]
        SelectTarget --> StaleCheck{"len(stale) == 0?"}
        StaleCheck -->|Yes| Downgrade["Set StateUpToDate -> onUpdate()"]
        StaleCheck -->|No| Restarting["Set StateRestarting -> onUpdate()"]
        Restarting --> UpdateUnit["updater.UpdateContainers(ctx, stale) (per-unit mutex, rollback if ctx ok, buffered errors/reports)"]
        UpdateUnit --> FinalState["If !failed && ctx.Err() != nil: return; else set StateUpdated or StateError -> onUpdate()"]
    end
    RunUI --> Sem
    EmitPull --> WaitBoth["RunUI returns; localWG.Wait()"]
    Downgrade --> WaitBoth
    FinalState --> WaitBoth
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

*   **Configuration (`config`)**: Parses standard `flag` options: `--authfile`, `--dry-run`, `--format` (default `""`; optional `table` or `json`, or Go templates in `--dry-run`), `--rollback` (default `true`), `--tls-verify` (default `true`), `--no-restart`, `--plain`, `--rootless` (defaulting from `PAU_ROOTLESS`), `--version`, `--podman` (default `"podman"`), and `--systemctl` (default `"systemctl"`). Registers a custom `flag.Usage` with synopsis, rootful-by-default note, and exit codes. Before elevation, handles `--version` (`resolveVersion()` / `formatVersion()`), rejects unexpected positional arguments (exit `2`), and normalizes/validates `--format` via `parseFormat` (exit `2` on invalid values).
*   **Privilege Elevation (`reexecWithSudo`)**: When `--rootless` is false and `os.Geteuid() != 0`, verifies `/usr/bin/sudo` exists (`checkSudoPath`, printing an actionable error if missing), resolves the current binary via `os.Executable()` and `filepath.EvalSymlinks()`, constructs `argv` via `buildSudoArgs` with `"--"` separating `sudo` flags from the executable and forwarding an absolutized `REGISTRY_AUTH_FILE` as `--authfile` when `--authfile` is unset, prints a one-line `stderr` notice when `stdin` is a TTY, and replaces the process via `syscall.Exec("/usr/bin/sudo", ...)`.
*   **Dry-Run Delegation (`runPodmanAutoUpdate`)**: When `--dry-run` is set, executes `podman auto-update` with inherited stdin/stdout/stderr, forwarding `--authfile`, `--dry-run`, `--format` (omitted when normalized to `"table"`), `--rollback=false`, and `--tls-verify=false`, returning `130` on context cancellation, `ee.ExitCode()` (or `1` if signal-killed), or `0`.
*   **Concurrent Pull-and-Restart Orchestration**:
    *   If `Discover` returns zero registry targets and zero local containers, calls `writeEmptyDiscovery`: prints `[]` to `stdout` in `--format json` mode, or prints `No running containers with io.containers.autoupdate (and PODMAN_SYSTEMD_UNIT) found.` (plus a `--rootless` / `PAU_ROOTLESS=1` hint when running rootful) and exits `0`.
    *   Instantiates a shared `updater := newUnitUpdater(cfg)`. When `!cfg.noRestart && len(discovered.LocalContainers) > 0`, launches a background goroutine (`localWG.Go`) running `selectUpdatedLocalContainers` and `updater.UpdateContainers` concurrently with `RunUI`.
    *   When `len(discovered.Targets) > 0`, routes `RunUI` to `os.Stderr` when `--format json` is active (else `os.Stdout`), fanning out one worker goroutine per `PullTarget`. Each worker acquires a slot from `sem` (`cap = max(runtime.NumCPU(), 1)`), runs `RunPull`, and immediately releases `sem` via a closure `defer` so restart latency never starves in-flight pulls.
    *   If `snap.State == StatePulled && !cfg.noRestart && ctx.Err() == nil`, the worker calls `selectUpdatedContainersForTarget(t, snap)`. If zero stale containers remain, it downgrades the snapshot to `StateUpToDate`; otherwise it emits `StateRestarting`, runs `updater.UpdateContainers(ctx, stale)`, returns early without emitting `StateUpdated` if `!failed && ctx.Err() != nil`, and otherwise emits `StateUpdated` or `StateError` with `FinishedAt: time.Now()`.
*   **Post-UI Flushing, Reporting, and Exit Codes**:
    *   After `RunUI` (if run) and `localWG.Wait()` complete, flushes every line in `updater.Errors()` to `os.Stderr` *before* checking cancellation (`canceled || ctx.Err() != nil` → exit `130`) or `uiErr != nil` (print to stderr → exit `1`).
    *   Counts `StateError` snapshots in `snaps` (`pullErrors`, covering both pull failures and registry restart failures).
    *   In `--format json` mode, unconditionally calls `printUpdateReports(os.Stdout, reports, "json")` (emitting `[]` when empty) before checking error exit codes. Otherwise, when `len(reports) > 0`: calls `printUpdateReports` for `"table"` (preceded by a blank line when `len(discovered.Targets) > 0`), or prints compact one-line `✔`/`✗` summaries only for `Policy == "local"` reports when `--format` is omitted.
    *   Exits `1` if `pullErrors > 0 || updater.Failed()`, or `0` otherwise.

#### 2. Container Discovery and Deduplication ([discover.go](../../discover.go))

*   **Query**: `Discover` runs `podman ps --filter label=io.containers.autoupdate --format json` and unmarshals the JSON array into `[]listContainer` (`Id`, `Image`, `ImageID`, `Labels`, `Names`) using `encoding/json/v2`. Empty output or `null` returns an empty `DiscoverResult`.
*   **Filtering**: Mirrors Podman's `pkg/autoupdate.assembleTasks` core rules:
    *   Requires non-empty `PODMAN_SYSTEMD_UNIT` label and non-empty `Image`.
    *   Routes `io.containers.autoupdate=local` containers into `DiscoverResult.LocalContainers`.
    *   Routes `io.containers.autoupdate=registry` containers into `DiscoverResult.Targets`; ignores any other policy value.
    *   Normalizes `ImageID` by trimming whitespace and stripping any `sha256:` prefix.
*   **Deduplication & Ordering**: Groups `registry` containers by `(image, authfile)`, where a container's `io.containers.autoupdate.authfile` label overrides `--authfile` / `REGISTRY_AUTH_FILE`. Within each `PullTarget`, containers are sorted by `Name`; `DisplayName` is `<name>` for single-container targets or `<firstName> (+N)` for shared images. Targets are sorted deterministically by `(DisplayName, Image)`.

#### 3. PTY Execution and Progress Parsing ([progress.go](../../progress.go))

*   **PTY Pull (`RunPull`)**: Launches `podman pull [--authfile ...] [--tls-verify=false] <image>` with `LC_ALL=C` pinned inside a 40×200 PTY via `github.com/creack/pty` (`pty.StartWithSize`). Using a PTY forces `containers/image` to emit live `mpb` byte-level progress bars, and the 200-column width prevents line wrapping mid-token. Reads 4 KiB chunks until `io.EOF` or `syscall.EIO` (expected on Linux when the PTY slave closes), feeding each chunk to `pullParser` and emitting updated `PullSnapshot` values via `onUpdate`.
*   **Stream Parser (`pullParser`)**:
    *   Strips ANSI CSI/OSC escape sequences (`ansiRE`), normalizes `\r` to `\n`, and carries incomplete trailing lines in `partial` until the next chunk or `Flush()`.
    *   Tracks coarse stages from known `containers/image` prefixes: `Trying to pull ` → `"Resolving"`, `Getting image source signatures` → `"Checking"`, blob copy activity → `"Downloading"`, `Copying config ` / `Writing manifest to image destination` → `"Finalizing"`.
    *   Extracts `Error:` lines into `lastError` and standalone 64-character lowercase hex lines (with optional `sha256:` prefix via `hexIDRE`) into `pulledImageID` (normalized via `normalizeImageID`).
    *   Parses `Copying blob <hex> <rest>` lines into per-blob `blobProgress` records (`current`, `total`, `done`, `skipped`), handling `skipped: already exists`, byte pairs (`sizePairRE` matches `[KMGTP]?i?[bB]`, while `parseByteSize` converts IEC `KiB`/`MiB`/`GiB`/`TiB` and SI `KB`/`MB`/`GB`/`TB`, falling back to multiplier `1` for `PiB`/`PB` or unknown units), and `done` markers.
    *   `Snapshot()` aggregates total/current bytes across non-skipped blobs with known totals plus completed/skipped/total blob counts; `formatBytes(b int64) string` formats byte counts as `GiB`, `MiB`, `KiB`, or `B`.
*   **Pull States (`PullState`)**: `StatePending`, `StateRunning`, `StateRestarting`, `StatePulled`, `StateUpdated`, `StateUpToDate`, and `StateError`.
*   **Up-to-Date Detection (`isUpToDate`)**: After `podman pull` exits cleanly (falling back to `podman image inspect --format '{{.Id}}'` if no hex ID was parsed from PTY output), marks `StateUpToDate` if `pulledImageID` is known and `target.HasSameImageID(pulledImageID)` is true for every container in the target. Only when `pulledImageID` is unavailable does it fall back to checking whether no blob download was observed (`!sawDownload`) and every seen blob was marked `skipped`. Otherwise marks `StatePulled`.

#### 4. Terminal UI ([ui.go](../../ui.go))

*   **Mode Selection (`RunUI`)**: `RunUI(ctx, cancel, out, targets, plain, noRestart, runWorkers) ([]PullSnapshot, bool, error)` calls `shouldUseTUI(out, os.Stdin, plain, os.Getenv("TERM"))`, requiring `!plain`, `TERM` non-empty and not `"dumb"`, and both `out` and `stdin` to be `*os.File` terminals. Non-TTY, dumb-terminal, and `--plain` runs use `runPlainUI`; interactive TTYs use Bubble Tea v2. Both modes store the latest `PullSnapshot` per target under a mutex, measure/truncate/pad columns by UTF-8 display width via `lipgloss.Width`, default empty error messages to `"pull failed"`, and return `(snaps, canceled, err)`.
*   **Bubble Tea v2 TUI (`pullModel`)**:
    *   Constructed via `newPullModel(targets, cancel, noRestart)`. Runs `tea.NewProgram(model, tea.WithOutput(out), tea.WithContext(ctx))` on the main goroutine while a worker goroutine (`sync.WaitGroup.Go`) executes `runWorkers` and forwards `pullUpdateMsg` and `pullsDoneMsg` via `p.Send`.
    *   Header renders `[+] Updating X/Y · Z up to date (T.Ts)` → `[+] Updated X/Y` when `!noRestart`, or `[+] Pulling X/Y` → `[+] Pulled X/Y` when `noRestart` is true. `StatePulled`, `StateUpdated`, `StateError`, and `StateUpToDate` count toward `doneCount`; `StateRestarting` stays excluded until the restart finishes.
    *   Rows with `StateUpToDate` are omitted from the body to keep the view compact. Active rows display a `MiniDot` spinner with either stage/progress bar (`StateRunning`) or cyan `Restarting...` (`StateRestarting`). Terminal rows display green `✔ Pulled` / `✔ Updated` or red `✗ Error: <msg>`, right-aligned elapsed time, and dynamic truncation to fit `WindowSizeMsg.Width` while preserving state color styling.
    *   Pressing `Ctrl+C` sets `m.canceled = true`, invokes `cancel()` to stop in-flight pulls and restarts, and emits `tea.Quit`.
*   **Plain Output (`runPlainUI`)**: `runPlainUI(out, targets, noRestart, runWorkers)` prints `[+] Updating N image(s)...` (or `Pulling` when `noRestart` is true), holds `mu` (`defer mu.Unlock()`) across state updates and `fmt.Fprintf(out, ...)` writes so concurrent worker callbacks remain race-free and line-atomic, prints one line per transition to `StatePulled`, `StateUpdated`, or `StateError`, and appends `  (%d up to date)` if any targets were unchanged.

#### 5. Unit Restart, Rollback, and Reporting ([update.go](../../update.go))

*   **Change Selection**:
    *   `selectUpdatedContainersForTarget(t, snap)`: For a target in `StatePulled`, returns every container whose normalized `ImageID` differs from `snap.PulledImageID` (or all containers in `t` if `PulledImageID` is empty), allowing each worker to select its own stale containers without waiting for other targets.
    *   `selectUpdatedLocalContainers`: For `local`-policy containers, runs `podman image inspect --format '{{.Id}}' <image>` (memoized per image) and includes containers whose running `ImageID` differs from the local image ID.
*   **Concurrent Restart and Rollback (`unitUpdater`, `rollbackUnit`)**:
    *   `unitUpdater` (`newUnitUpdater(cfg)`) maintains per-unit mutexes (`unitMu map[string]*sync.Mutex`) via `lockUnit(unit)` (releasing `u.mu` before locking the unit mutex), plus mutex-protected `reports`, `errLines`, and `failed` fields exposed via `Reports()` (cloned and sorted by `(Unit, Container)`), `Errors()`, and `Failed()`.
    *   `UpdateContainers(ctx, containers) (failed bool, errMsg string)` groups containers by sorted `Unit` name, breaks cleanly on `ctx.Err() != nil` both before and immediately after acquiring `lockUnit(unit)`, restarts each unit via `systemctl [--user] restart <unit>`, and on failure buffers the error and invokes `rollbackUnit` only when `u.cfg.rollback && ctx.Err() == nil` (skipping doomed rollbacks against an already-canceled context). Returns concise `errMsg` (`"restart failed (rolled back)"`, `"restart and rollback failed"`, or `"restart failed: <err>"`) for UI display.
    *   `rollbackUnit(ctx, cfg, unit, ctrs) (string, []string)` runs `podman tag <oldImageID> <image>` and restarts the unit, returning `(status, errLines)` instead of writing directly to stderr.
*   **Output Formatting (`printUpdateReports`)**: Emits either a JSON array of `updateReport` (`Unit`, `Container` as `<12-char ID> (<name>)`, `Image`, `Policy`, `Updated`; normalizing `nil` slices to `[]`) when `--format json` is passed, or an aligned `text/tabwriter` table when `--format table` is passed, returning an error for unrecognized formats.

### Key Data Types and Exit Codes

| Type / Contract | Role |
| :--- | :--- |
| `DiscoverResult` | Separates deduplicated `Targets []PullTarget` (`registry`) from `LocalContainers []ContainerInfo` (`local`). |
| `PullTarget` | Deduplicated `(Image, Authfile)` pull job with sorted `Containers` and `DisplayName`. |
| `PullSnapshot` | Immutable progress state (`PullState`, `Stage`, byte/blob counters, `PulledImageID`, `ErrorMsg`, timestamps). |
| `unitUpdater` | Thread-safe per-unit restart coordinator with per-unit locking, rollback, and buffered reports/errors. |
| `updateReport` | Per-container restart/rollback result serialized to table or JSON. |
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

--------------------------------------------------------------------------------

## Non-Functional Requirements

*   **Security & Privilege Boundary**:
    *   Auto-elevation invokes `/usr/bin/sudo` exclusively by absolute path (never consulting `PATH`), passes `"--"` before the `os.Executable()` + `filepath.EvalSymlinks()` target, and prints an actionable error if `/usr/bin/sudo` is absent.
    *   `REGISTRY_AUTH_FILE` is preserved across `sudo`'s `env_reset` by forwarding its `filepath.Abs` path as `--authfile` rather than requesting `sudo -E`.
    *   `--tls-verify` defaults to `true`.
    *   `--podman` and `--systemctl` accept arbitrary executable paths; `README.md` explicitly warns operators not to grant unrestricted `NOPASSWD` `sudoers` rules for `pau` to untrusted users.
*   **Performance & Concurrency**:
    *   Registry pulls run concurrently up to `max(runtime.NumCPU(), 1)` workers and are deduplicated by `(image, authfile)`.
    *   Workers release the pull semaphore before invoking `updater.UpdateContainers`, preventing slow unit restarts from starving remaining image pulls.
    *   `unitUpdater` releases `u.mu` before acquiring a per-unit mutex and acquires/releases one unit mutex at a time in sorted unit-name order, guaranteeing deadlock freedom while allowing independent units to restart concurrently.
*   **Terminal Output Integrity**:
    *   No non-UI goroutine writes directly to `os.Stderr` or `os.Stdout` while `RunUI` owns `out`; `unitUpdater` buffers all restart/rollback errors until `main()` flushes them after `RunUI` and `localWG.Wait()` complete.
    *   In plain mode, `runPlainUI` serializes all `fmt.Fprintf(out, ...)` writes under its mutex so concurrent worker callbacks remain race-free and line-atomic.
*   **Platform, Distribution & Packaging**:
    *   Targets Linux (relies on Linux PTY master `syscall.EIO` behavior, `/usr/bin/sudo`, `podman`, and `systemctl`). Builds as a pure-Go binary (`CGO_ENABLED=0`), published for `linux/amd64` and `linux/arm64` with `SHA256SUMS` via tag-triggered GitHub Releases, and supports `DESTDIR` / `PREFIX` staging in `Makefile` without embedded `sudo`.
*   **Backward Compatibility**:
    *   Callers relying on a tabular summary on stdout must pass `--format table` explicitly (or `--format json` for machine-readable output).

## Risks & Mitigations

*   **Unbounded Concurrent Restarts (Scalability Limit)**: Releasing the pull semaphore before `UpdateContainers` means up to `len(Targets) + 1` `systemctl restart` calls (one per registry target worker plus the single `localWG` goroutine) can run concurrently (e.g., after a `--no-restart` pre-pull or when all layers are cached). At single-host Quadlet scale this is handled cleanly by systemd and `containers/storage`; if contention appears on larger hosts, a bounded restart semaphore can be added inside `unitUpdater` without changing its interface.
*   **Cancellation During Active Restarts/Rollbacks (Failure Mode)**: `Ctrl+C` or `SIGTERM` cancels `ctx`, terminating in-flight `systemctl restart` subprocesses while systemd's server-side job may continue asynchronously. `UpdateContainers` checks `ctx.Err() != nil` before and immediately after `lockUnit` (skipping unstarted units cleanly), skips `rollbackUnit` when `ctx.Err() != nil` (recording `"failed"`), the `main.go` worker returns early without emitting `StateUpdated` if `!failed && ctx.Err() != nil`, and `main()` flushes `updater.Errors()` to `os.Stderr` before exiting `130`.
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
*   **Responsibilities & Rationale**: `Makefile` defines `BINARY := pau`, `DESTDIR ?=`, `build` (`go build -o pau .`), `test` (`go test -race ./...` and `go vet ./...`), decoupled `install` (installs binary with mode `0755` into `"$(DESTDIR)$(BINDIR)"` without embedded `sudo`), `uninstall`, and `clean`. `.gitignore` excludes `/pau` from version control.

#### 3. [main.go](../../main.go) and [main_test.go](../../main_test.go) (CLI Entry, Elevation, and Orchestration)

*   **Type / Scope**: Core CLI entry point and unit tests (`package main`).
*   **Responsibilities & Rationale**:
    *   Defines `config`, `version`, custom `flag.Usage`, and parses CLI flags (`--authfile`, `--dry-run`, `--format` default `""`, `--rollback`, `--tls-verify`, `--no-restart`, `--plain`, `--rootless` defaulting from `PAU_ROOTLESS`, `--version`, `--podman`, `--systemctl`).
    *   Handles `--version` (`resolveVersion` / `formatVersion`), unexpected positional arguments (exit `2`), and `--format` normalization/validation (`parseFormat`, exit `2`) before elevation.
    *   Implements `reexecWithSudo(authfile string) int` with `checkSudoPath("/usr/bin/sudo")`, `buildSudoArgs` (`"--"` separator + absolutized `REGISTRY_AUTH_FILE` forwarding), interactive TTY `stderr` notice, and `syscall.Exec("/usr/bin/sudo", ...)`.
    *   Implements `runPodmanAutoUpdate(ctx, cfg) int` to delegate `--dry-run` directly to `podman auto-update` (omitting `"table"` and mapping cancellation to `130` and signal-killed exits to `1`).
    *   Coordinates `Discover` → `writeEmptyDiscovery` (emitting `[]` for JSON or rootless hint for rootful empty runs) → shared `newUnitUpdater(cfg)` + background `localWG` + `RunUI` (routed to `stderr` in `--format json` mode) → post-UI `updater.Errors()` stderr flush → JSON/table/local reporting, enforcing exit codes `0`, `1`, `2`, and `130`.
    *   `main_test.go` covers `formatVersion`, `parseEnvBool`, `parseFormat`, `buildSudoArgs`, `checkSudoPath`, `runPodmanAutoUpdate`, and `writeEmptyDiscovery`.

#### 4. [discover.go](../../discover.go) (Container Discovery and Deduplication)

*   **Type / Scope**: Discovery module (`package main`).
*   **Responsibilities & Rationale**:
    *   Defines `ContainerInfo`, `PullTarget` (with `HasSameImageID(imageID string) bool`), and `DiscoverResult`.
    *   Implements `Discover(ctx, podmanBin, defaultAuthfile) (DiscoverResult, error)` shelling out to `podman ps --filter label=io.containers.autoupdate --format json` and delegating JSON decoding and grouping to `parseContainers`.
    *   Filters for non-empty `PODMAN_SYSTEMD_UNIT` and `Image`, splits `local` vs. `registry` policies, deduplicates `registry` containers by `(image, authfile)` with per-container `io.containers.autoupdate.authfile` override, normalizes `ImageID` (stripping `sha256:`), and sorts containers and targets deterministically.

#### 5. [discover_test.go](../../discover_test.go) (Discovery Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestParseContainers` verifies `parseContainers` across shared-image deduplication (`web-a (+1)`), per-container `io.containers.autoupdate.authfile` override vs. default authfile, `local` policy separation, exclusion of containers lacking `PODMAN_SYSTEMD_UNIT`, and deterministic target sorting.

#### 6. [progress.go](../../progress.go) (PTY Pull Execution and Stream Parser)

*   **Type / Scope**: Subprocess PTY runner and parser (`package main`).
*   **Responsibilities & Rationale**:
    *   Defines `PullState` (`StatePending`, `StateRunning`, `StateRestarting`, `StatePulled`, `StateUpdated`, `StateUpToDate`, `StateError`) and `PullSnapshot`.
    *   Implements `pullParser` (`Feed`, `Flush`, `Snapshot`) to strip ANSI CSI/OSC sequences, split `\r`/`\n` lines, track stage transitions (`Resolving`, `Checking`, `Downloading`, `Finalizing`), parse `Copying blob` byte pairs (`sizePairRE` matches `[KMGTP]?i?[bB]`; `parseByteSize` converts IEC/SI units up to `TiB`/`TB`, falling back to `1` for `PiB`/`PB`) and `skipped: already exists` / `done` markers, and capture `Error:` lines and 64-hex-char `PulledImageID` (with optional `sha256:` prefix via `hexIDRE`), plus `formatBytes`.
    *   Implements `RunPull(ctx, podmanBin, target, tlsVerify, onUpdate) PullSnapshot` launching `podman pull` with `LC_ALL=C` pinned (`cmd.Env = append(os.Environ(), "LC_ALL=C")`) in a 40×200 PTY via `creack/pty`, reading until `io.EOF`/`syscall.EIO`, falling back to `inspectLocalImageID` when needed, and classifying `StateUpToDate` vs. `StatePulled` via `isUpToDate`.

#### 7. [progress_test.go](../../progress_test.go) (Parser & Up-to-Date Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestPullParserProgressAndDone` verifies ANSI stripping, skipped blob counting, multi-blob byte aggregation, stage transitions, and 64-hex-char `PulledImageID` extraction. `TestIsUpToDate` covers matching IDs, stale containers after aborted runs, mixed-version containers with `sha256:`-prefixed IDs, and skipped-blob fallback when `pulledImageID` is unavailable. `TestRunPullInspectFallbackAfterAbortedUpdate` verifies `RunPull`'s `podman image inspect` fallback and `selectUpdatedContainersForTarget` selection.

#### 8. [ui.go](../../ui.go) (Bubble Tea v2 TUI and Plain Fallback)

*   **Type / Scope**: Terminal presentation layer (`package main`).
*   **Responsibilities & Rationale**:
    *   Implements `shouldUseTUI(out, os.Stdin, plain, os.Getenv("TERM"))` (requiring `!plain`, `TERM` non-empty and not `"dumb"`, and both `out` and `stdin` to be `*os.File` terminals) and `RunUI(ctx, cancel, out, targets, plain, noRestart, runWorkers) ([]PullSnapshot, bool, error)` dispatching between `pullModel` and `runPlainUI`.
    *   `pullModel` (`newPullModel(targets, cancel, noRestart)`, `Init`, `Update`, `View`, `formatRow`) renders `[+] Updating X/Y` → `Updated` (or `Pulling`/`Pulled` when `noRestart` is true) with `· Z up to date`, omits `StateUpToDate` rows, shows `MiniDot` spinner + progress bar or cyan `Restarting...`, renders `✔ Pulled` / `✔ Updated` / `✗ Error`, preserves color styling on `WindowSizeMsg` truncation, and cancels context on `Ctrl+C`.
    *   `runPlainUI(out, targets, noRestart, runWorkers)` prints `[+] Updating N image(s)...` (or `Pulling` when `noRestart` is true), serializes `fmt.Fprintf` writes under `mu` (`defer mu.Unlock()`), prints state-transition lines for `StatePulled`, `StateUpdated`, and `StateError` (defaulting empty `ErrorMsg` to `"pull failed"`), and appends `  (%d up to date)`.
    *   Measures, pads, and truncates columns by UTF-8 display-cell width via `lipgloss.Width` (`computeNameWidth`, `padRight`, and `truncate` with `maxWidth <= 0` guard).

#### 9. [ui_test.go](../../ui_test.go) (TUI & Plain UI Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestPullModelUpdateAndView` verifies `WindowSizeMsg` handling, byte progress rendering, hiding `StateUpToDate` rows, `StateRestarting` → `StateUpdated` transitions, both `noRestart=false` (`Updating`/`Updated`) and `noRestart=true` (`Pulling`/`Pulled`) header verbs, `pullsDoneMsg` termination, and `Ctrl+C` cancellation. `TestRunPlainUIHeaderAndUpdates` verifies plain-mode headers, `Updated`/`Pulled`/`Error` lines (including the empty `ErrorMsg` → `"pull failed"` fallback), up-to-date counts, and concurrent worker writes under `-race`. `TestShouldUseTUI` (via `pty.Open()`), `TestRunUIFallsBackToPlainOnDumbTerm`, and `TestDisplayWidthHelpers` verify TTY/`TERM` gating and UTF-8 display-width truncation/padding.

#### 10. [update.go](../../update.go) (Unit Selection, Concurrent Restart, Rollback, and Reporting)

*   **Type / Scope**: Systemd update and output module (`package main`).
*   **Responsibilities & Rationale**:
    *   Implements `selectUpdatedContainersForTarget(t, snap)` (filters `StatePulled` containers whose `ImageID` differs from `PulledImageID`) and `selectUpdatedLocalContainers` (memoizes `podman image inspect --format '{{.Id}}'` for `local`-policy containers).
    *   Implements `unitUpdater` (`newUnitUpdater`, `lockUnit`, `UpdateContainers`, `Reports`, `Errors`, `Failed`) to coordinate concurrent per-unit `systemctl [--user] restart <unit>` calls with cancellation guards before/after `lockUnit`, conditional `rollbackUnit` (`u.cfg.rollback && ctx.Err() == nil`) returning buffered `(status, errLines)`, and deterministic `(Unit, Container)` report sorting.
    *   Implements `printUpdateReports` for aligned `text/tabwriter` table output (`--format table`) or JSON array output (`--format json`, normalizing `nil` slices to `[]`), returning an error for unrecognized formats.

#### 11. [update_test.go](../../update_test.go) (Update Selection & Updater Unit Tests)

*   **Type / Scope**: Unit tests (`package main`).
*   **Responsibilities & Rationale**: `TestSelectUpdatedContainersForTarget` covers mixed stale/matching `ImageID`s, `StateUpToDate`, and empty `PulledImageID`. `TestUnitUpdaterConcurrentAndRollback` verifies concurrent restarts, per-unit rollback and buffered `u.Errors()`, `rollback=false`, rollback failure (`"restart and rollback failed"`), mid-restart cancellation (skipping `rollbackUnit`), and already-canceled contexts (skipping unstarted units without spurious errors). `TestPrintUpdateReports` verifies `nil`/empty slice JSON `[]` encoding, JSON round-tripping, aligned table headers/rows, and errors on unrecognized formats.

#### 12. [README.md](../../README.md), [LICENSE](../../LICENSE), and `.github/workflows/` (Public Docs & Automation)

*   **Type / Scope**: Open-source repository documentation, MIT license (`Copyright (c) 2026 Yuchen Ying`), and GitHub Actions workflows ([ci.yml](../../.github/workflows/ci.yml) and [release.yml](../../.github/workflows/release.yml)).
*   **Responsibilities & Rationale**: Documents installation, Quadlet usage, privilege/authfile/`NOPASSWD` guidance, flags, and exit codes; runs `go test -race ./...`, `go vet ./...`, and `go build .` on push/PR; and publishes static `CGO_ENABLED=0` `linux/amd64` and `linux/arm64` binaries with `SHA256SUMS` on `v*` tags.

### Verification Plan

*   **Compilation / Build**: `make build` (`go build -o pau .`) succeeds with zero CGO dependencies, and `make build && make install DESTDIR=/tmp/pau-stage PREFIX=/usr` stages the binary without `sudo`.
*   **Unit Tests & Static Analysis**: `make test` runs `go test -race ./...` (all unit tests across `main_test.go`, `discover_test.go`, `progress_test.go`, `ui_test.go`, and `update_test.go` pass under the race detector) and `go vet ./...` reports zero warnings.
*   **Manual / Integration Checks**:
    *   Interactive rootful TTY run: verify `/usr/bin/sudo` re-exec preserves `REGISTRY_AUTH_FILE`, live progress bars render under `Updating`/`Updated`, fast targets transition to `Restarting...` → `✔ Updated` while slow pulls continue, up-to-date targets collapse into the header count, and no duplicate summary table prints when `--format` is omitted.
    *   Pre-elevation CLI contracts: verify non-root `./pau --version` prints `pau <version>` and exits `0`, `./pau --help` prints custom synopsis/flags/exit codes and exits `0`, `./pau help` and `./pau --format yaml` exit `2` on `stderr` without prompting for `sudo`, `PAU_ROOTLESS=1 ./pau --dry-run` runs rootless without elevation, and `PAU_ROOTLESS=0 ./pau` on an interactive TTY prints the `stderr` elevation notice before invoking `sudo`.
    *   Non-interactive / scripted run: verify `--plain --format table` prints plain progress followed by a sorted table on `stdout`, and `--format json` (piped to `jq .`) routes progress to `stderr` while emitting strictly valid JSON (including `[]` on empty discovery or zero updates) on `stdout`.
    *   Mode flags: verify `--dry-run` delegates to `podman auto-update --dry-run` and `--no-restart` uses `Pulling`/`Pulled` headers while skipping `systemctl`.
    *   Rollback and cancellation paths: verify a failing unit restart with `--rollback=true` keeps the TUI uncorrupted, shows `✗ Error: restart failed (rolled back)`, flushes buffered errors to stderr, and exits `1`; verify `Ctrl+C` during an active restart skips rollback, flushes buffered errors, and exits `130`.

--------------------------------------------------------------------------------

*Drafted with EGM*
