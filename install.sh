#!/usr/bin/env bash
set -euo pipefail

# Install restic-ops on Linux hosts.
# This script checks prerequisites, builds a static binary, and creates restricted directories.
# It also generates a starter configuration when absent and installs optional systemd timers.

PREFIX="/usr/local/bin"
CONFIG_DIR="/etc/restic"
LOG_DIR="/var/log/restic"
LOCK_DIR="/run/lock/restic-ops"
TEMPLATE="auto"
INSTALL_SYSTEMD=""
SYSTEMD_CLIENT=0
SYSTEMD_SERVER=0
SKIP_BUILD=0
DEFERRED_TIMERS=()

usage() {
  cat <<'EOF'
Usage: ./install.sh [options]

Options:
  --prefix <dir>          Binary directory (default: /usr/local/bin)
  --config-dir <dir>      Configuration directory (default: /etc/restic)
  --template <name>       Starter template: auto, client, windows, proxmox, services, server (default: auto)
  --systemd-client        Install and enable daily client backup timer
  --systemd-server        Install and enable server timers (daily, optional nas, export-metrics, unlock-stale)
  --skip-build            Install prebuilt ./restic-ops instead of building with Go
  -h, --help              Show this help text
EOF
}

require_option_value() {
  local opt="$1"
  local argc="$2"
  local val="${3-}"
  if [[ "${argc}" -lt 2 || -z "${val}" || "${val}" == -* ]]; then
    echo "ERROR: Option ${opt} requires a value." >&2
    usage >&2
    exit 2
  fi
}

validate_path_arg() {
  local opt="$1"
  local val="$2"
  if [[ -z "${val}" ]]; then
    echo "ERROR: Option ${opt} requires a non-empty path." >&2
    exit 2
  fi
  if [[ "${val}" != /* ]]; then
    echo "ERROR: Option ${opt} must start with /." >&2
    exit 2
  fi
  if [[ "${val}" == "/" || "${val}" =~ ^/+$ ]]; then
    echo "ERROR: Option ${opt} must not equal /." >&2
    exit 2
  fi
  if [[ "${val}" == *$'\n'* || "${val}" == *$'\r'* || "${val}" =~ [[:cntrl:][:space:]] ]]; then
    echo "ERROR: Option ${opt} must not contain whitespace or control characters." >&2
    exit 2
  fi
  if [[ "${val}" == *%* || "${val}" == *\"* || "${val}" == *\'* || "${val}" == *\\* ]]; then
    echo "ERROR: Option ${opt} must not contain %, quotes, or backslashes." >&2
    exit 2
  fi
  if [[ "/${val}/" == */../* || "/${val}/" == */./* ]]; then
    echo "ERROR: Option ${opt} must not contain . or .. path segments." >&2
    exit 2
  fi
}

strip_trailing_slash() {
  local p="$1"
  while [[ "${p}" != "/" && "${p}" == */ ]]; do
    p="${p%/}"
  done
  printf '%s' "${p}"
}

reject_symlink() {
  local target="$1"
  if [[ -L "${target}" ]]; then
    echo "ERROR: Path ${target} must not be a symlink." >&2
    exit 1
  fi
}

while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --prefix)
      require_option_value "$1" "$#" "${2-}"
      PREFIX="$2"
      shift 2
      ;;
    --config-dir)
      require_option_value "$1" "$#" "${2-}"
      CONFIG_DIR="$2"
      shift 2
      ;;
    --template)
      require_option_value "$1" "$#" "${2-}"
      TEMPLATE="$2"
      shift 2
      ;;
    --systemd-client)
      SYSTEMD_CLIENT=1
      INSTALL_SYSTEMD="client"
      shift
      ;;
    --systemd-server)
      SYSTEMD_SERVER=1
      INSTALL_SYSTEMD="server"
      shift
      ;;
    --skip-build)
      SKIP_BUILD=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ "${SYSTEMD_CLIENT}" -eq 1 && "${SYSTEMD_SERVER}" -eq 1 ]]; then
  echo "ERROR: Use either --systemd-client or --systemd-server, not both." >&2
  exit 2
fi

case "${TEMPLATE}" in
  auto|client|windows|proxmox|services|server)
    ;;
  *)
    echo "ERROR: Invalid template: ${TEMPLATE}. Use auto, client, windows, proxmox, services, or server." >&2
    exit 2
    ;;
esac

validate_path_arg "--prefix" "${PREFIX}"
validate_path_arg "--config-dir" "${CONFIG_DIR}"
PREFIX="$(strip_trailing_slash "${PREFIX}")"
CONFIG_DIR="$(strip_trailing_slash "${CONFIG_DIR}")"

if [[ "${EUID}" -ne 0 ]]; then
  echo "ERROR: Run this installer as root." >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

STAGING_DIR=""
cleanup_staging() {
  if [[ -n "${STAGING_DIR}" && -d "${STAGING_DIR}" ]]; then
    rm -rf "${STAGING_DIR}"
  fi
}
trap cleanup_staging EXIT

