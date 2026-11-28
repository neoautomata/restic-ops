# restic-ops

`restic-ops` is a single static binary in Go for encrypted `restic` backups, application snapshots, repository maintenance, offsite mirrors, and observability on Linux and Windows hosts.

## Purpose and Architecture

`restic-ops` uses one binary and one TOML configuration file per host.
Every workstation, container host, hypervisor, and backup server runs the same CLI with host-specific rules.

```mermaid
flowchart LR
  Daily["daily pipeline (exclusive daily lock)"] --> Backup["backup (shared repo_maintenance lock)"]
  Backup --> Forget["forget and chown (exclusive repo_maintenance lock)"]
  Forget --> Check["check (shared repo_maintenance lock)"]
  Forget --> Mirrors["mirrors in parallel (shared repo_maintenance lock)"]

  Backup --> Logs["Local logs and VictoriaLogs"]
  Forget --> Logs
  Check --> Logs
  Mirrors --> Logs

  Backup --> Metrics["VictoriaMetrics metrics"]
  Forget --> Metrics
  Check --> Metrics
  Mirrors --> Metrics
```

Core guarantees:

- **Unified execution wrapper:** Every operation acquires OS file locks, writes per-stream log files, ships batched logs to VictoriaLogs, and pushes metrics to VictoriaMetrics.
- **Built-in snapshot hooks:** Modules dump SQLite databases, Proxmox VE cluster and VM files, OPNsense XML, VictoriaMetrics snapshots, and VictoriaLogs snapshots.
  Post-hooks remove temporary snapshots and prune old dump files after backup failure or termination signals.
- **Complete-then-error target checks:** During `backup`, `restic-ops` inspects all configured targets and passes existing files and directories, including empty directories, to `restic backup`.
  It then exits with code `1` after the backup finishes if any target was missing, unmatched, empty, or non-regular.
- **Rootless inspection via `conf.d`:** Root installers place `*.toml` files in `conf.d/`.
  Standard users run `restic-ops inspect` to list installed targets and hooks without reading secrets.
- **Cross-platform builds:** One Go codebase builds static binaries for Linux and Windows (`CGO_ENABLED=0`).

## Quick Start

### Linux

1. Run the installer as root:

   ```bash
   sudo ./install.sh
   ```

   The script checks prerequisites, builds a static binary in a temporary directory, and installs `/usr/local/bin/restic-ops`.
   It creates `/etc/restic` (`0755`), `/etc/restic/conf.d` (`0755`), `/etc/restic/secrets` (`0700`), `/var/log/restic` (`0750`), and `/run/lock/restic-ops` (`0750`) owned by root.
   It installs `/etc/tmpfiles.d/restic-ops.conf` when `/etc/tmpfiles.d` exists so `/run/lock/restic-ops` persists across reboots.
   It also creates empty `0600` placeholder files under `/etc/restic/secrets/` and generates `/etc/restic/config.toml` when absent.

1. Populate `/etc/restic/secrets/repo` and `/etc/restic/secrets/repo_pass` with mode `0600`.
   For S3 or MinIO repositories, populate `/etc/restic/secrets/access_key` and `/etc/restic/secrets/secret_key` as well.

1. Review `/etc/restic/config.toml`.
   Edit `targets`, `excludes`, hooks, telemetry URLs, and `auto_update`.

1. Check the configuration:

   ```bash
   sudo restic-ops validate
   ```

1. Enable `systemd` timers during installation or later:

   ```bash
   # Linux client (daily persistent timer)
   sudo ./install.sh --systemd-client

   # Backup server (daily pipeline, optional nas profile, 2m metrics, 30m lock check)
   sudo ./install.sh --systemd-server
   ```

   To schedule jobs with `anacron` or `cron` instead of `systemd`, see `examples/anacrontab.example` and `examples/server-crontab.example`.

### Windows

1. Save the Windows `restic` release executable as `C:\restic\restic.exe`.

1. Run `install.ps1` in an elevated PowerShell session:

   ```powershell
   .\install.ps1 -RegisterTask
   ```

   To install a prebuilt `restic-ops.exe` beside `install.ps1`, pass `-SkipBuild`:

   ```powershell
   .\install.ps1 -SkipBuild -RegisterTask
   ```

   The installer creates `C:\restic` and its `conf.d`, `secrets`, `logs`, and `locks` directories.
   It restricts NTFS permissions with universal Windows SIDs (`*S-1-5-18`, `*S-1-5-32-544`, `*S-1-5-32-545`).
   It generates `C:\restic\config.toml` when absent and registers a daily `NT AUTHORITY\SYSTEM` task when you pass `-RegisterTask`.

