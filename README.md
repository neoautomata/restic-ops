# restic-ops

`restic-ops` is a single static Go binary for Linux and Windows hosts.
It runs encrypted `restic` backups, application snapshots, repository maintenance, offsite mirrors, and observability.

## Purpose and Architecture

`restic-ops` uses one binary and one TOML configuration file per host.
Every workstation, container host, hypervisor, and backup server runs the same CLI with host-specific rules.

```mermaid
flowchart LR
  Daily["daily pipeline (exclusive daily lock)"] --> Backup["backup (shared repo_maintenance lock)"]
  Backup --> Forget["forget and chown (exclusive repo_maintenance lock)"]
  Forget --> Check["check (shared repo_maintenance lock)"]
  Forget --> Mirrors["mirrors in parallel (shared repo_maintenance lock)"]

  Daily --> Metrics["VictoriaMetrics metrics"]
  Backup --> Logs["Local logs and VictoriaLogs"]
  Forget --> Logs
  Check --> Logs
  Mirrors --> Logs

  Backup --> Metrics
  Forget --> Metrics
  Check --> Metrics
  Mirrors --> Metrics
```

Core guarantees:

- **Unified execution wrapper:** Every wrapped operation acquires OS file locks, writes per-stream log files, ships batched logs to VictoriaLogs, and pushes metrics to VictoriaMetrics.
- **Built-in snapshot hooks:** Modules dump SQLite databases, Proxmox VE cluster and VM files, OPNsense XML, VictoriaMetrics snapshots, and VictoriaLogs snapshots.
  `backup` tracks which pre-hooks started and scopes post-hook cleanup to those hooks, even after failure or termination signals.
- **Complete-then-error target inspection:** During `backup`, `restic-ops` inspects all configured targets and passes existing files and directories, including empty entries, to `restic backup`.
  It then exits with code `1` after the backup finishes if any target is missing, unreadable, unmatched, empty, or non-regular.
- **Rootless inspection via `conf.d`:** Root installers place `*.toml` files in `conf.d/`.
  Standard users run `restic-ops inspect` to list installed targets and hooks without reading secrets.
- **Cross-platform builds:** One Go codebase (`Go 1.27.4+`) builds static binaries for Linux and Windows (`CGO_ENABLED=0`).

## Quick Start

### Linux

Building from source requires `Go 1.27.4+` (matching `go.mod`).
Pass `--skip-build` to install a prebuilt `./restic-ops` binary without Go.

1. Run the installer as root and pass one systemd mode (`--systemd-client`, `--systemd-server`, or `--no-systemd`):

   ```bash
   # Linux client (daily persistent timer)
   sudo ./install.sh --systemd-client

   # Backup server (daily pipeline, optional nas profile, 2m metrics, 30m lock check)
   sudo ./install.sh --systemd-server

   # Manual, anacron, or cron scheduling (skips systemd units)
   sudo ./install.sh --no-systemd
   ```

   `install.sh` validates the Go version against `go.mod` and builds a static binary in a temporary directory.
   On re-runs, `install.sh` reuses the `systemd` mode from `self-update.toml` when you omit the `systemd` flag.
   It rejects symlinks or wrong file types on ancestor and destination paths.
   It installs `/usr/local/bin/restic-ops` atomically and removes staging files on `SIGINT`, `SIGTERM`, and `SIGHUP`.
   It creates `/etc/restic` (`0755`), `/etc/restic/conf.d` (`0755`), `/etc/restic/secrets` (`0700`), `/var/log/restic` (`0750`), and `/run/lock/restic-ops` (`0750`) owned by root.
   It installs `/etc/tmpfiles.d/restic-ops.conf` when `/etc/tmpfiles.d` exists so `/run/lock/restic-ops` persists across reboots.
   It creates empty `0600` placeholder files under `/etc/restic/secrets/` and generates `/etc/restic/config.toml` when absent.
   It enforces `0:0` ownership and mode `0644` on `config.toml` on every run, including existing files on re-run.

1. Populate `/etc/restic/secrets/repo` and `/etc/restic/secrets/repo_pass` with mode `0600`.
   For S3 or MinIO repositories, populate `/etc/restic/secrets/access_key` and `/etc/restic/secrets/secret_key` as well.

1. Review `/etc/restic/config.toml`.
   Edit `targets`, `excludes`, hooks, telemetry URLs, and `auto_update`.

1. Validate the configuration:

   ```bash
   sudo restic-ops validate
   ```

1. If you installed with `--no-systemd`, enable `systemd` timers later or configure another scheduler:

   ```bash
   # Linux client (daily persistent timer)
   sudo ./install.sh --systemd-client

   # Backup server (daily pipeline, optional nas profile, 2m metrics, 30m lock check)
   sudo ./install.sh --systemd-server
   ```

   `install.sh` installs `systemd` units atomically.
   When you switch between `--systemd-client`, `--systemd-server`, and `--no-systemd` (or remove the `nas` profile), `install.sh` disables and removes obsolete managed `systemd` units while keeping custom `.d/` drop-in overrides intact.
   All `systemd` service units set `CacheDirectory=restic-ops` and `Environment=RESTIC_CACHE_DIR=/var/cache/restic-ops`.
   `restic-ops-export-metrics.service` and `restic-ops-unlock-stale.service` also set `TimeoutStopSec=1m`, `NoNewPrivileges=true`, `PrivateTmp=true`, `ProtectSystem=full`, and `ProtectHome=read-only`.
   For local repositories under `/home` or `/root`, override `ProtectHome` on `restic-ops-unlock-stale.service` so `restic unlock` can remove locks.
   To schedule jobs with `anacron` or `cron` instead of `systemd`, see `examples/anacrontab.example` and `examples/server-crontab.example`.