ensure_staging_dir() {
  if [[ -z "${STAGING_DIR}" ]]; then
    STAGING_DIR="$(mktemp -d)"
  fi
}

# Add /usr/local/go/bin when Go is installed outside the root PATH.
if [[ "${SKIP_BUILD}" -eq 0 ]]; then
  if ! command -v go >/dev/null 2>&1 && [[ -x "/usr/local/go/bin/go" ]]; then
    PATH="/usr/local/go/bin:${PATH}"
    export PATH
  fi
  if ! command -v go >/dev/null 2>&1; then
    echo "ERROR: Go compiler is not in PATH. Install Go or pass --skip-build." >&2
    exit 1
  fi
fi

if ! command -v restic >/dev/null 2>&1; then
  echo "WARNING: restic is not in PATH. Install restic before you run backups." >&2
fi

for opt_tool in sqlite3 rclone mc podman qm; do
  if command -v "${opt_tool}" >/dev/null 2>&1; then
    echo "Found optional tool: ${opt_tool} ($(command -v "${opt_tool}"))"
  fi
done

if [[ "${SKIP_BUILD}" -eq 0 ]]; then
  ensure_staging_dir
  BUILD_BIN="${STAGING_DIR}/restic-ops"
  echo "Building static restic-ops binary..."
  (
    cd "${SCRIPT_DIR}"
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "${BUILD_BIN}" ./cmd/restic-ops
  )
else
  BUILD_BIN="${SCRIPT_DIR}/restic-ops"
  if [[ ! -f "${BUILD_BIN}" || ! -x "${BUILD_BIN}" ]]; then
    echo "ERROR: The prebuilt binary does not exist at ${BUILD_BIN}." >&2
    exit 1
  fi
fi

echo "Installing binary to ${PREFIX}/restic-ops..."
reject_symlink "${PREFIX}/restic-ops"
install -d -m 0755 "${PREFIX}"
install -m 0755 "${BUILD_BIN}" "${PREFIX}/restic-ops"
chown 0:0 "${PREFIX}/restic-ops"

echo "Preparing directories (${CONFIG_DIR}, ${CONFIG_DIR}/conf.d, ${CONFIG_DIR}/secrets, ${LOG_DIR}, ${LOCK_DIR})..."
for managed_dir in "${CONFIG_DIR}" "${CONFIG_DIR}/conf.d" "${CONFIG_DIR}/secrets" "${LOG_DIR}" "${LOCK_DIR}"; do
  reject_symlink "${managed_dir}"
done

# Allow standard users to read config.toml and conf.d for `restic-ops inspect`.
# Restrict secrets to root only (0700).
install -d -m 0755 "${CONFIG_DIR}"
install -d -m 0755 "${CONFIG_DIR}/conf.d"
install -d -m 0700 "${CONFIG_DIR}/secrets"
install -d -m 0750 "${LOG_DIR}"
install -d -m 0750 "${LOCK_DIR}"

# Enforce root ownership and permissions on every run so pre-existing paths remain restricted.
chown 0:0 "${CONFIG_DIR}" "${CONFIG_DIR}/conf.d" "${CONFIG_DIR}/secrets" "${LOG_DIR}" "${LOCK_DIR}"
chmod 0755 "${CONFIG_DIR}" "${CONFIG_DIR}/conf.d"
chmod 0700 "${CONFIG_DIR}/secrets"
chmod 0750 "${LOG_DIR}" "${LOCK_DIR}"

CONFIG_FILE="${CONFIG_DIR}/config.toml"
reject_symlink "${CONFIG_FILE}"
if [[ ! -f "${CONFIG_FILE}" ]]; then
  echo "Generating starter configuration at ${CONFIG_FILE} (template=${TEMPLATE})..."
  "${PREFIX}/restic-ops" init-config --detect --template "${TEMPLATE}" --config-dir "${CONFIG_DIR}" --output "${CONFIG_FILE}"
  chown 0:0 "${CONFIG_FILE}"
  chmod 0644 "${CONFIG_FILE}"
else
  echo "Keeping existing configuration at ${CONFIG_FILE}."
fi

# Create empty 0600 secret files when absent and enforce root ownership and mode 0600.
for sec in repo repo_pass access_key secret_key; do
  sec_path="${CONFIG_DIR}/secrets/${sec}"
  reject_symlink "${sec_path}"
  if [[ ! -f "${sec_path}" ]]; then
    install -m 0600 /dev/null "${sec_path}"
    chown 0:0 "${sec_path}"
    echo "Created empty secret file: ${sec_path} (mode 0600)"
  else
    chown 0:0 "${sec_path}"
    chmod 0600 "${sec_path}"
  fi
done