1. Populate `C:\restic\secrets\repo` and `C:\restic\secrets\repo_pass`.
   Populate `access_key` and `secret_key` when you use an S3 or MinIO repository.

1. Review `C:\restic\config.toml`.
   Check the configuration:

   ```powershell
   C:\restic\restic-ops.exe validate
   ```

> [!IMPORTANT]
> Starter templates comment `s3_access_key_file` and `s3_secret_key_file` by default.
> Uncomment both keys in `config.toml` for S3 or MinIO repositories.
> Leave both keys commented for local, SFTP, or REST repositories.
> Always run `restic-ops validate` before starting timers.
> When validation fails during `install.sh --systemd-*`, the installer enables timers without `--now` and prints the validation output and `systemctl start` command.

<details>
<summary>Manual Setup for Windows Task Scheduler (GUI or XML Import)</summary>

Import `examples/windows/restic-ops-task.xml` in Task Scheduler, or configure the task manually with these exact settings:

1. Open **Start > Windows Administrative Tools > Task Scheduler**.
1. Click **Create Task** in the **Actions** pane.
1. On the **General** tab, click **Change User or Group**.
1. Enter `SYSTEM` and click **OK** so the account reads `NT AUTHORITY\SYSTEM`.
1. Enable **Run with highest privileges**.
1. On the **Triggers** tab, add a daily trigger at `03:00`.
1. On the **Actions** tab, set the program to `C:\restic\restic-ops.exe`.
1. Set arguments to `--config "C:\restic\config.toml" --quiet backup`.
1. On the **Conditions** tab, uncheck **Start the task only if the computer is on AC power**.
1. Uncheck **Stop if the computer switches to battery power**.
1. Enable **Start only if the following network connection is available**.
1. On the **Settings** tab, enable **Run task as soon as possible after a scheduled start is missed**.
1. Set **Stop the task if it runs longer than** to `12 hours`.
1. Set **If the task is already running** to **Do not start a new instance** (`IgnoreNew`).

</details>

## Installer Options

### Linux (`install.sh`)

| Option | Default | Behavior |
| --- | --- | --- |
| `--prefix <dir>` | `/usr/local/bin` | Installs `restic-ops` into `<dir>` and updates `ExecStart` paths in systemd units. |
| `--config-dir <dir>` | `/etc/restic` | Stores `config.toml`, `conf.d/`, and `secrets/` in `<dir>` and updates systemd units. |
| `--template <name>` | `auto` | Selects `auto`, `client`, `windows`, `proxmox`, `services`, or `server`. |
| `--systemd-client` | Off | Installs and enables the daily client backup service and timer. |
| `--systemd-server` | Off | Installs and enables server timers (`daily`, `export-metrics`, `unlock-stale`, and `nas` when configured). |
| `--skip-build` | Off | Installs a prebuilt `./restic-ops` binary instead of compiling with Go. |
| `-h`, `--help` | — | Prints installer usage and exits `0`. |

### Windows (`install.ps1`)

| Parameter | Default | Behavior |
| --- | --- | --- |
| `-InstallDir <dir>` | `C:\restic` | Sets the target directory and passes `--config-dir <dir>` to `init-config`. |
| `-SkipBuild` | Off | Installs a prebuilt `restic-ops.exe` from the script directory instead of compiling. |
| `-RegisterTask` | Off | Creates or updates the daily `restic-ops Daily Backup` task under `NT AUTHORITY\SYSTEM`. |
| `-Version <string>` | `""` | Embeds `main.version` into the compiled `restic-ops.exe` binary via `-ldflags`. |

## CLI Reference

Global flags precede the subcommand:

- `--config <path>` — Sets the path to `config.toml` (default: `/etc/restic/config.toml` on Linux, `C:\restic\config.toml` on Windows).
- `--quiet` — Suppresses console mirroring while still writing local log files and shipping to VictoriaLogs.
- `--version` — Prints the `restic-ops` version and exits `0`.
- `-h`, `--help` — Prints CLI usage and exits `0`.

`check` and `restic` accept trailing extra arguments and forward them to `restic`.
All other subcommands reject unexpected positional arguments with exit code `2`.