### Windows

`install.ps1` detects a prebuilt `restic-ops.exe` in the same directory and installs it without Go.
When `restic-ops.exe` is absent, `install.ps1` builds from source with `Go 1.27.4+`.

#### Cross-Compile for Windows

Build `restic-ops.exe` on a Linux or macOS host with `Go 1.27.4+` when the Windows host does not have Go:

```bash
# 64-bit x86 Windows (amd64)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o restic-ops.exe ./cmd/restic-ops

# 64-bit ARM Windows (arm64)
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o restic-ops.exe ./cmd/restic-ops
```

Go embeds Git VCS metadata automatically as `YYYY.MM.DD_HHMM-<commit>`.
Outside a Git checkout, pass `-X main.version=<version>` inside `-ldflags`:

```bash
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w -X main.version=$(date -u +%Y.%m.%d_%H%M)" -o restic-ops.exe ./cmd/restic-ops
```

Copy `restic-ops.exe` and `install.ps1` into the same directory on the Windows host.

#### Install on Windows

1. Save the Windows `restic` release executable as `C:\restic\restic.exe`.

1. Run `install.ps1` in an elevated PowerShell session.
   Pass `-ExecutionPolicy Bypass` so PowerShell runs the unsigned script once without changing the system execution policy:

   ```powershell
   powershell -ExecutionPolicy Bypass -File .\install.ps1 -RegisterTask
   ```

   When `restic-ops.exe` is beside `install.ps1`, the installer uses it and skips the Go build.
   Pass `-SkipBuild` to require a prebuilt `restic-ops.exe` and fail if it is absent:

   ```powershell
   powershell -ExecutionPolicy Bypass -File .\install.ps1 -SkipBuild -RegisterTask
   ```

   `install.ps1` validates the Go version against `go.mod` when building and rejects wildcard characters in `-InstallDir`.
   It inspects NTFS reparse points on ancestors and managed paths before setting ACLs, and stages binary replacement atomically.
   It creates `C:\restic` and its `conf.d`, `secrets`, `logs`, and `locks` directories.
   It restricts NTFS permissions with universal Windows SIDs (`*S-1-5-18`, `*S-1-5-32-544`, `*S-1-5-32-545`).
   It generates `C:\restic\config.toml` when absent and registers a daily `NT AUTHORITY\SYSTEM` task when you pass `-RegisterTask`.

1. Populate `C:\restic\secrets\repo` and `C:\restic\secrets\repo_pass`.
   Populate `access_key` and `secret_key` when you use an S3 or MinIO repository.

1. Review `C:\restic\config.toml`.
   Validate the configuration:

   ```powershell
   C:\restic\restic-ops.exe validate
   ```

> [!IMPORTANT]
> Starter templates comment `s3_access_key_file` and `s3_secret_key_file` by default.
> Uncomment both keys in `config.toml` for S3 or MinIO repositories.
> Leave both keys commented for local, SFTP, or REST repositories.
> Always run `restic-ops validate` before starting timers.
> When validation fails during `install.sh --systemd-*`, the installer enables timers without `--now`.
> It then prints the validation output and `systemctl start` command.

<details>
<summary>Manual Setup for Windows Task Scheduler (GUI or XML Import)</summary>

Import `examples/windows/restic-ops-task.xml` in Task Scheduler, or configure the task manually with these exact settings:

1. Open **Start > Windows Administrative Tools > Task Scheduler**.
1. Click **Create Task** in the **Actions** pane.
1. On the **General** tab, click `Change User or Group`.
1. Enter `SYSTEM` and click **OK** so the account reads `NT AUTHORITY\SYSTEM`.
1. Enable **Run with highest privileges**.
1. On the **Triggers** tab, add a daily trigger at `03:00`.
1. On the **Actions** tab, set the program to `C:\restic\restic-ops.exe`.
1. Set arguments to `--config "C:\restic\config.toml" --quiet backup`.
1. On the **Conditions** tab, uncheck `Start the task only if the computer is on AC power`.
1. Uncheck `Stop if the computer switches to battery power`.
1. Enable `Start only if the following network connection is available`.
1. On the **Settings** tab, enable `Run task as soon as possible after a scheduled start is missed`.
1. Set `Stop the task if it runs longer than` to `12 hours`.
1. Set `If the task is already running` to `Do not start a new instance` (`IgnoreNew`).

</details>

## Installer Options

### Linux (`install.sh`)

| Option                        | Default                                  | Behavior                                                                                                                                       |
| ----------------------------- | ---------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- |
| `--prefix <dir>`              | `/usr/local/bin`                         | Installs `restic-ops` into `<dir>` and updates `ExecStart` paths in systemd units.                                                             |
| `--config-dir <dir>`          | `/etc/restic`                            | Stores `config.toml`, `conf.d/`, and `secrets/` in `<dir>` and updates systemd units.                                                          |
| `--bash-completion-dir <dir>` | `/usr/share/bash-completion/completions` | Installs the `restic-ops` Bash completion script into `<dir>/restic-ops`.                                                                      |
| `--template <name>`           | `auto`                                   | Selects `auto`, `client`, `proxmox`, `services`, or `server`.                                                                                  |
| `--version <string>`          | Auto                                     | Overrides `main.version`. Uses the Git commit UTC timestamp `YYYY.MM.DD_HHMM-<commit>` in Git, or the current UTC `YYYY.MM.DD_HHMM` otherwise. |
| `--systemd-client`            | Required\*                               | Installs and enables the daily client backup service and timer.                                                                                |
| `--systemd-server`            | Required\*                               | Installs and enables server timers (`daily`, `export-metrics`, `unlock-stale`, and `nas` when configured).                                     |
| `--no-systemd`                | Required\*                               | Skips `systemd` unit installation.                                                                                                             |
| `--skip-build`                | Off                                      | Installs a prebuilt `./restic-ops` binary instead of compiling with Go.                                                                        |
| `--no-self-update`            | Off                                      | Disables `self-update.toml` generation even when `install.sh` runs inside a `jj` or `git` repository.                                          |
| `-h`, `--help`                | —                                        | Prints installer usage and exits `0`.                                                                                                          |