install_tmpfiles_entry() {
  local tmpfiles_dir="/etc/tmpfiles.d"
  local tmpfiles_conf="${tmpfiles_dir}/restic-ops.conf"

  if [[ ! -d "${tmpfiles_dir}" && -z "${INSTALL_SYSTEMD}" ]]; then
    return 0
  fi

  reject_symlink "${tmpfiles_dir}"
  reject_symlink "${tmpfiles_conf}"
  install -d -m 0755 "${tmpfiles_dir}"

  ensure_staging_dir
  local tmp_conf="${STAGING_DIR}/restic-ops.conf"
  printf 'd %s 0750 root root -\n' "${LOCK_DIR}" > "${tmp_conf}"
  install -m 0644 "${tmp_conf}" "${tmpfiles_conf}"
  chown 0:0 "${tmpfiles_conf}"

  if command -v systemd-tmpfiles >/dev/null 2>&1; then
    systemd-tmpfiles --create "${tmpfiles_conf}"
  fi
}

install_tmpfiles_entry

render_systemd_unit() {
  local src="$1"
  local dst="$2"
  local tmp_unit

  reject_symlink "${dst}"
  ensure_staging_dir
  tmp_unit="${STAGING_DIR}/$(basename "${dst}")"
  OLD_BIN="/usr/local/bin/restic-ops" \
  NEW_BIN="${PREFIX}/restic-ops" \
  OLD_CFG="/etc/restic/config.toml" \
  NEW_CFG="${CONFIG_FILE}" \
  awk '
    BEGIN {
      old_prefix = "ExecStart=" ENVIRON["OLD_BIN"] " --config " ENVIRON["OLD_CFG"]
      new_prefix = "ExecStart=" ENVIRON["NEW_BIN"] " --config " ENVIRON["NEW_CFG"]
      old_len = length(old_prefix)
    }
    {
      if (substr($0, 1, old_len) == old_prefix) {
        rest = substr($0, old_len + 1)
        if (rest == "" || substr(rest, 1, 1) == " ") {
          print new_prefix rest
          next
        }
      }
      print $0
    }
  ' "${src}" > "${tmp_unit}"
  install -m 0644 "${tmp_unit}" "${dst}"
  chown 0:0 "${dst}"
}

install_systemd_units() {
  local mode="$1"
  local unit_dir="/etc/systemd/system"
  local src_dir="${SCRIPT_DIR}/examples/systemd"

  if ! command -v systemctl >/dev/null 2>&1; then
    echo "ERROR: PATH does not contain systemctl. Install cron or anacron jobs manually." >&2
    exit 1
  fi

  local units=()
  local timers=()
  if [[ "${mode}" == "client" ]]; then
    units=(restic-ops-backup.service restic-ops-backup.timer)
    timers=(restic-ops-backup.timer)
  elif [[ "${mode}" == "server" ]]; then
    units=(
      restic-ops-backup@.service
      restic-ops-daily.service
      restic-ops-daily.timer
      restic-ops-export-metrics.service
      restic-ops-export-metrics.timer
      restic-ops-unlock-stale.service
      restic-ops-unlock-stale.timer
    )
    timers=(
      restic-ops-daily.timer
      restic-ops-export-metrics.timer
      restic-ops-unlock-stale.timer
    )
    local inspect_err=""
    if inspect_err="$("${PREFIX}/restic-ops" --config "${CONFIG_FILE}" inspect --profile nas 2>&1 >/dev/null)"; then
      units+=(restic-ops-backup-nas.timer)
      timers+=(restic-ops-backup-nas.timer)
    elif [[ "${inspect_err}" == *"unknown backup profile"* ]]; then
      echo "Skipping restic-ops-backup-nas.timer because config.toml does not define profile \"nas\"."
    else
      echo "ERROR: restic-ops inspect failed for profile \"nas\": ${inspect_err}" >&2
      exit 1
    fi
  fi

  local u
  for u in "${units[@]}"; do
    render_systemd_unit "${src_dir}/${u}" "${unit_dir}/${u}"
  done

  systemctl daemon-reload

  local t
  local validate_out=""
  if validate_out="$("${PREFIX}/restic-ops" --config "${CONFIG_FILE}" validate 2>&1)"; then
    for t in "${timers[@]}"; do
      systemctl enable --now "${t}"
    done
    echo "Enabled and started systemd timers: ${timers[*]}"
  else
    for t in "${timers[@]}"; do
      systemctl enable "${t}"
    done
    DEFERRED_TIMERS=("${timers[@]}")
    echo "Enabled systemd timers without starting them because validation failed: ${timers[*]}"
    if [[ -n "${validate_out}" ]]; then
      echo "Validation output:"
      printf '%s\n' "${validate_out}"
    fi
  fi
}

if [[ -n "${INSTALL_SYSTEMD}" ]]; then
  install_systemd_units "${INSTALL_SYSTEMD}"
fi

cat <<EOF

Installation complete.
Next steps:
  1. Populate secret files in ${CONFIG_DIR}/secrets/ (repo, repo_pass, access_key, secret_key).
  2. Review ${CONFIG_FILE}. Edit targets, excludes, hooks, telemetry, and auto_update.
  3. Validate the configuration:
     "${PREFIX}/restic-ops" --config "${CONFIG_FILE}" validate
EOF

if [[ "${#DEFERRED_TIMERS[@]}" -gt 0 ]]; then
  cat <<EOF
  4. Start the enabled systemd timers after validation succeeds:
     systemctl start ${DEFERRED_TIMERS[*]}
EOF
fi