| Subcommand | Description |
| --- | --- |
| `backup [--profile <name>]` | Runs optional `self-update`, exports `restic` version, runs hooks, archives targets, and runs optional `post_chown`. Default backup runs hooks. Named profiles skip hooks unless `run_hooks = true`. |
| `daily` | Runs default `backup` when targets exist, then `forget` and synchronous `chown`, then parallel `check` and enabled `mirrors`. |
| `forget` | Runs `restic forget` (with `--prune` by default) and optional synchronous `chown`. |
| `check [--subset N/M \| --shards 1,3,5 [--count M] \| --count M] [-- extra restic args...]` | Runs sharded `restic check --read-data-subset`. Do not combine `--subset` and `--count`. When `subset_count` is `7`, `check` selects `<ISO weekday>/7` (Monday `1` through Sunday `7`). Otherwise, it selects `((UTC epoch day mod M) + 1)/M`. |
| `mirror [--target <name>]` | Runs all enabled offsite mirrors in parallel, or runs one named enabled mirror. |
| `export-metrics` | Exports `restic_last_snap` per active host and `restic_lock_count`. Skips hosts older than `max_snapshot_age_days` unless set to `0`. |
| `unlock-stale` | Evaluates repository locks against `exclusive_max_age` and `shared_max_age`, and runs `restic unlock` when stale locks exist. Exits `1` after unlocking when `exit_nonzero_on_unlock = true`. |
| `self-update` | Runs `restic self-update` and exports `restic_self_update_status` and `restic_version_info`. |
| `restic -- [args...]` | Runs ad-hoc interactive `restic` commands with configured credentials and TLS flags. |
| `inspect [--profile <name>] [--has-target <path>] [--has-hook <name>] [--has-dropin <file>] [--json]` | Lists or checks effective targets, hooks, and drop-ins without root access or secrets. With `--profile <name>`, `inspect` reports `run_hooks` and lists hooks only when `run_hooks` is `true`. Assertion flags are repeatable and exit `0` only when all match. |
| `validate` | Checks configuration syntax, non-empty secret files, secret and `conf.d` directory permissions, PEM CA certificate files, and required binaries. Warns when stale-lock thresholds are under `30m`. |
| `init-config [--detect] [--template <name>] [--config-dir <dir>] [--output <path>]` | Prints or writes a starter `config.toml` with optional host detection and path rewriting for the configuration directory. |
| `help` | Prints CLI usage to `stdout` and exits `0`. |

## Exit Codes

| Exit Code | Meaning |
| --- | --- |
| `0` | Command succeeded, or `--help`, `help`, or `--version` printed output. |
| `1` | Configuration error, validation failure, missing `inspect` assertion, hook failure, missing or empty or non-regular backup target, `unlock-stale` with `exit_nonzero_on_unlock = true`, or runtime error. |
| `2` | Invalid CLI flags, unknown subcommand, missing subcommand, or unexpected positional arguments. |
| `6` | OS file lock acquisition timed out (`runtime.lock_timeout` expired). |
| Subprocess code / `128 + signal` | Forwarded exit status from `restic`, `rclone`, or `mc`, or `128 + signal` on Unix when a signal stops a child process. |

## Configuration and Defaults

Starter configurations live in `examples/`:

- `examples/client.toml` — Standard Linux host
- `examples/windows.toml` — Windows workstation with VSS and case-insensitive excludes
- `examples/proxmox.toml` — Proxmox VE host with cluster database and VM dumps
- `examples/services-host.toml` — Container host with SQLite, VictoriaMetrics, and VictoriaLogs hooks
- `examples/backup-server.toml` — Central backup server with NAS profile, OPNsense hook, maintenance, and mirrors
- `examples/rclone.conf.example` — Sample `rclone` configuration for local MinIO and cloud S3 mirrors