\*Pass one of `--systemd-client`, `--systemd-server`, or `--no-systemd`. When omitted, `install.sh` reuses the `systemd` mode saved in `self-update.toml` when present.

### Windows (`install.ps1`)

| Parameter           | Default     | Behavior                                                                                                                                                                    |
| ------------------- | ----------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `-InstallDir <dir>` | `C:\restic` | Sets the target directory and passes `--config-dir <dir>` to `init-config`. Rejects wildcard characters in the path.                                                        |
| `-SkipBuild`        | Off         | Requires a prebuilt `restic-ops.exe` in the script directory and fails if absent. Without this flag, `install.ps1` still installs a prebuilt `restic-ops.exe` when present. |
| `-RegisterTask`     | Off         | Creates or updates the daily `restic-ops Daily Backup` task under `NT AUTHORITY\SYSTEM`.                                                                                    |
| `-Version <string>` | Auto        | Overrides `main.version` via `-ldflags`. Uses the Git commit UTC timestamp `YYYY.MM.DD_HHMM-<commit>` in Git, or the current UTC `YYYY.MM.DD_HHMM` otherwise.               |

## CLI Reference

Global flags precede the subcommand:

- `--config <path>` — Sets the path to `config.toml` (default: `/etc/restic/config.toml` on Linux, `C:\restic\config.toml` on Windows).
- `--quiet` — Suppresses console mirroring while still writing local log files and shipping to VictoriaLogs.
- `--version` — Prints the `restic-ops` version and exits `0`. Rejects `--config`, `--quiet`, or extra arguments with exit code `2`.
- `-h`, `--help` — Prints CLI usage and exits `0`.

Every single-valued flag rejects duplicate occurrences with exit code `2`.
Repeatable flags include `inspect` assertions (`--has-target`, `--has-hook`, `--has-dropin`), `audit` `--host`, and `rewrite` `--host`, `--tag`, `--exclude`, `--iexclude`, `--exclude-file`, and `--iexclude-file`.
Explicit empty or whitespace-only flag values fail with exit code `2`.
`check` forwards arguments after `--` to `restic`, and `restic` forwards all arguments after an optional leading `--`.
All other subcommands reject positional arguments with exit code `2`.

