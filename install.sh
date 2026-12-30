#!/usr/bin/env bash
set -euo pipefail

# Install restic-ops on Linux hosts.
# This script checks prerequisites, builds a static binary, and creates restricted directories.
# It generates a starter configuration when absent and installs optional systemd timers.

PREFIX="/usr/local/bin"
CONFIG_DIR="/etc/restic"
CONFIG_FILE="${CONFIG_DIR}/config.toml"
BASH_COMPLETION_DIR="/usr/share/bash-completion/completions"
LOG_DIR="/var/log/restic"
LOCK_DIR="/run/lock/restic-ops"
TEMPLATE="auto"
INSTALL_SYSTEMD=""
SYSTEMD_CLIENT=0
SYSTEMD_SERVER=0
SYSTEMD_NONE=0
SYSTEMD_FROM_SELF_UPDATE=0
SKIP_BUILD=0
NO_SELF_UPDATE=0
VERSION=""
PREFIX_SET=0
CONFIG_DIR_SET=0
BASH_COMPLETION_DIR_SET=0
TEMPLATE_SET=0
VERSION_SET=0
DEFERRED_TIMERS=()
STAGING_DIR=""
INFLIGHT_TMP_FILE=""
SCRIPT_DIR="$(CDPATH="" cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"

usage() {
  cat <<'EOF'
Usage: ./install.sh (--systemd-client | --systemd-server | --no-systemd) [options]

Required (choose one unless configured in self-update.toml):
  --systemd-client             Install and enable daily client backup timer
  --systemd-server             Install and enable server timers (daily, optional nas, export-metrics, unlock-stale)
  --no-systemd                 Skip systemd timer installation

Options:
  --prefix <dir>               Binary directory (default: /usr/local/bin)
  --config-dir <dir>           Configuration directory (default: /etc/restic)
  --bash-completion-dir <dir>  Bash completion directory (default: /usr/share/bash-completion/completions)
  --template <name>            Starter template: auto, client, proxmox, services, server (default: auto)
  --version <string>           Build version override (default: commit UTC YYYY.MM.DD_HHMM-<commit> in Git, or UTC YYYY.MM.DD_HHMM)
  --skip-build                 Install prebuilt ./restic-ops instead of building with Go
  --no-self-update             Disable restic-ops self-update metadata even inside a jj or git repository
  -h, --help                   Show this help text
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
  if [[ "${val}" == *%* || "${val}" == *'$'* || "${val}" == *\"* || "${val}" == *\'* || "${val}" == *\\* ]]; then
    echo "ERROR: Option ${opt} must not contain %, $, quotes, or backslashes." >&2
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

validate_version_arg() {
  local val="$1"
  if [[ -z "${val}" || ! "${val}" =~ ^[A-Za-z0-9._+-]+$ ]]; then
    echo "ERROR: Option --version must match ^[A-Za-z0-9._+-]+$." >&2
    exit 2
  fi
}

resolve_build_version() {
  local explicit="${1-}"
  local repo_dir="${2:-${SCRIPT_DIR}}"
  local stamp="${3-}"
  if [[ -n "${explicit}" ]]; then
    printf '%s' "${explicit}"
    return 0
  fi
  if command -v git >/dev/null 2>&1; then
    local line=""
    line="$(TZ=UTC0 git -C "${repo_dir}" log -1 --format='%cd %H' --date='format-local:%Y.%m.%d_%H%M' 2>/dev/null || true)"
    if [[ "${line}" =~ ^([0-9]{4}\.[0-9]{2}\.[0-9]{2}_[0-9]{4})[[:space:]]+([0-9a-fA-F]{7,})$ ]]; then
      local ts="${BASH_REMATCH[1]}"
      local commit="${BASH_REMATCH[2]:0:7}"
      commit="$(printf '%s' "${commit}" | tr '[:upper:]' '[:lower:]')"
      printf '%s-%s' "${ts}" "${commit}"
      return 0
    fi
  fi
  if [[ -z "${stamp}" ]]; then
    stamp="$(date -u +%Y.%m.%d_%H%M)"
  fi
  printf '%s' "${stamp}"
}

reject_symlink_ancestors() {
  local path
  path="$(strip_trailing_slash "$1")"
  if [[ -z "${path}" || "${path}" != /* ]]; then
    echo "ERROR: Path ${path} must start with /." >&2
    exit 1
  fi

  local parent="${path%/*}"
  if [[ -z "${parent}" ]]; then
    return 0
  fi

  local cur=""
  local seg
  # Scope IFS to this function so read splits the path on "/" without changing caller state.
  # nosemgrep: bash.lang.security.ifs-tampering.ifs-tampering
  local IFS="/"
  local -a parts=()
  read -r -a parts <<< "${parent#/}"
  if [[ "${#parts[@]}" -eq 0 ]]; then
    return 0
  fi

  for seg in "${parts[@]}"; do
    if [[ -z "${seg}" ]]; then
      continue
    fi
    cur="${cur}/${seg}"
    if [[ -L "${cur}" ]]; then
      echo "ERROR: Ancestor path ${cur} must not be a symlink." >&2
      exit 1
    fi
    if [[ -e "${cur}" && ! -d "${cur}" ]]; then
      echo "ERROR: Ancestor path ${cur} must be a directory." >&2
      exit 1
    fi
    if [[ ! -e "${cur}" ]]; then
      break
    fi
  done
}

reject_unsafe_file_dest() {
  local target
  target="$(strip_trailing_slash "$1")"
  reject_symlink_ancestors "${target}"
  if [[ -L "${target}" ]]; then
    echo "ERROR: Path ${target} must not be a symlink." >&2
    exit 1
  fi
  if [[ -d "${target}" ]]; then
    echo "ERROR: Path ${target} must not be a directory." >&2
    exit 1
  fi
  if [[ -e "${target}" && ! -f "${target}" ]]; then
    echo "ERROR: Path ${target} must be a regular file." >&2
    exit 1
  fi
}

reject_unsafe_dir_dest() {
  local target
  target="$(strip_trailing_slash "$1")"
  reject_symlink_ancestors "${target}"
  if [[ -L "${target}" ]]; then
    echo "ERROR: Path ${target} must not be a symlink." >&2
    exit 1
  fi
  if [[ -e "${target}" && ! -d "${target}" ]]; then
    echo "ERROR: Path ${target} must be a directory." >&2
    exit 1
  fi
}

cleanup_staging() {
  if [[ -n "${INFLIGHT_TMP_FILE}" ]]; then
    rm -f -- "${INFLIGHT_TMP_FILE}"
    INFLIGHT_TMP_FILE=""
  fi
  if [[ -n "${STAGING_DIR}" && -d "${STAGING_DIR}" ]]; then
    rm -rf -- "${STAGING_DIR}"
    STAGING_DIR=""
  fi
}

setup_traps() {
  trap cleanup_staging EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
}

ensure_staging_dir() {
  if [[ -z "${STAGING_DIR}" ]]; then
    STAGING_DIR="$(mktemp -d)"
  fi
}

check_go_version() {
  local gomod="${1:-${SCRIPT_DIR}/go.mod}"
  local have_raw="${2-}"

  if [[ ! -f "${gomod}" ]]; then
    echo "ERROR: Cannot read Go version directive from ${gomod}." >&2
    exit 1
  fi

  local want_maj=""
  local want_min=""
  local want_pat="0"
  local line
  while IFS= read -r line || [[ -n "${line}" ]]; do
    line="${line%$'\r'}"
    if [[ "${line}" =~ ^go[[:space:]]+([0-9]+)\.([0-9]+)(\.([0-9]+))?([[:space:]]|$) ]]; then
      want_maj="${BASH_REMATCH[1]}"
      want_min="${BASH_REMATCH[2]}"
      want_pat="${BASH_REMATCH[4]:-0}"
      break
    fi
  done < "${gomod}"

  if [[ -z "${want_maj}" ]]; then
    echo "ERROR: Cannot read Go version directive from ${gomod}." >&2
    exit 1
  fi

  local want_str="${want_maj}.${want_min}.${want_pat}"

  if [[ -z "${have_raw}" ]]; then
    if ! have_raw="$(go env GOVERSION 2>/dev/null)"; then
      echo "ERROR: Cannot read installed Go version from go env GOVERSION." >&2
      exit 1
    fi
  fi
  have_raw="${have_raw%$'\r'}"

  if [[ ! "${have_raw}" =~ ^go([0-9]+)\.([0-9]+)(\.([0-9]+))?([^[:space:]]*) ]]; then
    echo "ERROR: Cannot parse installed Go version: ${have_raw}." >&2
    exit 1
  fi

  local have_maj="${BASH_REMATCH[1]}"
  local have_min="${BASH_REMATCH[2]}"
  local have_pat="${BASH_REMATCH[4]:-0}"
  local have_suffix="${BASH_REMATCH[5]:-}"
  local have_prerelease=0
  if [[ "${have_suffix}" =~ ^(alpha|beta|rc) ]]; then
    have_prerelease=1
  fi

  local ok=0
  if (( 10#${have_maj} > 10#${want_maj} )); then
    ok=1
  elif (( 10#${have_maj} == 10#${want_maj} )); then
    if (( 10#${have_min} > 10#${want_min} )); then
      ok=1
    elif (( 10#${have_min} == 10#${want_min} )); then
      if (( 10#${have_pat} > 10#${want_pat} )); then
        ok=1
      elif (( 10#${have_pat} == 10#${want_pat} && have_prerelease == 0 )); then
        ok=1
      fi
    fi
  fi

  if [[ "${ok}" -ne 1 ]]; then
    echo "ERROR: Installed Go ${have_raw} does not meet Go ${want_str} in ${gomod}." >&2
    exit 1
  fi
}

atomic_install_file() {
  local src="$1"
  local dst
  dst="$(strip_trailing_slash "$2")"
  local mode="$3"
  local tmp=""

  reject_unsafe_file_dest "${dst}"

  tmp="$(mktemp "${dst}.tmp.XXXXXX")"
  INFLIGHT_TMP_FILE="${tmp}"

  if ! cp -- "${src}" "${tmp}"; then
    rm -f -- "${tmp}"
    INFLIGHT_TMP_FILE=""
    return 1
  fi
  if [[ "$(id -u)" -eq 0 ]]; then
    if ! chown 0:0 -- "${tmp}"; then
      rm -f -- "${tmp}"
      INFLIGHT_TMP_FILE=""
      return 1
    fi
  fi
  if ! chmod "${mode}" -- "${tmp}"; then
    rm -f -- "${tmp}"
    INFLIGHT_TMP_FILE=""
    return 1
  fi
  if ! mv -fT -- "${tmp}" "${dst}"; then
    rm -f -- "${tmp}"
    INFLIGHT_TMP_FILE=""
    return 1
  fi
  INFLIGHT_TMP_FILE=""
}

ensure_secret_file() {
  local sec_path
  sec_path="$(strip_trailing_slash "$1")"
  reject_unsafe_file_dest "${sec_path}"

  if [[ -f "${sec_path}" ]]; then
    if [[ "$(id -u)" -eq 0 ]]; then
      chown 0:0 -- "${sec_path}"
    fi
    chmod 0600 -- "${sec_path}"
    return 0
  fi

  local tmp=""
  tmp="$(mktemp "${sec_path}.tmp.XXXXXX")"
  INFLIGHT_TMP_FILE="${tmp}"

  if [[ "$(id -u)" -eq 0 ]]; then
    if ! chown 0:0 -- "${tmp}"; then
      rm -f -- "${tmp}"
      INFLIGHT_TMP_FILE=""
      return 1
    fi
  fi
  if ! chmod 0600 -- "${tmp}"; then
    rm -f -- "${tmp}"
    INFLIGHT_TMP_FILE=""
    return 1
  fi

  # Link atomically so concurrent creation never overwrites an existing secret.
  if ln -- "${tmp}" "${sec_path}" 2>/dev/null; then
    rm -f -- "${tmp}"
    INFLIGHT_TMP_FILE=""
    echo "Created empty secret file: ${sec_path} (mode 0600)."
    return 0
  fi

  if [[ ! -e "${sec_path}" && ! -L "${sec_path}" ]]; then
    if mv -nT -- "${tmp}" "${sec_path}" && [[ ! -e "${tmp}" ]]; then
      INFLIGHT_TMP_FILE=""
      echo "Created empty secret file: ${sec_path} (mode 0600)."
      return 0
    fi
  fi

  rm -f -- "${tmp}"
  INFLIGHT_TMP_FILE=""
  reject_unsafe_file_dest "${sec_path}"
  if [[ -f "${sec_path}" ]]; then
    if [[ "$(id -u)" -eq 0 ]]; then
      chown 0:0 -- "${sec_path}"
    fi
    chmod 0600 -- "${sec_path}"
    return 0
  fi
  echo "ERROR: Cannot create secret file ${sec_path}." >&2
  return 1
}

install_tmpfiles_entry() {
  local tmpfiles_dir="/etc/tmpfiles.d"
  local tmpfiles_conf="${tmpfiles_dir}/restic-ops.conf"

  if [[ ! -d "${tmpfiles_dir}" && ! -L "${tmpfiles_dir}" && ( -z "${INSTALL_SYSTEMD}" || "${INSTALL_SYSTEMD}" == "none" ) ]]; then
    return 0
  fi

  reject_unsafe_dir_dest "${tmpfiles_dir}"
  reject_unsafe_file_dest "${tmpfiles_conf}"
  install -d -m 0755 "${tmpfiles_dir}"

  ensure_staging_dir
  local tmp_conf="${STAGING_DIR}/restic-ops.conf"
  printf 'd %s 0750 root root -\n' "${LOCK_DIR}" > "${tmp_conf}"
  atomic_install_file "${tmp_conf}" "${tmpfiles_conf}" 0644

  if command -v systemd-tmpfiles >/dev/null 2>&1; then
    systemd-tmpfiles --create "${tmpfiles_conf}"
  fi
}

install_bash_completion() {
  local bin_path="${1:-${PREFIX}/restic-ops}"
  local comp_dir="${BASH_COMPLETION_DIR}"
  local comp_file="${comp_dir}/restic-ops"

  reject_unsafe_dir_dest "${comp_dir}"
  reject_unsafe_file_dest "${comp_file}"
  install -d -m 0755 "${comp_dir}"

  ensure_staging_dir
  local tmp_comp="${STAGING_DIR}/restic-ops.bash"
  "${bin_path}" completion bash > "${tmp_comp}"
  atomic_install_file "${tmp_comp}" "${comp_file}" 0644
}

detect_vcs_repo() {
  local repo_dir="${1:-${SCRIPT_DIR}}"
  local cur="${repo_dir}"
  while true; do
    if [[ -d "${cur}/.jj" ]]; then
      printf 'jj'
      return 0
    fi
    if [[ "${cur}" == "/" || -z "${cur}" ]]; then
      break
    fi
    cur="${cur%/*}"
    [[ -z "${cur}" ]] && cur="/"
  done
  if command -v jj >/dev/null 2>&1 && jj --repository "${repo_dir}" root >/dev/null 2>&1; then
    printf 'jj'
    return 0
  fi

  cur="${repo_dir}"
  while true; do
    if [[ -e "${cur}/.git" ]]; then
      printf 'git'
      return 0
    fi
    if [[ "${cur}" == "/" || -z "${cur}" ]]; then
      break
    fi
    cur="${cur%/*}"
    [[ -z "${cur}" ]] && cur="/"
  done
  if command -v git >/dev/null 2>&1 && git -c "safe.directory=${repo_dir}" -C "${repo_dir}" rev-parse --show-toplevel >/dev/null 2>&1; then
    printf 'git'
    return 0
  fi
  return 1
}

toml_escape_basic() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  printf '%s' "${s}"
}

read_saved_systemd_mode() {
  local meta_file="${1:-${CONFIG_DIR}/self-update.toml}"

  if [[ ! -e "${meta_file}" && ! -L "${meta_file}" ]]; then
    return 1
  fi
  reject_unsafe_file_dest "${meta_file}"
  if [[ ! -r "${meta_file}" ]]; then
    return 1
  fi

  local line=""
  local val=""
  local found=0
  while IFS= read -r line || [[ -n "${line}" ]]; do
    line="${line%$'\r'}"
    if [[ "${line}" =~ ^[[:space:]]*systemd[[:space:]]*=[[:space:]]*\"([^\"]*)\"([[:space:]]*(#.*)?)?$ ]]; then
      val="${BASH_REMATCH[1]}"
      found=1
    elif [[ "${line}" =~ ^[[:space:]]*systemd[[:space:]]*=[[:space:]]*\'([^\']*)\'([[:space:]]*(#.*)?)?$ ]]; then
      val="${BASH_REMATCH[1]}"
      found=1
    fi
  done < "${meta_file}"

  if [[ "${found}" -ne 1 ]]; then
    return 1
  fi

  case "${val}" in
    client|server|none)
      printf '%s' "${val}"
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

install_self_update_metadata() {
  local repo_dir="${1:-${SCRIPT_DIR}}"
  local meta_file="${CONFIG_DIR}/self-update.toml"

  if [[ "${NO_SELF_UPDATE}" -eq 1 ]]; then
    if [[ -e "${meta_file}" || -L "${meta_file}" ]]; then
      reject_unsafe_file_dest "${meta_file}"
      rm -f -- "${meta_file}"
    fi
    echo "Disabled restic-ops self-update (--no-self-update)."
    return 0
  fi

  local vcs=""
  vcs="$(detect_vcs_repo "${repo_dir}" || true)"
  if [[ -z "${vcs}" ]]; then
    echo "Skipping restic-ops self-update: no jj or git repository found at ${repo_dir}."
    return 0
  fi

  reject_unsafe_file_dest "${meta_file}"
  ensure_staging_dir
  local tmp_meta="${STAGING_DIR}/self-update.toml"
  {
    printf '# Managed by install.sh for restic-ops update.\n'
    printf 'repo_dir = "%s"\n' "$(toml_escape_basic "${repo_dir}")"
    printf 'prefix = "%s"\n' "$(toml_escape_basic "${PREFIX}")"
    printf 'config_dir = "%s"\n' "$(toml_escape_basic "${CONFIG_DIR}")"
    printf 'bash_completion_dir = "%s"\n' "$(toml_escape_basic "${BASH_COMPLETION_DIR}")"
    printf 'template = "%s"\n' "$(toml_escape_basic "${TEMPLATE}")"
    printf 'systemd = "%s"\n' "$(toml_escape_basic "${INSTALL_SYSTEMD}")"
  } > "${tmp_meta}"
  atomic_install_file "${tmp_meta}" "${meta_file}" 0644
  echo "Configured restic-ops self-update (${vcs} repo at ${repo_dir}) at ${meta_file}."
}

render_systemd_unit() {
  local src="$1"
  local dst="$2"
  local tmp_unit

  reject_unsafe_file_dest "${dst}"
  ensure_staging_dir
  tmp_unit="${STAGING_DIR}/$(basename -- "${dst}")"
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
  atomic_install_file "${tmp_unit}" "${dst}" 0644
}

unit_in_list() {
  local needle="$1"
  shift
  local item
  for item in "$@"; do
    if [[ "${item}" == "${needle}" ]]; then
      return 0
    fi
  done
  return 1
}

install_systemd_units() {
  local mode="$1"
  local unit_dir="${2:-/etc/systemd/system}"
  local src_dir="${SCRIPT_DIR}/examples/systemd"
  local all_managed_units=(
    restic-ops-backup.service
    restic-ops-backup.timer
    restic-ops-backup@.service
    restic-ops-backup-nas.timer
    restic-ops-daily.service
    restic-ops-daily.timer
    restic-ops-export-metrics.service
    restic-ops-export-metrics.timer
    restic-ops-unlock-stale.service
    restic-ops-unlock-stale.timer
  )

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
      echo "ERROR: restic-ops inspect failed for profile \"nas\": ${inspect_err}." >&2
      exit 1
    fi
  elif [[ "${mode}" != "none" ]]; then
    echo "ERROR: Unsupported systemd mode: ${mode}." >&2
    exit 1
  fi

  local has_systemctl=0
  if command -v systemctl >/dev/null 2>&1; then
    has_systemctl=1
  fi

  if [[ "${mode}" == "none" ]]; then
    if [[ ! -e "${unit_dir}" && ! -L "${unit_dir}" ]]; then
      return 0
    fi
    local has_existing=0
    local u
    for u in "${all_managed_units[@]}"; do
      if [[ -e "${unit_dir}/${u}" || -L "${unit_dir}/${u}" ]]; then
        has_existing=1
        break
      fi
    done
    if [[ "${has_existing}" -eq 0 ]]; then
      return 0
    fi
  elif [[ "${has_systemctl}" -ne 1 ]]; then
    echo "ERROR: PATH does not contain systemctl. Install cron or anacron jobs manually." >&2
    exit 1
  fi

  reject_unsafe_dir_dest "${unit_dir}"

  local u
  for u in "${units[@]+"${units[@]}"}"; do
    render_systemd_unit "${src_dir}/${u}" "${unit_dir}/${u}"
  done

  local removed_units=()
  for u in "${all_managed_units[@]}"; do
    if unit_in_list "${u}" "${units[@]+"${units[@]}"}"; then
      continue
    fi
    local obsolete_path="${unit_dir}/${u}"
    if [[ ! -e "${obsolete_path}" && ! -L "${obsolete_path}" ]]; then
      continue
    fi
    reject_unsafe_file_dest "${obsolete_path}"
    if [[ "${u}" == *.timer && "${has_systemctl}" -eq 1 ]]; then
      systemctl disable --now "${u}" >/dev/null 2>&1 || systemctl disable "${u}" >/dev/null 2>&1 || true
    fi
    rm -f -- "${obsolete_path}"
    removed_units+=("${u}")
  done

  if [[ "${#removed_units[@]}" -gt 0 ]]; then
    echo "Removed obsolete systemd units: ${removed_units[*]}."
  fi

  if [[ "${has_systemctl}" -eq 1 && ( "${#units[@]}" -gt 0 || "${#removed_units[@]}" -gt 0 ) ]]; then
    systemctl daemon-reload
  fi

  if [[ "${#timers[@]}" -eq 0 ]]; then
    return 0
  fi

  local t
  local validate_out=""
  if validate_out="$("${PREFIX}/restic-ops" --config "${CONFIG_FILE}" validate 2>&1)"; then
    for t in "${timers[@]}"; do
      systemctl enable --now "${t}"
    done
    echo "Enabled and started systemd timers: ${timers[*]}."
  else
    for t in "${timers[@]}"; do
      systemctl enable "${t}"
    done
    DEFERRED_TIMERS=("${timers[@]}")
    echo "Enabled systemd timers without starting them because validation failed: ${timers[*]}."
    if [[ -n "${validate_out}" ]]; then
      echo "Validation output:"
      printf '%s\n' "${validate_out}"
    fi
  fi
}

parse_args() {
  PREFIX="/usr/local/bin"
  CONFIG_DIR="/etc/restic"
  BASH_COMPLETION_DIR="/usr/share/bash-completion/completions"
  TEMPLATE="auto"
  INSTALL_SYSTEMD=""
  SYSTEMD_CLIENT=0
  SYSTEMD_SERVER=0
  SYSTEMD_NONE=0
  SYSTEMD_FROM_SELF_UPDATE=0
  SKIP_BUILD=0
  NO_SELF_UPDATE=0
  VERSION=""
  PREFIX_SET=0
  CONFIG_DIR_SET=0
  BASH_COMPLETION_DIR_SET=0
  TEMPLATE_SET=0
  VERSION_SET=0
  DEFERRED_TIMERS=()

  while [[ "$#" -gt 0 ]]; do
    case "$1" in
      --prefix)
        if [[ "${PREFIX_SET}" -ne 0 ]]; then
          echo "ERROR: Pass --prefix only once." >&2
          usage >&2
          exit 2
        fi
        require_option_value "$1" "$#" "${2-}"
        PREFIX="$2"
        PREFIX_SET=1
        shift 2
        ;;
      --config-dir)
        if [[ "${CONFIG_DIR_SET}" -ne 0 ]]; then
          echo "ERROR: Pass --config-dir only once." >&2
          usage >&2
          exit 2
        fi
        require_option_value "$1" "$#" "${2-}"
        CONFIG_DIR="$2"
        CONFIG_DIR_SET=1
        shift 2
        ;;
      --bash-completion-dir)
        if [[ "${BASH_COMPLETION_DIR_SET}" -ne 0 ]]; then
          echo "ERROR: Pass --bash-completion-dir only once." >&2
          usage >&2
          exit 2
        fi
        require_option_value "$1" "$#" "${2-}"
        BASH_COMPLETION_DIR="$2"
        BASH_COMPLETION_DIR_SET=1
        shift 2
        ;;
      --template)
        if [[ "${TEMPLATE_SET}" -ne 0 ]]; then
          echo "ERROR: Pass --template only once." >&2
          usage >&2
          exit 2
        fi
        require_option_value "$1" "$#" "${2-}"
        TEMPLATE="$2"
        TEMPLATE_SET=1
        shift 2
        ;;
      --version)
        if [[ "${VERSION_SET}" -ne 0 ]]; then
          echo "ERROR: Pass --version only once." >&2
          usage >&2
          exit 2
        fi
        require_option_value "$1" "$#" "${2-}"
        VERSION="$2"
        VERSION_SET=1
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
      --no-systemd)
        SYSTEMD_NONE=1
        INSTALL_SYSTEMD="none"
        shift
        ;;
      --skip-build)
        SKIP_BUILD=1
        shift
        ;;
      --no-self-update)
        NO_SELF_UPDATE=1
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        echo "ERROR: Unknown option: $1." >&2
        usage >&2
        exit 2
        ;;
    esac
  done

  case "${TEMPLATE}" in
    auto|client|proxmox|services|server)
      ;;
    *)
      echo "ERROR: Invalid template ${TEMPLATE}. Use auto, client, proxmox, services, or server." >&2
      exit 2
      ;;
  esac

  validate_path_arg "--prefix" "${PREFIX}"
  validate_path_arg "--config-dir" "${CONFIG_DIR}"
  validate_path_arg "--bash-completion-dir" "${BASH_COMPLETION_DIR}"
  if [[ "${VERSION_SET}" -ne 0 ]]; then
    validate_version_arg "${VERSION}"
  fi
  PREFIX="$(strip_trailing_slash "${PREFIX}")"
  CONFIG_DIR="$(strip_trailing_slash "${CONFIG_DIR}")"
  BASH_COMPLETION_DIR="$(strip_trailing_slash "${BASH_COMPLETION_DIR}")"
  CONFIG_FILE="${CONFIG_DIR}/config.toml"

  local systemd_choice_count=$((SYSTEMD_CLIENT + SYSTEMD_SERVER + SYSTEMD_NONE))
  if [[ "${systemd_choice_count}" -gt 1 ]]; then
    echo "ERROR: Pass only one of --systemd-client, --systemd-server, or --no-systemd." >&2
    exit 2
  fi
  if [[ "${systemd_choice_count}" -eq 0 ]]; then
    local meta_file="${CONFIG_DIR}/self-update.toml"
    if [[ -e "${meta_file}" || -L "${meta_file}" ]]; then
      reject_unsafe_file_dest "${meta_file}"
    fi
    local saved_systemd=""
    if saved_systemd="$(read_saved_systemd_mode "${meta_file}")"; then
      INSTALL_SYSTEMD="${saved_systemd}"
      SYSTEMD_FROM_SELF_UPDATE=1
      case "${saved_systemd}" in
        client) SYSTEMD_CLIENT=1 ;;
        server) SYSTEMD_SERVER=1 ;;
        none) SYSTEMD_NONE=1 ;;
      esac
    else
      echo "ERROR: Pass one of --systemd-client, --systemd-server, or --no-systemd." >&2
      usage >&2
      exit 2
    fi
  fi
}

main() {
  parse_args "$@"

  if [[ "${EUID}" -ne 0 ]]; then
    echo "ERROR: Run this installer as root." >&2
    exit 1
  fi

  if [[ "${SYSTEMD_FROM_SELF_UPDATE}" -eq 1 ]]; then
    echo "Using saved systemd mode from ${CONFIG_DIR}/self-update.toml (${INSTALL_SYSTEMD})."
  fi

  setup_traps

  reject_unsafe_dir_dest "${PREFIX}"
  reject_unsafe_file_dest "${PREFIX}/restic-ops"

  # Add /usr/local/go/bin when root PATH omits Go.
  if [[ "${SKIP_BUILD}" -eq 0 ]]; then
    if ! command -v go >/dev/null 2>&1 && [[ -x "/usr/local/go/bin/go" ]]; then
      PATH="/usr/local/go/bin:${PATH}"
      export PATH
    fi
    if ! command -v go >/dev/null 2>&1; then
      echo "ERROR: PATH does not contain go. Install Go or pass --skip-build." >&2
      exit 1
    fi
    check_go_version "${SCRIPT_DIR}/go.mod"
  fi

  if ! command -v restic >/dev/null 2>&1; then
    echo "WARNING: PATH does not contain restic. Install restic before you run backups." >&2
  fi

  local opt_tool
  for opt_tool in sqlite3 rclone mc podman qm; do
    if command -v "${opt_tool}" >/dev/null 2>&1; then
      echo "Found optional tool: ${opt_tool} ($(command -v "${opt_tool}"))"
    fi
  done

  local build_bin
  if [[ "${SKIP_BUILD}" -eq 0 ]]; then
    ensure_staging_dir
    build_bin="${STAGING_DIR}/restic-ops"
    local build_version
    build_version="$(resolve_build_version "${VERSION}" "${SCRIPT_DIR}")"
    echo "Building static restic-ops binary (${build_version})..."
    (
      cd -- "${SCRIPT_DIR}"
      CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${build_version}" -o "${build_bin}" ./cmd/restic-ops
    )
  else
    build_bin="${SCRIPT_DIR}/restic-ops"
    if [[ ! -f "${build_bin}" || ! -x "${build_bin}" ]]; then
      echo "ERROR: The prebuilt binary does not exist at ${build_bin}." >&2
      exit 1
    fi
  fi

  echo "Installing binary to ${PREFIX}/restic-ops..."
  reject_unsafe_dir_dest "${PREFIX}"
  reject_unsafe_file_dest "${PREFIX}/restic-ops"
  install -d -m 0755 "${PREFIX}"
  atomic_install_file "${build_bin}" "${PREFIX}/restic-ops" 0755

  echo "Installing bash completion to ${BASH_COMPLETION_DIR}/restic-ops..."
  install_bash_completion "${PREFIX}/restic-ops"

  echo "Preparing directories (${CONFIG_DIR}, ${CONFIG_DIR}/conf.d, ${CONFIG_DIR}/secrets, ${LOG_DIR}, ${LOCK_DIR})..."
  local managed_dir
  for managed_dir in "${CONFIG_DIR}" "${CONFIG_DIR}/conf.d" "${CONFIG_DIR}/secrets" "${LOG_DIR}" "${LOCK_DIR}"; do
    reject_unsafe_dir_dest "${managed_dir}"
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

  reject_unsafe_file_dest "${CONFIG_FILE}"
  if [[ ! -f "${CONFIG_FILE}" ]]; then
    echo "Generating starter configuration at ${CONFIG_FILE} (template=${TEMPLATE})..."
    "${PREFIX}/restic-ops" init-config --detect --template "${TEMPLATE}" --config-dir "${CONFIG_DIR}" --output "${CONFIG_FILE}"
  else
    echo "Keeping existing configuration at ${CONFIG_FILE}."
  fi
  chown 0:0 "${CONFIG_FILE}"
  chmod 0644 "${CONFIG_FILE}"

  # Create empty 0600 secret files when absent and enforce root ownership and mode 0600.
  local sec
  local sec_path
  for sec in repo repo_pass access_key secret_key; do
    sec_path="${CONFIG_DIR}/secrets/${sec}"
    ensure_secret_file "${sec_path}"
  done

  install_tmpfiles_entry
  install_self_update_metadata "${SCRIPT_DIR}"

  install_systemd_units "${INSTALL_SYSTEMD}"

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
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