| Section | Key Defaults and Behavior |
| --- | --- |
| `[repository]` | `restic_binary` defaults to `/usr/bin/restic` or `C:\restic\restic.exe`. Set `ca_cert_file` or `insecure_tls`, never both. `auto_update` defaults to `false`, and `auto_update_fail_backup` defaults to `false`. |
| `[runtime]` | `lock_timeout` defaults to `"30m"`. `log_dir`, `lock_dir`, and `dropin_dir` use OS defaults. |
| `[telemetry.metrics]` | Disabled by default. `timeout` defaults to `"10s"`. |
| `[telemetry.logs]` | Disabled by default. `timeout` defaults to `"10s"`, `batch_size` to `50`, and `flush_interval` to `"2s"`. |
| `[backup]` | `one_file_system` defaults to `true` on Unix and `false` on Windows. `init-config` writes all exclude rules explicitly into `config.toml`. |
| `[hooks.*]` | `retention_days` defaults to `10` for SQLite and `30` for Proxmox and OPNsense. Set `retention_days = 0` explicitly to disable old dump pruning. VictoriaMetrics and VictoriaLogs hooks support `ca_cert_file` in direct HTTP mode and reject it in Podman mode. |
| `[maintenance.forget]` | `prune` defaults to `true`. Time-based counts default to `6` hourly, `6` daily, `7` weekly, `15` monthly, and `24` yearly, with `keep_tags = ["indef"]`. Setting `keep_tags` alone keeps those time-based defaults. |
| `[maintenance.check]` | `subset_count` defaults to `7`. |
| `[maintenance.chown]` | `uid` and `gid` are optional (`-1` leaves that attribute unchanged). At least one must be `>= 0` when enabled. `chown` rejects bare roots and symlinks in `path`, traverses via `os.Root.Lchown` without following symlinks inside the tree, and returns an error if enabled on Windows. |
| `[maintenance.stale_locks]` | `exclusive_max_age` defaults to `"4h"`, `shared_max_age` to `"8h"`, and `exit_nonzero_on_unlock` to `false`. |
| `[maintenance.metrics_export]` | `max_snapshot_age_days` defaults to `60`. Set `max_snapshot_age_days = 0` explicitly to export every host regardless of age. |
| `[mirrors.<name>]` | Supports `type = "rclone"` (`transfers = 32`, supports `ca_cert_file`) and `type = "mc"` (`max_attempts = 5`, `retry_delay = "5s"`, rejects `ca_cert_file`). |

> [!WARNING]
> Ensure `backup.targets` covers every `backup_dir` used by SQLite, Proxmox, and OPNsense hooks so `restic` archives the dumps.
> For `rclone` mirrors, do not put `no_check_certificate` inside `rclone.conf` remote sections because `rclone` ignores it there.
> Set `ca_cert_file` under `[mirrors.<name>]` for `rclone` mirrors, or install your private CA in the OS trust store.
> `mc` mirrors reject `ca_cert_file` and rely on `~/.mc/certs/CAs/` or the OS trust store instead.

<details>
<summary>Candidate Paths for Linux and Windows</summary>

When `init-config --detect` runs, it inspects these candidate paths and adds existing non-empty paths and permission-denied directories on both Linux and Windows to `backup.targets`:

- **Linux:** `/etc`, `/home`, `/root`, `/usr/local`, `/var/local`, `/var/spool/cron` (falling back to `/var/spool/cron/crontabs`), `/var/backups`, `/opt`, `/srv`, `/var/www`, `/var/mail`, `/var/docker`, `/var/lib/docker/volumes`, `/var/lib/containers/storage/volumes`, `/var/lib/pve`, `/var/lib/pve-cluster`, `/var/lib/pve-firewall`, and `/var/lib/pve-manager`.
  On `proxmox` and `server` templates, `/var/local` stays in `targets` even when empty so `restic` archives hook dumps.
- **Windows:** `C:\Users`, `<config-dir>\config.toml` (always preserved in `targets` on Windows), `C:\Data`, `C:\Projects`, and `C:\inetpub`.

Missing or empty candidates appear as comments at the top of the generated `config.toml`.

</details>

## Drop-In Integration (`conf.d`)

External services can register backup targets and hooks without editing `config.toml`.
Place a `*.toml` file in `/etc/restic/conf.d/` (`0644`, owned by root) or `C:\restic\conf.d\`.
See `examples/conf.d/10-app-example.toml`:

```toml
[backup]
targets = ["/var/lib/myapp"]
extra_excludes = ["/var/lib/myapp/tmp/**"]

[[hooks.pre]]
name = "myapp-snap"
command = "/usr/local/bin/myapp-snap.sh"

[[hooks.post]]
name = "myapp-unsnap"
command = "/usr/local/bin/myapp-unsnap.sh"
```

Drop-in rules:

- Drop-in files can only declare `[backup]` (`targets`, `extra_excludes`, `profile`) and `[hooks]`.
- `restic-ops` rejects unknown sections such as `[repository]` or `[telemetry]`.
- Singleton hooks (`proxmox`, `opnsense`, `victoriametrics`, `victorialogs`) fail closed when already enabled or when fields appear with `enabled = false`.
- Duplicate `sqlite`, `pre`, or `post` hook names fail closed.
- On Unix, `restic-ops` rejects symlinks, group-writable or world-writable drop-in files and directories, and non-root files when running as root.

Standard users and installers can check drop-ins without root access:

```bash
restic-ops inspect
restic-ops inspect --json
restic-ops inspect \
  --has-target /var/lib/myapp \
  --has-hook myapp-snap \
  --has-hook myapp-unsnap \
  --has-dropin 10-myapp.toml
