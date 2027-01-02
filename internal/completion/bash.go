// Package completion generates shell completion scripts for restic-ops.
package completion

import (
	"sort"
	"strings"
)

// Bash returns a self-contained Bash completion script for restic-ops.
// It includes all subcommands, flags, static values, and dynamic lookups
// backed by `restic-ops __complete`.
func Bash(templateNames []string) string {
	templates := buildTemplateList(templateNames)
	return strings.ReplaceAll(bashScriptTemplate, "__INIT_CONFIG_TEMPLATES__", templates)
}

func buildTemplateList(templateNames []string) string {
	seen := map[string]struct{}{"auto": {}}
	out := []string{"auto"}
	sorted := append([]string(nil), templateNames...)
	sort.Strings(sorted)
	for _, raw := range sorted {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return strings.Join(out, " ")
}

const bashScriptTemplate = `# bash completion for restic-ops -*- shell-script -*-

_restic_ops_set_wordlist() {
  local prefix="$1"
  local val="$2"
  local words="$3"
  local item
  local -a matches=()
  mapfile -t matches < <(compgen -W "${words}" -- "${val}")
  COMPREPLY=()
  for item in "${matches[@]}"; do
    COMPREPLY+=("${prefix}${item}")
  done
}

_restic_ops_set_lines() {
  local prefix="$1"
  local val="$2"
  local lines="$3"
  local line
  [[ -z "${lines}" ]] && return 0
  COMPREPLY=()
  while IFS= read -r line; do
    [[ -z "${line}" ]] && continue
    if [[ "${line}" == "${val}"* ]]; then
      COMPREPLY+=("${prefix}${line}")
    fi
  done <<< "${lines}"
}

_restic_ops_set_files() {
  local prefix="$1"
  local val="$2"
  local item
  local -a matches=()
  mapfile -t matches < <(compgen -f -- "${val}")
  COMPREPLY=()
  for item in "${matches[@]}"; do
    COMPREPLY+=("${prefix}${item}")
  done
  if [[ -z "${prefix}" ]]; then
    compopt -o filenames 2>/dev/null || true
  fi
}

_restic_ops_set_dirs() {
  local prefix="$1"
  local val="$2"
  local item
  local -a matches=()
  mapfile -t matches < <(compgen -d -- "${val}")
  COMPREPLY=()
  for item in "${matches[@]}"; do
    COMPREPLY+=("${prefix}${item}")
  done
  if [[ -z "${prefix}" ]]; then
    compopt -o filenames 2>/dev/null || true
  fi
}

_restic_ops_query() {
  local bin="$1"
  local config_path="$2"
  shift 2
  [[ -z "${bin}" ]] && return 0
  if ! command -v "${bin}" >/dev/null 2>&1; then
    return 0
  fi
  if [[ -n "${config_path}" ]]; then
    "${bin}" --config "${config_path}" __complete "$@" 2>/dev/null || true
  else
    "${bin}" __complete "$@" 2>/dev/null || true
  fi
}

_restic_ops() {
  COMPREPLY=()

  local cur="" prev="" prev2=""
  if (( COMP_CWORD >= 0 && COMP_CWORD < ${#COMP_WORDS[@]} )); then
    cur="${COMP_WORDS[COMP_CWORD]}"
  fi
  if (( COMP_CWORD >= 1 )); then
    prev="${COMP_WORDS[COMP_CWORD-1]}"
  fi
  if (( COMP_CWORD >= 2 )); then
    prev2="${COMP_WORDS[COMP_CWORD-2]}"
  fi

  local bin="${COMP_WORDS[0]:-restic-ops}"
  local all_subcmds="backup daily forget check mirror export-metrics unlock-stale self-update update tools audit rewrite restic inspect validate init-config completion help"
  local init_templates="__INIT_CONFIG_TEMPLATES__"
  local tool_names="restic rclone mc"
  local restic_subcmds="backup cat check copy diff dump find forget init key list ls migrate mount prune recover repair restore rewrite self-update snapshots stats tag unlock version help"
  local restic_check_flags="--read-data --read-data-subset --with-cache --check-unused --no-lock --json --verbose --quiet -h --help"
  local restic_common_flags="--json --verbose --quiet --no-lock --dry-run --host --tag --path --target --include --exclude --latest --keep-last --keep-hourly --keep-daily --keep-weekly --keep-monthly --keep-yearly --prune -h --help"

  # Parse global flags before the subcommand.
  local config_path=""
  local seen_config=0 seen_quiet=0 seen_version=0
  local subcmd="" subcmd_idx=0
  local i=1 word="" expect_global_config=0

  while (( i < COMP_CWORD )); do
    word="${COMP_WORDS[i]}"
    if (( expect_global_config )); then
      if [[ "${word}" == "=" ]]; then
        (( i++ ))
        continue
      fi
      config_path="${word}"
      expect_global_config=0
      (( i++ ))
      continue
    fi

    case "${word}" in
      --config|-config)
        seen_config=1
        expect_global_config=1
        ;;
      --config=*|-config=*)
        seen_config=1
        config_path="${word#*=}"
        ;;
      --quiet|-quiet|--quiet=*|-quiet=*)
        seen_quiet=1
        ;;
      --version|-version|--version=*|-version=*)
        seen_version=1
        ;;
      -h|-help|--help)
        return 0
        ;;
      --)
        (( i++ ))
        if (( i < COMP_CWORD )); then
          subcmd="${COMP_WORDS[i]}"
          subcmd_idx="${i}"
        fi
        break
        ;;
      -*)
        ;;
      *)
        subcmd="${word}"
        subcmd_idx="${i}"
        break
        ;;
    esac
    (( i++ ))
  done

  # Complete global flags or subcommand names when no subcommand precedes the cursor.
  if [[ -z "${subcmd}" ]]; then
    if (( expect_global_config )); then
      _restic_ops_set_files "" "${cur}"
      return 0
    fi
    if [[ "${cur}" == --config=* ]]; then
      _restic_ops_set_files "--config=" "${cur#--config=}"
      return 0
    fi
    if [[ "${cur}" == -config=* ]]; then
      _restic_ops_set_files "-config=" "${cur#-config=}"
      return 0
    fi
    if (( seen_version )); then
      return 0
    fi
    if [[ "${cur}" == -* ]]; then
      local gflags="-h --help"
      if (( ! seen_config )); then
        gflags="--config ${gflags}"
      fi
      if (( ! seen_quiet )); then
        gflags="--quiet ${gflags}"
      fi
      if (( ! seen_config && ! seen_quiet )); then
        gflags="--version ${gflags}"
      fi
      _restic_ops_set_wordlist "" "${cur}" "${gflags}"
      return 0
    fi
    _restic_ops_set_wordlist "" "${cur}" "${all_subcmds}"
    return 0
  fi

  # Determine whether the cursor is completing an option value via --flag=val, --flag = val, or --flag val.
  local opt_name="" opt_prefix="" opt_val="${cur}"
  if [[ "${cur}" == --*=* || "${cur}" == -*=* ]]; then
    opt_name="${cur%%=*}"
    opt_prefix="${opt_name}="
    opt_val="${cur#*=}"
  elif [[ "${prev}" == "=" ]]; then
    opt_name="${prev2}"
  else
    opt_name="${prev}"
  fi

  local j
  case "${subcmd}" in
    backup)
      local seen_profile=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          --profile|-profile|--profile=*|-profile=*) seen_profile=1 ;;
        esac
      done
      case "${opt_name}" in
        --profile|-profile)
          local profiles
          profiles="$(_restic_ops_query "${bin}" "${config_path}" profiles)"
          _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${profiles}"
          return 0
          ;;
      esac
      if [[ "${cur}" == -* ]]; then
        local flags="-h --help"
        (( ! seen_profile )) && flags="--profile ${flags}"
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    daily|forget|export-metrics|unlock-stale|self-update|help)
      if [[ "${cur}" == -* ]]; then
        _restic_ops_set_wordlist "" "${cur}" "-h --help"
      fi
      return 0
      ;;

    update)
      local seen_force=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          --force|-force|--force=*|-force=*) seen_force=1 ;;
        esac
      done
      if [[ "${cur}" == -* ]]; then
        local flags="-h --help"
        (( ! seen_force )) && flags="--force ${flags}"
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    check)
      local seen_subset=0 seen_shards=0 seen_count=0 after_dd=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        if [[ "${COMP_WORDS[j]}" == "--" ]]; then
          after_dd=1
          break
        fi
        case "${COMP_WORDS[j]}" in
          --subset|-subset|--subset=*|-subset=*) seen_subset=1 ;;
          --shards|-shards|--shards=*|-shards=*) seen_shards=1 ;;
          --count|-count|--count=*|-count=*) seen_count=1 ;;
        esac
      done
      if (( after_dd )); then
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "${restic_check_flags}"
        fi
        return 0
      fi
      case "${opt_name}" in
        --subset|-subset|--shards|-shards|--count|-count)
          return 0
          ;;
      esac
      if [[ "${cur}" == -* ]]; then
        local flags="-- -h --help"
        if (( ! seen_subset && ! seen_shards && ! seen_count )); then
          flags="--subset ${flags}"
        fi
        if (( ! seen_subset && ! seen_shards )); then
          flags="--shards ${flags}"
        fi
        if (( ! seen_subset && ! seen_count )); then
          flags="--count ${flags}"
        fi
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    mirror)
      local seen_target=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          --target|-target|--target=*|-target=*) seen_target=1 ;;
        esac
      done
      case "${opt_name}" in
        --target|-target)
          local mirrors
          mirrors="$(_restic_ops_query "${bin}" "${config_path}" mirrors)"
          _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${mirrors}"
          return 0
          ;;
      esac
      if [[ "${cur}" == -* ]]; then
        local flags="-h --help"
        (( ! seen_target )) && flags="--target ${flags}"
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    tools)
      local tools_action="" tools_action_idx=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          -h|-help|--help)
            return 0
            ;;
          -*)
            ;;
          *)
            tools_action="${COMP_WORDS[j]}"
            tools_action_idx="${j}"
            break
            ;;
        esac
      done
      if [[ -z "${tools_action}" ]]; then
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "-h --help"
        else
          _restic_ops_set_wordlist "" "${cur}" "status sync update"
        fi
        return 0
      fi
      case "${tools_action}" in
        status)
          local seen_json=0
          for (( j = tools_action_idx + 1; j < COMP_CWORD; j++ )); do
            case "${COMP_WORDS[j]}" in
              --json|-json|--json=*|-json=*) seen_json=1 ;;
            esac
          done
          if [[ "${cur}" == -* ]]; then
            local flags="-h --help"
            (( ! seen_json )) && flags="--json ${flags}"
            _restic_ops_set_wordlist "" "${cur}" "${flags}"
          fi
          return 0
          ;;
        sync|update)
          local seen_tool=0
          for (( j = tools_action_idx + 1; j < COMP_CWORD; j++ )); do
            case "${COMP_WORDS[j]}" in
              --tool|-tool|--tool=*|-tool=*) seen_tool=1 ;;
            esac
          done
          case "${opt_name}" in
            --tool|-tool)
              _restic_ops_set_wordlist "${opt_prefix}" "${opt_val}" "${tool_names}"
              return 0
              ;;
          esac
          if [[ "${cur}" == -* ]]; then
            local flags="-h --help"
            (( ! seen_tool )) && flags="--tool ${flags}"
            _restic_ops_set_wordlist "" "${cur}" "${flags}"
          fi
          return 0
          ;;
      esac
      return 0
      ;;

    restic)
      local restic_start=$(( subcmd_idx + 1 ))
      if (( COMP_CWORD == restic_start )); then
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "-- ${restic_common_flags}"
        else
          _restic_ops_set_wordlist "" "${cur}" "${restic_subcmds}"
        fi
        return 0
      fi
      if [[ "${COMP_WORDS[restic_start]}" == "--" ]]; then
        restic_start=$(( restic_start + 1 ))
      fi
      if (( COMP_CWORD == restic_start )); then
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "${restic_common_flags}"
        else
          _restic_ops_set_wordlist "" "${cur}" "${restic_subcmds}"
        fi
        return 0
      fi
      if [[ "${cur}" == -* ]]; then
        _restic_ops_set_wordlist "" "${cur}" "${restic_common_flags}"
      else
        _restic_ops_set_files "" "${cur}"
      fi
      return 0
      ;;

    inspect)
      local seen_profile=0 seen_json=0 inspect_profile="" expect_profile=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        word="${COMP_WORDS[j]}"
        if (( expect_profile )); then
          if [[ "${word}" == "=" ]]; then
            continue
          fi
          inspect_profile="${word}"
          expect_profile=0
          continue
        fi
        case "${word}" in
          --profile|-profile)
            seen_profile=1
            expect_profile=1
            ;;
          --profile=*|-profile=*)
            seen_profile=1
            inspect_profile="${word#*=}"
            ;;
          --json|-json|--json=*|-json=*)
            seen_json=1
            ;;
        esac
      done
      case "${opt_name}" in
        --profile|-profile)
          local profiles
          profiles="$(_restic_ops_query "${bin}" "${config_path}" profiles)"
          _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${profiles}"
          return 0
          ;;
        --has-target|-has-target)
          local targets
          if [[ -n "${inspect_profile}" ]]; then
            targets="$(_restic_ops_query "${bin}" "${config_path}" targets "${inspect_profile}")"
          else
            targets="$(_restic_ops_query "${bin}" "${config_path}" targets)"
          fi
          if [[ -n "${targets}" ]]; then
            _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${targets}"
          else
            _restic_ops_set_files "${opt_prefix}" "${opt_val}"
          fi
          return 0
          ;;
        --has-hook|-has-hook)
          local hooks
          if [[ -n "${inspect_profile}" ]]; then
            hooks="$(_restic_ops_query "${bin}" "${config_path}" hooks "${inspect_profile}")"
          else
            hooks="$(_restic_ops_query "${bin}" "${config_path}" hooks)"
          fi
          _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${hooks}"
          return 0
          ;;
        --has-dropin|-has-dropin)
          local dropins
          dropins="$(_restic_ops_query "${bin}" "${config_path}" dropins)"
          _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${dropins}"
          return 0
          ;;
      esac
      if [[ "${cur}" == -* ]]; then
        local flags="--has-target --has-hook --has-dropin -h --help"
        (( ! seen_profile )) && flags="--profile ${flags}"
        (( ! seen_json )) && flags="--json ${flags}"
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    validate)
      local seen_suggest=0 seen_apply_excludes=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          --suggest|-suggest|--suggest=*|-suggest=*) seen_suggest=1 ;;
          --apply-excludes|-apply-excludes|--apply-excludes=*|-apply-excludes=*) seen_apply_excludes=1 ;;
        esac
      done
      if [[ "${cur}" == -* ]]; then
        local flags="-h --help"
        (( ! seen_suggest )) && flags="--suggest ${flags}"
        (( ! seen_apply_excludes )) && flags="--apply-excludes ${flags}"
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    init-config)
      local seen_template=0 seen_detect=0 seen_config_dir=0 seen_output=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          --template|-template|--template=*|-template=*) seen_template=1 ;;
          --detect|-detect|--detect=*|-detect=*) seen_detect=1 ;;
          --config-dir|-config-dir|--config-dir=*|-config-dir=*) seen_config_dir=1 ;;
          --output|-output|--output=*|-output=*) seen_output=1 ;;
        esac
      done
      case "${opt_name}" in
        --template|-template)
          _restic_ops_set_wordlist "${opt_prefix}" "${opt_val}" "${init_templates}"
          return 0
          ;;
        --config-dir|-config-dir)
          _restic_ops_set_dirs "${opt_prefix}" "${opt_val}"
          return 0
          ;;
        --output|-output)
          _restic_ops_set_files "${opt_prefix}" "${opt_val}"
          return 0
          ;;
      esac
      if [[ "${cur}" == -* ]]; then
        local flags="-h --help"
        (( ! seen_template )) && flags="--template ${flags}"
        (( ! seen_detect )) && flags="--detect ${flags}"
        (( ! seen_config_dir )) && flags="--config-dir ${flags}"
        (( ! seen_output )) && flags="--output ${flags}"
        _restic_ops_set_wordlist "" "${cur}" "${flags}"
      fi
      return 0
      ;;

    audit)
      local audit_action="" expect_val=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        word="${COMP_WORDS[j]}"
        if (( expect_val )); then
          if [[ "${word}" == "=" ]]; then
            continue
          fi
          expect_val=0
          continue
        fi
        case "${word}" in
          --host|-host|--depth|-depth|--top|-top|--min-size|-min-size)
            expect_val=1
            ;;
          -h|-help|--help)
            return 0
            ;;
          -*)
            ;;
          *)
            if [[ -z "${audit_action}" ]]; then
              audit_action="${word}"
            fi
            ;;
        esac
      done
      if (( expect_val )); then
        return 0
      fi
      case "${opt_name}" in
        --host|-host|--depth|-depth|--top|-top|--min-size|-min-size)
          return 0
          ;;
      esac
      if [[ -z "${audit_action}" && "${cur}" != -* && $(( COMP_CWORD - subcmd_idx )) -eq 1 ]]; then
        _restic_ops_set_wordlist "" "${cur}" "usage large-files"
        return 0
      fi
      if [[ "${audit_action}" == "large-files" ]]; then
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "--host --min-size --top --all-snapshots --json -h --help"
        fi
        return 0
      fi
      if [[ "${cur}" == -* ]]; then
        _restic_ops_set_wordlist "" "${cur}" "--host --by-dir --depth --top --all-snapshots --json -h --help"
      fi
      return 0
      ;;

    rewrite)
      local rewrite_action="" expect_val=0
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        word="${COMP_WORDS[j]}"
        if (( expect_val )); then
          if [[ "${word}" == "=" ]]; then
            continue
          fi
          expect_val=0
          continue
        fi
        case "${word}" in
          --host|-host|--rewrite-config|-rewrite-config|--profile|-profile|--tag|-tag|--exclude|-exclude|--iexclude|-iexclude|--exclude-file|-exclude-file|--iexclude-file|-iexclude-file|--template|-template|--hosts-dir|-hosts-dir|--output|-output)
            expect_val=1
            ;;
          -h|-help|--help)
            return 0
            ;;
          -*)
            ;;
          *)
            if [[ -z "${rewrite_action}" ]]; then
              rewrite_action="${word}"
            fi
            ;;
        esac
      done
      if [[ "${rewrite_action}" == "init-config" ]]; then
        case "${opt_name}" in
          --template|-template)
            _restic_ops_set_wordlist "${opt_prefix}" "${opt_val}" "${init_templates#auto }"
            return 0
            ;;
          --hosts-dir|-hosts-dir)
            _restic_ops_set_dirs "${opt_prefix}" "${opt_val}"
            return 0
            ;;
          --output|-output)
            _restic_ops_set_files "${opt_prefix}" "${opt_val}"
            return 0
            ;;
          --host|-host)
            return 0
            ;;
        esac
        if (( expect_val )); then
          return 0
        fi
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "--template --host --hosts-dir --output -h --help"
        fi
        return 0
      fi
      case "${opt_name}" in
        --rewrite-config|-rewrite-config|--exclude-file|-exclude-file|--iexclude-file|-iexclude-file)
          _restic_ops_set_files "${opt_prefix}" "${opt_val}"
          return 0
          ;;
        --profile|-profile)
          local profiles
          profiles="$(_restic_ops_query "${bin}" "${config_path}" profiles)"
          _restic_ops_set_lines "${opt_prefix}" "${opt_val}" "${profiles}"
          return 0
          ;;
      esac
      if (( expect_val )); then
        return 0
      fi
      if [[ -z "${rewrite_action}" && "${cur}" != -* && $(( COMP_CWORD - subcmd_idx )) -eq 1 ]]; then
        _restic_ops_set_wordlist "" "${cur}" "init-config"
        return 0
      fi
      if [[ "${cur}" == -* ]]; then
        _restic_ops_set_wordlist "" "${cur}" "--host --all-hosts --rewrite-config --use-config-excludes --profile --tag --exclude --iexclude --exclude-file --iexclude-file --apply --forget --prune -h --help"
      fi
      return 0
      ;;

    completion)
      local comp_shell=""
      for (( j = subcmd_idx + 1; j < COMP_CWORD; j++ )); do
        case "${COMP_WORDS[j]}" in
          -h|-help|--help)
            return 0
            ;;
          -*)
            ;;
          *)
            comp_shell="${COMP_WORDS[j]}"
            break
            ;;
        esac
      done
      if [[ -z "${comp_shell}" ]]; then
        if [[ "${cur}" == -* ]]; then
          _restic_ops_set_wordlist "" "${cur}" "-h --help"
        else
          _restic_ops_set_wordlist "" "${cur}" "bash"
        fi
        return 0
      fi
      if [[ "${cur}" == -* ]]; then
        _restic_ops_set_wordlist "" "${cur}" "-h --help"
      fi
      return 0
      ;;
  esac
}

complete -F _restic_ops restic-ops
`