| Subcommand                                                                                                                                                                                                                                                                                                                                                               | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `backup [--profile <name>]`                                                                                                                                                                                                                                                                                                                                              | Runs optional `self-update`, exports `restic` version, runs hooks, archives targets, and runs optional `post_chown`. Default backup runs hooks. Named profiles skip hooks unless `run_hooks = true`. If `restic` omits `self-update` and `auto_update_fail_backup` is `false`, `backup` logs a warning and skips the update.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `daily`                                                                                                                                                                                                                                                                                                                                                                  | Runs default `backup` when targets exist, then `forget` and synchronous `chown`, then parallel `check` and enabled `mirrors`. Waits once for network readiness at startup. Emits `restic_start`, `restic_end`, and `restic_status` for `operation="daily"`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `forget`                                                                                                                                                                                                                                                                                                                                                                 | Runs `restic forget` (with `--prune` by default) and optional synchronous `chown`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `check [--subset N/M \| --shards 1,3,5 [--count M] \| --count M] [-- extra restic args...]`                                                                                                                                                                                                                                                                              | Runs sharded `restic check --read-data-subset`. Rejects positional arguments before `--`, `--count 0`, duplicate shards, and combining `--subset` with `--shards` or `--count` (exit `2`). When `subset_count` is `7`, `check` selects `<ISO weekday>/7` (Monday `1` through Sunday `7`). Otherwise, it selects `((UTC epoch day mod M) + 1)/M`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `mirror [--target <name>]`                                                                                                                                                                                                                                                                                                                                               | Runs all enabled offsite mirrors in parallel, or runs one named enabled mirror.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `export-metrics`                                                                                                                                                                                                                                                                                                                                                         | Exports `restic_last_snap` and `restic_snapshot_count` per active host, and `restic_lock_count` and `restic_oldest_lock_age_seconds` by lock type. Skips hosts older than `max_snapshot_age_days` unless set to `0`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `unlock-stale`                                                                                                                                                                                                                                                                                                                                                           | Evaluates repository locks against `exclusive_max_age` and `shared_max_age`, and runs `restic unlock` when stale locks exist. Exits `1` after unlocking when `exit_nonzero_on_unlock = true`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `self-update`                                                                                                                                                                                                                                                                                                                                                            | Runs `restic self-update`, or updates `restic` via `tools.Manager` when `tools.managed = true`. Exports `restic_self_update_status` and `restic_version_info`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `update [--force]`                                                                                                                                                                                                                                                                                                                                                       | Updates `restic-ops` from the local `jj` or `git` repository recorded in `self-update.toml` (auto-detected by `install.sh`). Prefers `jj` when available and falls back to `git`. Re-runs `install.sh` with the saved installer flags when the revision changes or `--force` is passed. When `self-update.toml` exists and `tools.auto_update` is `true`, scheduled operations (`backup`, `daily`, `forget`, `check`, `export-metrics`, `unlock-stale`) also run this update automatically once per `tools.update_interval` (default `24h`), respecting `tools.fail_on_error`.                                                                                                                                                                                                                                                                                             |
| `tools status [--json]`<br>`tools <sync\|update> [--tool <name>]`                                                                                                                                                                                                                                                                                                        | Inspects, installs, or updates managed `restic`, `rclone`, and `mc` binaries outside OS packages. `status` accepts `--json` and lists paths, versions, and cooldown timestamps without root access. `sync` installs missing tools and runs due cooldown updates. `update` forces an immediate upstream query. Both `sync` and `update` accept `--tool <name>`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `audit [usage] [--host <name>]... [--by-dir [--depth <N>] [--top <N>] [--all-snapshots]] [--json]`<br>`audit large-files [--host <name>]... [--min-size <size>] [--top <N>] [--all-snapshots] [--json]`                                                                                                                                                                  | Reports per-host repository storage (`raw-data` and latest `restore-size`) alongside the repository total. Pass `--by-dir` to aggregate logical bytes by directory prefix. Run `audit large-files` to list files at or above `--min-size` (default `1GiB`). Both directory rollups and `large-files` scan the latest snapshot per host by default, or full history with `--all-snapshots`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `rewrite init-config [--template <name>] [--host <name>]... [--hosts-dir <dir>] [--output <path>]`<br>`rewrite (--host <name>... \| --all-hosts) [--rewrite-config <path>] [--use-config-excludes [--profile <name>]] [--exclude <pat>]... [--iexclude <pat>]... [--exclude-file <path>]... [--iexclude-file <path>]... [--tag <tag>]... [--apply [--forget [--prune]]]` | Previews or applies `restic rewrite` across selected hosts. `init-config` generates a TOML exclude file from a starter template with optional `[hosts.<name>]` sections and `hosts_dir`. By default, `rewrite` runs a read-only dry run (`--dry-run --verbose`). Pass `--apply` to write new snapshots under the exclusive maintenance lock and run optional `maintenance.chown`. Pass `--forget` with `--apply` to remove original snapshots. Pass `--prune` with `--forget` to run `restic prune`.                                                                                                                                                                                                                                                                                                                                                                       |
| `restic -- [args...]`                                                                                                                                                                                                                                                                                                                                                    | Runs ad-hoc interactive `restic` commands with configured credentials and TLS flags. When `tools.managed = true`, it installs missing `restic` on first run and routes install logs to `stderr`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `inspect [--profile <name>] [--json] [--has-target <path>] [--has-hook <name>] [--has-dropin <file>]`                                                                                                                                                                                                                                                                    | Lists or asserts effective targets, hooks, and drop-ins without root access or secrets. With `--profile <name>`, `inspect` reports `run_hooks` and lists hooks only when `run_hooks` is `true`. Assertion flags repeat and exit `0` only when all match.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `validate [--suggest] [--apply-excludes]`                                                                                                                                                                                                                                                                                                                                | Validates configuration syntax, non-empty secret files, secret and `conf.d` permissions, CA certificate files in PEM format, and required binaries. Validates that `backup.exclude_files` and profile `exclude_files` exist and are readable regular files. Validates `maintenance.rewrite.config_file` when configured. Fails on Windows when `maintenance.chown.enabled` or any `post_chown.enabled` is `true`. Warns when `auto_update = true` on a `restic` binary without `self-update`, or when stale-lock thresholds are under `30m`. Pass `--suggest` to report missing recommended keys, missing starter exclude patterns, detected non-empty directories not in `backup.targets`, and configuration hints. Pass `--apply-excludes` (with or without `--suggest`) to merge missing starter excludes into `config.toml` and sort `backup.excludes` alphabetically. |
| `init-config [--template <name>] [--detect] [--config-dir <dir>] [--output <path>]`                                                                                                                                                                                                                                                                                      | Prints or writes a starter `config.toml` with optional host detection and path rewriting for the configuration directory. Rejects `--output -` with exit code `2` (omit `--output` to write to `stdout`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `completion bash`                                                                                                                                                                                                                                                                                                                                                        | Prints the Bash tab-completion script to `stdout` covering all subcommands, flags, and config-backed dynamic values (`--profile`, `--target`, `--has-target`, `--has-hook`, `--has-dropin`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `help`                                                                                                                                                                                                                                                                                                                                                                   | Prints CLI usage to `stdout` and exits `0`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |

## Exit Codes

| Exit Code             | Meaning                                                                                                                                                                                                                                                          |
| --------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `0`                   | Command succeeded, or `--help`, `help`, or `--version` printed output.                                                                                                                                                                                           |
| `1`                   | Operational, configuration, validation, `stdout` write, `inspect` assertion, hook, or backup target error, or `unlock-stale` with `exit_nonzero_on_unlock = true`.                                                                                               |
| `2`                   | CLI usage or flag error: duplicate single-valued flags, empty flag values, or invalid `--version` combinations. Command errors include `init-config --output -`, invalid `check` arguments, unknown or missing subcommands, and unexpected positional arguments. |
| `6`                   | OS file lock acquisition timed out (`runtime.lock_timeout` expired).                                                                                                                                                                                             |
| `128 + signal` (Unix) | Signal stopped `restic-ops` (`129` `SIGHUP`, `130` `SIGINT`, `143` `SIGTERM`). A second signal stops the process immediately via the OS default handler.                                                                                                         |
| Subprocess code       | Forwarded exit status from `restic`, `rclone`, or `mc`. On Unix, `128 + signal` when a signal stops a child process.                                                                                                                                             |

## Configuration and Defaults

Starter configurations live in `examples/`:

- `examples/client.toml` — Standard Linux host
- `examples/windows.toml` — Windows workstation with VSS and case-insensitive excludes
- `examples/proxmox.toml` — Proxmox VE host with cluster database and VM dumps
- `examples/services-host.toml` — Container host with SQLite, VictoriaMetrics, and VictoriaLogs hooks
- `examples/backup-server.toml` — Central backup server with NAS profile, OPNsense hook, maintenance, and mirrors
- `examples/rclone.conf.example` — Sample `rclone` configuration for local MinIO and cloud S3 mirrors

| Section                        | Key Defaults and Behavior                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| ------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `[repository]`                 | `restic_binary` defaults to `/usr/bin/restic` on Unix or `C:\restic\restic.exe` on Windows. Set `ca_cert_file` or `insecure_tls`, never both. `auto_update`, `auto_update_fail_backup`, and `allow_insecure_secret_perms` default to `false`.                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `[runtime]`                    | `lock_timeout` defaults to `"30m"`. `network_wait_timeout` defaults to `"5m"` (`"0s"` disables startup network waiting). `cache_dir` is optional and overrides `RESTIC_CACHE_DIR`. `log_dir`, `lock_dir`, and `dropin_dir` use OS defaults.                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `[tools]`                      | `managed` defaults to `false`, `auto_update` to `true`, `update_interval` to `"24h"`, `timeout` to `"2m"`, and `fail_on_error` to `false`. When `managed` is `true`, `restic-ops` stores `restic`, `rclone`, and `mc` in `dir` (`/var/lib/restic-ops/bin` on Unix, `C:\restic\bin` on Windows). It installs missing tools on first run and updates them on `update_interval` when `auto_update` is `true`. `restic-ops` updates managed `restic` exclusively via `tools.Manager` and suppresses `restic self-update`. It fails closed on symlinked `tools.dir`, binary, and `.state.json` paths. Interactive `restic` passthrough commands route first-run install logs to `stderr`. |
| `[telemetry.metrics]`          | Disabled by default. `timeout` defaults to `"10s"`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `[telemetry.logs]`             | Disabled by default. `timeout` defaults to `"10s"`, `batch_size` to `50`, and `flush_interval` to `"2s"`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `[backup]`                     | `one_file_system` defaults to `true` on Unix and `false` on Windows. `expected_max_age` defaults to `"26h"`. `restic-ops` rejects explicit `"0s"` or negative values on `[backup]` and `[backup.profiles.<name>]`. `init-config` writes all exclude rules explicitly into `config.toml`.                                                                                                                                                                                                                                                                                                                                                                                             |
| `[hooks.*]`                    | `retention_days` defaults to `10` for SQLite and `30` for Proxmox and OPNsense. Set `retention_days = 0` explicitly to disable old dump pruning. `hooks.sqlite` defaults `sqlite_binary` to `"sqlite3"` and `file_suffix` to `".sqlite3"`. It requires non-empty `source_db`, `backup_dir`, and `file_prefix`, and rejects `/`, `\`, `:`, `*`, `?`, `..`, null bytes, and control characters in `file_prefix` and `file_suffix`. `hooks.opnsense.backup_dir` defaults to `/var/local/opnsense` on Unix and `C:\restic\opnsense` on Windows. VictoriaMetrics and VictoriaLogs hooks support `ca_cert_file` and `insecure_tls` in direct HTTP mode and reject both in Podman mode.     |
| `[maintenance.forget]`         | `prune` defaults to `true`. Time-based counts default to `6` hourly, `6` daily, `7` weekly, `15` monthly, and `24` yearly, with `keep_tags = ["indef"]`. Setting `keep_tags` alone keeps those time-based defaults.                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `[maintenance.check]`          | `subset_count` defaults to `7`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `[maintenance.chown]`          | `uid` and `gid` are optional (`-1` leaves that attribute unchanged). At least one must be `>= 0` when enabled. `chown` rejects bare roots and symlinks in `path`, and fails on Windows. It traverses via `os.Root.Lchown` without following symlinks inside the tree.                                                                                                                                                                                                                                                                                                                                                                                                                |
| `[maintenance.stale_locks]`    | `exclusive_max_age` defaults to `"4h"`, `shared_max_age` to `"8h"`, and `exit_nonzero_on_unlock` to `false`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `[maintenance.metrics_export]` | `max_snapshot_age_days` defaults to `60`. Set `max_snapshot_age_days = 0` explicitly to export every host regardless of age.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `[maintenance.rewrite]`        | `config_file` is optional. When set, `rewrite` loads global and per-host exclude rules from this TOML file unless `--rewrite-config` overrides it.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `[mirrors.<name>]`             | `type = "rclone"` defaults `binary` to `/usr/bin/rclone` or `rclone.exe`, sets `transfers = 32`, and supports `ca_cert_file`. `type = "mc"` defaults `binary` to `/usr/local/bin/mc` or `mc.exe`. It sets `max_attempts = 5` and `retry_delay = "5s"`, and rejects `ca_cert_file` and `config_file`.                                                                                                                                                                                                                                                                                                                                                                                 |

> [!WARNING]
> Ensure `backup.targets` covers every `backup_dir` used by SQLite, Proxmox, and OPNsense hooks so `restic` archives the dumps.
> For `rclone` mirrors, do not put `no_check_certificate` inside `rclone.conf` remote sections because `rclone` ignores it there.
> Set `ca_cert_file` under `[mirrors.<name>]` for `rclone` mirrors, or install your private CA in the OS trust store.
> `mc` mirrors reject `ca_cert_file` and rely on `~/.mc/certs/CAs/` or the OS trust store instead.

<details>
<summary>Candidate Paths for Linux and Windows</summary>

`init-config --detect` inspects these candidate paths on Linux and Windows.
It adds existing non-empty paths and unreadable directories to `backup.targets`:

- **Linux:** `/etc`, `/home`, `/root`, `/usr/local`, `/var/local`, `/var/spool/cron`, `/var/backups`, `/opt`, `/srv`, `/var/www`, `/var/mail`, `/var/docker`, `/var/lib/docker/volumes`, `/var/lib/containers/storage/volumes`, `/var/lib/pve`, `/var/lib/pve-cluster`, `/var/lib/pve-firewall`, and `/var/lib/pve-manager`.
  On `proxmox` and `server` templates, `/var/local` stays in `targets` even when empty so `restic` archives hook dumps.
- **Windows:** `C:\Users`, `<config-dir>\config.toml` (always preserved in `targets` on Windows), `C:\Data`, `C:\Projects`, and `C:\inetpub`.

Missing or empty candidates appear as comments at the top of the generated `config.toml`.

</details>

## Drop-In Integration (`conf.d`)

External tools such as `podctl` can register backup targets and hooks without editing `config.toml`.
Place a `*.toml` file in `/etc/restic/conf.d/` (`0644`, owned by `root:root`) or `C:\restic\conf.d\`.
`restic-ops` loads `*.toml` drop-in files in lexical order and ignores subdirectories and non-`.toml` files.
See `examples/conf.d/10-app-example.toml`:

```toml
[backup]
targets = ["/var/lib/myapp"]
extra_excludes = ["/var/lib/myapp/tmp/**"]

[[hooks.sqlite]]
name = "myapp-db"
source_db = "/var/lib/myapp/data.sqlite3"
backup_dir = "/var/lib/myapp/backups"
file_prefix = "myapp-"
file_suffix = ".sqlite3"
retention_days = 7

[[hooks.pre]]
name = "myapp-snap"
command = "/usr/local/bin/myapp-snap.sh"
args = ["--mode", "snapshot"]

[[hooks.post]]
name = "myapp-unsnap"
command = "/usr/local/bin/myapp-unsnap.sh"
```

### Drop-In Contract (`podctl` \<-> `restic-ops`)

Both `podctl` and `restic-ops` enforce this drop-in contract:

| Rule                                            | Contract                                                                                                                                                                                                                                                                                                                                    |
| ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Path and Unix permissions                       | Place drop-in files at `/etc/restic/conf.d/*.toml`. On Unix, `conf.d/` uses mode `0755`, files use mode `0644`, and `root:root` owns both. `restic-ops` rejects group-writable or world-writable modes (`mode & 0022 != 0`) and untrusted owners.                                                                                           |
| Symlinks and NTFS junctions                     | Both `dropin_dir` and drop-in files reject symlinks, non-regular files, and Windows NTFS junctions (`os.ModeIrregular`).                                                                                                                                                                                                                    |
| Allowed TOML sections                           | Drop-in files can declare only `[backup]` (`targets`, `extra_excludes`, `profile`) and `[hooks]`. `restic-ops` rejects unknown keys and sections such as `[repository]` or `[telemetry]`.                                                                                                                                                   |
| Global hook uniqueness                          | Singleton hooks (`proxmox`, `opnsense`, `victoriametrics`, `victorialogs`) fail closed when already enabled or when fields appear with `enabled = false`. Within each list (`hooks.sqlite`, `hooks.pre`, `hooks.post`), hook names (or `source_db` or `command` when `name` is empty) must be unique across `config.toml` and all drop-ins. |
| `hooks.sqlite` schema                           | Each `[[hooks.sqlite]]` entry requires non-empty `source_db`, `backup_dir`, and `file_prefix`. `file_prefix` and `file_suffix` reject `/`, `\`, `:`, `*`, `?`, `..`, null bytes, and control characters.                                                                                                                                    |
| Direct execution (`hooks.pre` and `hooks.post`) | `hooks.pre` and `hooks.post` pass `command` and `args` directly to `exec.Command` (`execve` on Unix) without a shell or shell splitting. Put each argument in a separate element of `args`.                                                                                                                                                 |

Standard users and installers can inspect drop-ins without root access:

```bash
restic-ops inspect
restic-ops inspect --json
restic-ops inspect \
  --has-target /var/lib/myapp \
  --has-hook myapp-snap \
  --has-hook myapp-unsnap \
  --has-dropin 10-myapp.toml
```

### SQLite Online Backup and Cross-UID WAL Invariant

`hooks.sqlite` coordinates online database backups for host services and rootless containers such as `phone_mon` under `podman`.

1. `restic-ops` resolves `source_db` and `backup_dir` to absolute paths.
   It validates all ancestor directories and `backup_dir`, and rejects symlinks, Windows NTFS junctions (`os.ModeIrregular`), and non-directories.
1. `restic-ops` requires `source_db` to be a non-empty regular file and rejects symlinks on `source_db`.
1. `restic-ops` creates a private `0600` temporary file in `backup_dir`.
   It then runs `sqlite3 -bail -readonly -cmd ".timeout 30000" <source_db> ".backup '<tmp>'"`.
1. `restic-ops` validates that the temporary backup is a regular non-symlink file with the `SQLite format 3\x00` header.
   It sets mode `0600`, syncs the file, and renames it atomically to `<file_prefix><YYYY-MM-DD><file_suffix>`.

Host `root` runs `sqlite3 -bail -readonly .backup` against rootless container WAL-mode databases (`0600`, such as `phone_mon`'s `phonemon.db`).
SQLite opens or creates `-wal` and `-shm` sidecar files during that read.
On local filesystems, SQLite calls `fchown` on temporary `-wal` and `-shm` files to restore ownership to the database owner.

> [!WARNING]
> On SELinux-enforcing hosts with `:Z` volume labels, host `root` can create `-wal` or `-shm` files with host labels.
> Those host labels can conflict with container MCS labels.
> Validate SELinux labels on `:Z` mounts so rootless containers keep access to WAL-mode databases after backups.

## Exported Metrics and Operation Labels

### Metrics (VictoriaMetrics)

All metrics include `job="restic-ops"` and `host="<hostname>"` (for `restic_last_snap` and `restic_snapshot_count`, `host` is the snapshot hostname).

| Metric                            | Labels                                | Description                                                                                                                        |
| --------------------------------- | ------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| `restic_start`                    | `job`, `host`, `operation`            | Unix epoch seconds when the operation started after acquiring locks.                                                               |
| `restic_end`                      | `job`, `host`, `operation`            | Unix epoch seconds when the operation finished.                                                                                    |
| `restic_duration_seconds`         | `job`, `host`, `operation`            | Elapsed seconds for the operation.                                                                                                 |
| `restic_status`                   | `job`, `host`, `operation`            | Exit code (`0` for success, `6` for lock timeout, other non-zero for error).                                                       |
| `restic_last_success_timestamp`   | `job`, `host`, `operation`            | Unix epoch seconds when the operation last exited `0`.                                                                             |
| `restic_expected_max_age_seconds` | `job`, `host`, `operation`            | Configured maximum expected age in seconds before dashboards mark an operation overdue (`backup.expected_max_age`, default `26h`). |
| `restic_version_info`             | `job`, `host`, `operation`, `version` | Always `1`, recording the active `restic` version string.                                                                          |
| `restic_ops_version_info`         | `job`, `host`, `operation`, `version` | Always `1`, recording the active `restic-ops` version string.                                                                      |
| `restic_self_update_status`       | `job`, `host`, `operation`            | Exit code from `restic self-update`.                                                                                               |
| `restic_hook_status`              | `job`, `host`, `operation`, `phase`   | Hook result (`0` for success, `1` for error) for `pre` and `post` phases.                                                          |
| `restic_tool_update_status`       | `job`, `host`, `operation`, `tool`    | Managed tool install or update result (`0` for success, `1` for error).                                                            |
| `restic_backup_bytes_added`       | `job`, `host`, `operation`            | Bytes added to the repository during a backup.                                                                                     |
| `restic_backup_bytes_total`       | `job`, `host`, `operation`            | Total bytes processed during a backup.                                                                                             |
| `restic_backup_files_new`         | `job`, `host`, `operation`            | Count of new files in a backup.                                                                                                    |
| `restic_backup_files_changed`     | `job`, `host`, `operation`            | Count of changed files in a backup.                                                                                                |
| `restic_backup_files_total`       | `job`, `host`, `operation`            | Total files processed in a backup.                                                                                                 |
| `restic_last_snap`                | `job`, `host`, `operation`            | Latest snapshot Unix timestamp per active host.                                                                                    |
| `restic_snapshot_count`           | `job`, `host`, `operation`            | Total snapshot count per active host.                                                                                              |
| `restic_lock_count`               | `job`, `host`, `operation`, `type`    | Active repository lock count split by `shared` and `exclusive` type.                                                               |
| `restic_oldest_lock_age_seconds`  | `job`, `host`, `operation`, `type`    | Age in seconds of the oldest active lock for each type (`0` when none).                                                            |
| `restic_stale_locks_unlocked`     | `job`, `host`, `operation`            | Count of stale locks detected when unlocking.                                                                                      |

Import the Grafana dashboard for VictoriaMetrics from `examples/grafana/restic-ops-dashboard.json`.

When lock acquisition times out, `restic-ops` pushes `restic_status` with value `6` for that `operation` and exits `6`.
It does not push `restic_start` or `restic_end`, and it does not truncate the running operation's local log file.

### Operation Label Mapping

| Command                       | `operation` Label                                                 |
| ----------------------------- | ----------------------------------------------------------------- |
| `daily`                       | `daily` (emits `restic_start`, `restic_end`, and `restic_status`) |
| `backup`                      | `backup`                                                          |
| `backup --profile <name>`     | `backup-<profile>`                                                |
| `forget`                      | `forget`                                                          |
| `rewrite --apply`             | `rewrite`                                                         |
| `check`                       | `check_<N>_of_<M>`                                                |
| `mirror`                      | `mirror_<name>`                                                   |
| `export-metrics`              | `last-snap-export`                                                |
| `unlock-stale`                | `rm_stale_locks`                                                  |
| `self-update`                 | `self-update`                                                     |
| `tools sync` / `tools update` | `tools-sync` / `tools-update`                                     |

> [!NOTE]
> `restic unlock` removes repository locks older than 30 minutes once `unlock-stale` finds a lock exceeding `exclusive_max_age` or `shared_max_age`.

## Security and Misconfiguration Guards

| Guard                                  | Enforcement                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| -------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Secret permissions and `O_NOFOLLOW`    | Unix opens secrets with `O_NOFOLLOW` and `O_NONBLOCK`, rejects symlinks and non-regular files, and caps reads at `1 MiB`. Unix rejects group or other permission bits (`mode & 0077 == 0`, such as `0400` or `0600`). Root runs require root ownership, and non-root runs require root or current-user ownership. Setting `repository.allow_insecure_secret_perms = true` skips mode and owner validation while still rejecting symlinks and non-regular files. Windows rejects symlinks and non-regular files and caps reads at `1 MiB`. `install.ps1` restricts `$InstallDir` and `$ConfDDir` to `SYSTEM`, `Administrators`, and read-only `Users` using universal SIDs. It restricts `$SecretsDir`, `$LogsDir`, and `$LocksDir` to `SYSTEM` and `Administrators`. |
| Config and drop-in file guards         | `config.toml` and `conf.d/*.toml` reject symlinks, FIFOs, and other non-regular files, and cap reads at `10 MiB`. On Unix, they also reject group-writable or world-writable modes (`mode & 0022 != 0`) and untrusted owners.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| Windows NTFS junction hardening        | `tools.dir`, `dropin_dir`, SQLite `source_db` ancestors and `backup_dir`, and temporary cache directories reject Windows NTFS junctions (`os.ModeIrregular`) and symlinks (`mode & os.ModeType != os.ModeDir`). `install.ps1` also rejects NTFS reparse points on ancestors, managed directories, and `conf.d` or private descendants before setting ACLs.                                                                                                                                                                                                                                                                                                                                                                                                           |
| Environment isolation                  | `restic-ops` clears 21 ambient `RESTIC_*` and `AWS_*` variables via `UnsetEnv` before injecting configured values. `runtime.cache_dir` sets `RESTIC_CACHE_DIR` explicitly. When `runtime.cache_dir` is unset, `restic-ops` keeps ambient `RESTIC_CACHE_DIR`. On Unix, if `RESTIC_CACHE_DIR`, `XDG_CACHE_HOME`, and `HOME` are absent, `restic-ops` supplies a fallback cache directory. On Windows, `restic-ops` supplies a fallback cache directory when `RESTIC_CACHE_DIR` and `LocalAppData` are absent.                                                                                                                                                                                                                                                          |
| Startup network readiness              | Wrapped operations wait up to `runtime.network_wait_timeout` for TCP endpoints for remote `s3:` or `rest:` repositories. Network waits finish before `restic-ops` opens remote log streams or pushes `restic_start`. Endpoint probing respects `HTTP_PROXY` and `HTTPS_PROXY`. Local or non-TCP repositories cap best-effort telemetry-only waits at `15s`. The `daily` pipeline waits once at startup so child operations skip repeated waits.                                                                                                                                                                                                                                                                                                                      |
| Managed binary downloads               | Managed downloads enforce HTTPS, host allowlists on redirects, size limits, and SHA-256 verification before extracting or replacing binaries. Managed binary operations fail closed on symlinked `tools.dir`, binary, and `.state.json` paths. Updates write to private temporary files before atomic rename under an exclusive `tools` lock.                                                                                                                                                                                                                                                                                                                                                                                                                        |
| HTTP redirect and response validation  | All telemetry and hook HTTP clients reject redirects to prevent SSRF and HTTPS-to-HTTP downgrades. `hooks.opnsense` enforces `https`, caps downloads at `64 MiB`, and validates strict XML. VictoriaMetrics and VictoriaLogs hooks validate JSON responses.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `daily` and `repo_maintenance` locking | `daily` acquires the exclusive `daily` pipeline lock. `forget` and `rewrite --apply` acquire the exclusive `repo_maintenance` lock. `backup`, `check`, and `mirror` acquire the shared `repo_maintenance` lock alongside their per-operation exclusive lock.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| Lock-before-log-truncation             | Operations acquire OS locks before opening local log files so contending runs never overwrite an active run's logs.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| Scoped post-hook cleanup               | `backup` tracks which pre-hooks started and runs post-hook cleanup only for started hooks, even after failure or termination signals.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| Complete-then-error target inspection  | `backup` inspects all targets and passes existing files and directories, including empty entries, to `restic backup`. It exits with code `1` after the backup finishes if any target is missing, unreadable, unmatched, empty, or non-regular.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| Atomic `0600` hook dumps               | SQLite, Proxmox, and OPNsense hooks write dumps to private temporary files and rename them atomically with mode `0600`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| Validation guards                      | `restic-ops validate` validates non-empty secret files, secret and `conf.d` permissions, CA certificate files in PEM format, and regular `exclude_files`. It validates required binaries, Windows `chown` restrictions, and `< 30m` stale-lock thresholds. When `tools.managed = true`, it rejects symlinked `tools.dir` and managed binary paths.                                                                                                                                                                                                                                                                                                                                                                                                                   |

## Development and Testing

Development and building require `Go 1.27.4+` (matching `go.mod`).

Run the full test suite with race detection enabled:

```bash
go test -race -count=1 ./...
go vet ./...
```

Cross-compile static binaries for Linux and Windows (Go stamps Git VCS metadata as `YYYY.MM.DD_HHMM-<commit>` automatically, or pass `-X main.version=...` for builds outside Git):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o restic-ops ./cmd/restic-ops
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o restic-ops.exe ./cmd/restic-ops
```