```

## Exported Metrics and Operation Labels

### Metrics (VictoriaMetrics)

| Metric | Labels | Description |
| --- | --- | --- |
| `restic_start` | `job`, `operation` | Unix epoch seconds when the operation started after acquiring locks. |
| `restic_end` | `job`, `operation` | Unix epoch seconds when the operation finished. |
| `restic_status` | `job`, `operation` | Exit code (`0` for success, `6` for lock timeout, other non-zero for error). |
| `restic_version_info` | `job`, `operation`, `version` | Always `1`, recording the active `restic` version string. |
| `restic_self_update_status` | `job`, `operation` | Exit code from `restic self-update`. |
| `restic_last_snap` | `job`, `host`, `operation` | Latest snapshot Unix timestamp per active host. |
| `restic_lock_count` | `job`, `operation` | Count of active locks in the `restic` repository. |
| `restic_stale_locks_unlocked` | `job`, `operation` | Count of stale locks detected when unlocking. |

When lock acquisition times out, `restic-ops` pushes `restic_status` with value `6` for that `operation` and exits `6`.
It does not push `restic_start` or `restic_end`, and it does not truncate the running operation's local log file.

### Operation Label Mapping

| Command | `operation` Label |
| --- | --- |
| `daily` | `daily` (emitted on `restic_status` when the `daily` lock fails) |
| `backup` | `backup` |
| `backup --profile <name>` | `<profile>-backup` |
| `forget` | `forget` |
| `check` | `check_<N>_of_<M>` |
| `mirror` | `mirror_<name>` |
| `export-metrics` | `last-snap-export` |
| `unlock-stale` | `rm_stale_locks` |
| `self-update` | `self-update` |

> [!NOTE]
> `restic unlock` removes repository locks older than 30 minutes once `unlock-stale` finds a lock exceeding `exclusive_max_age` or `shared_max_age`.

## Security and Misconfiguration Guards

| Guard | Enforcement |
| --- | --- |
| Secret permissions and `O_NOFOLLOW` | Unix opens secrets with `O_NOFOLLOW` and `O_NONBLOCK`, rejects symlinks and FIFOs, and enforces mode `0600` and root ownership. Windows `install.ps1` restricts `$InstallDir` and `$ConfDDir` to `SYSTEM`, `Administrators`, and read-only `Users` using universal SIDs. It restricts `$SecretsDir`, `$LogsDir`, and `$LocksDir` to `SYSTEM` and `Administrators` only. |
| Environment isolation | `restic` invocations clear 14 ambient `RESTIC_*` credential, repository, and TLS variables and `AWS_*` credential and endpoint variables via `UnsetEnv` before injecting configured values. Variables such as `RESTIC_CACHE_DIR` remain unchanged. |
| `daily` and `repo_maintenance` locking | `daily` acquires the exclusive `daily` pipeline lock. `forget` acquires the exclusive `repo_maintenance` lock. `backup`, `check`, and `mirror` acquire the shared `repo_maintenance` lock alongside their per-operation exclusive lock. |
| Lock-before-log-truncation | Operations acquire OS locks before opening local log files so contending runs never overwrite an active run's logs. |
| Complete-then-error target checks | `backup` inspects all targets and passes existing files and directories, including empty directories, to `restic backup`. It exits with code `1` after the backup finishes if any target was missing, unmatched, empty, or non-regular. |
| Atomic `0600` hook dumps | SQLite, Proxmox, and OPNsense hooks write dumps to private temporary files and rename them atomically with mode `0600`. |
| HTTPS-only OPNsense hook | `hooks.opnsense` enforces `https`, rejects HTTP redirects so Basic Auth credentials never leak, limits downloads to 64 MiB, and checks strict XML. |
| Validation guards | `restic-ops validate` checks non-empty secret files, secret and `conf.d` permissions, PEM CA certificate files, required binaries, and `< 30m` stale-lock thresholds. |

## Development and Testing

Run the full test suite with race detection enabled:

```bash
go test -race -count=1 ./...
go vet ./...
```

Cross-compile static binaries for Linux and Windows:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o restic-ops ./cmd/restic-ops
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o restic-ops.exe ./cmd/restic-ops
```
