#!/data/data/com.termux/files/usr/bin/sh
# shellcheck shell=sh
# selfhost-launch.sh -- generic flexible service launcher for self-hosted
# services on Termux (PocketForge is the default service).
#
# Install (scripts/install-termux.sh does this for you):
#   cp scripts/selfhost-launch.sh $PREFIX/bin/git-start
#   ln -sf git-start $PREFIX/bin/git-s
#   chmod +x $PREFIX/bin/git-start scripts/selfhost-launch.sh
#   # git-s is a symlink to git-start, so it shares this same file.
#
# Usage:
#   git-start [service-name]                     Start a service (default: pocketforge)
#   git-start start|status|stop|restart [name]   Explicit actions
#   git-start list                               List registered services
#   git-s [service-name]                         Status if running, otherwise start
#   git-start <name> --dir DIR --binary BIN [--addr :PORT] [--memlimit LIMIT]
#                                                Register (create/update) and start an
#                                                unknown service. --dir/--binary also
#                                                accept --dir=DIR / --binary=BIN forms.
#
# Registry file:
#   ${SELFHOST_SERVICES_FILE:-~/.config/selfhost/services.conf}
#   One service per line:  name|dir|binary|addr|memlimit
#   Example:
#   pocketforge|/data/data/com.termux/files/home/pocketforge|./pocketforge|:8080|200MiB
#
# Built-in defaults if pocketforge has no registry entry yet:
#   dir=~/pocketforge  binary=./pocketforge
#   addr=${POCKETFORGE_ADDR:-:8080}
#   memlimit=${GOMEMLIMIT:-200MiB}
#   POCKETFORGE_DATA_DIR defaults to <dir>/data for the pocketforge service.
#
# Behaviour:
#   - If a runit service exists at $PREFIX/var/service/<name>/run and `sv`
#     is available, the service is started/stopped through runit (`sv up`).
#   - Otherwise it falls back to a direct `nohup` run with GOMEMLIMIT exec'd
#     in the environment, logging to ${SELFHOST_LOG_DIR:-~/.config/selfhost/logs}/<name>.log
#     and recording the pid in <name>.pid in the same log directory.
#   - A wake lock is taken optionally (termux-wake-lock, else wake-lock);
#     absence of either binary is never fatal.
#
# This file can also be sourced: the functions start_service, status_service
# and list_services (plus stop_service, lookup_service, register_service)
# are then available and main() is not run. main() only runs when the file
# is executed as git-start, git-s or selfhost-launch.sh.
#
# Run on the phone with:  sh scripts/selfhost-launch.sh list
# or after install:       git-start list
# Keep the project in Termux home (~), NEVER on /sdcard.

# --- Configuration (environment-overridable) ---------------------------------
SELFHOST_SERVICES_FILE="${SELFHOST_SERVICES_FILE:-$HOME/.config/selfhost/services.conf}"
SELFHOST_LOG_DIR="${SELFHOST_LOG_DIR:-$HOME/.config/selfhost/logs}"
PF_DEFAULT_NAME="pocketforge"
PF_DEFAULT_ADDR="${POCKETFORGE_ADDR:-:8080}"
PF_DEFAULT_MEMLIMIT="${GOMEMLIMIT:-200MiB}"

# Resolved service fields, set by lookup_service() / resolve_service().
pf_name=""
pf_dir=""
pf_binary=""
pf_addr=""
pf_memlimit=""

# --- Helpers -----------------------------------------------------------------

usage() {
    printf '%s\n' "Usage:"
    printf '%s\n' "  git-start [service-name]                     Start service (default: pocketforge)"
    printf '%s\n' "  git-start start|status|stop|restart [name]   Explicit action"
    printf '%s\n' "  git-start list                               List services"
    printf '%s\n' "  git-s [service-name]                         Status if running, else start"
    printf '%s\n' "  git-start <name> --dir DIR --binary BIN [--addr :PORT] [--memlimit LIMIT]"
    printf '%s\n' "                                               Register unknown service, then start it"
    printf '%s\n' ""
    printf 'Registry: %s (override with SELFHOST_SERVICES_FILE)\n' "$SELFHOST_SERVICES_FILE"
    printf '%s\n' "Format, one per line: name|dir|binary|addr|memlimit"
    printf '%s\n' "Example: pocketforge|\$HOME/pocketforge|./pocketforge|:8080|200MiB"
}

# Print pf_prefix: $PREFIX if set, else ~/.local (desktop --force installs).
pf_prefix() {
    if [ -n "${PREFIX:-}" ]; then
        printf '%s' "$PREFIX"
    else
        printf '%s/%s' "$HOME" ".local"
    fi
}

# Print the runit service directory for a service name.
pf_runit_dir() {
    printf '%s/var/service/%s' "$(pf_prefix)" "$1"
}

# Expand a leading ~, ~/ or $HOME/ in $1; make relative paths absolute vs $PWD.
expand_path() {
    case "$1" in
        "") printf '%s' "" ;;
        "~") printf '%s' "$HOME" ;;
        "~/"*) printf '%s/%s' "$HOME" "${1#\~/}" ;;
        '$HOME') printf '%s' "$HOME" ;;
        '$HOME/'*) printf '%s/%s' "$HOME" "${1#\$HOME/}" ;;
        /*) printf '%s' "$1" ;;
        *) printf '%s/%s' "$PWD" "$1" ;;
    esac
}

# Service names become file names / conf fields, so restrict the alphabet.
pf_validate_name() {
    case "$1" in
        ""|*[!A-Za-z0-9_-]*)
            printf 'error: invalid service name: %s (allowed: A-Z a-z 0-9 _ -)\n' "$1" >&2
            return 1
            ;;
        *) return 0 ;;
    esac
}

# Optional wake lock: termux-wake-lock (termux-api) or wake-lock. Never fatal.
pf_wake_lock() {
    if command -v termux-wake-lock >/dev/null 2>&1; then
        termux-wake-lock >/dev/null 2>&1 || true
    elif command -v wake-lock >/dev/null 2>&1; then
        wake-lock >/dev/null 2>&1 || true
    fi
    return 0
}

# Resolve pf_binary against pf_dir and print an absolute-ish path.
resolve_binary_path() {
    case "$pf_binary" in
        /*) printf '%s' "$pf_binary" ;;
        "~/"*|'$HOME/'*)
            expand_path "$pf_binary"
            ;;
        */*)
            printf '%s/%s' "$pf_dir" "${pf_binary#./}"
            ;;
        *) printf '%s/%s' "$pf_dir" "$pf_binary" ;;
    esac
}

# --- Registry ----------------------------------------------------------------

# register_service NAME DIR BINARY ADDR MEMLIMIT
# Create or replace the registry entry for NAME and set the pf_* globals.
register_service() {
    pf_reg_name="${1:-}"
    pf_reg_dir="${2:-}"
    pf_reg_binary="${3:-}"
    pf_reg_addr="${4:-}"
    pf_reg_mem="${5:-}"

    pf_validate_name "$pf_reg_name" || return 1

    pf_reg_file_dir="."
    case "$SELFHOST_SERVICES_FILE" in
        */*) pf_reg_file_dir="${SELFHOST_SERVICES_FILE%/*}" ;;
    esac
    if [ -z "$pf_reg_file_dir" ]; then
        pf_reg_file_dir="/"
    fi
    mkdir -p "$pf_reg_file_dir" || return 1

    pf_reg_tmp="$pf_reg_file_dir/.services.conf.tmp.$$"
    if [ -f "$SELFHOST_SERVICES_FILE" ]; then
        if ! awk -F'|' -v n="$pf_reg_name" '$1 != n' "$SELFHOST_SERVICES_FILE" >"$pf_reg_tmp"; then
            rm -f "$pf_reg_tmp"
            return 1
        fi
    else
        : >"$pf_reg_tmp" || return 1
    fi
    if ! printf '%s|%s|%s|%s|%s\n' "$pf_reg_name" "$pf_reg_dir" "$pf_reg_binary" "$pf_reg_addr" "$pf_reg_mem" >>"$pf_reg_tmp"; then
        rm -f "$pf_reg_tmp"
        return 1
    fi
    if ! mv "$pf_reg_tmp" "$SELFHOST_SERVICES_FILE"; then
        rm -f "$pf_reg_tmp"
        return 1
    fi

    pf_name="$pf_reg_name"
    pf_dir="$pf_reg_dir"
    pf_binary="$pf_reg_binary"
    pf_addr="$pf_reg_addr"
    pf_memlimit="$pf_reg_mem"
    printf 'Registered service %s in %s\n' "$pf_reg_name" "$SELFHOST_SERVICES_FILE"
    return 0
}

# lookup_service NAME
# Set pf_* globals from the registry. Falls back to built-in defaults for
# pocketforge only. Returns 1 for an unknown non-default service.
lookup_service() {
    pf_lookup_name="${1:-$PF_DEFAULT_NAME}"
    pf_name=""
    pf_dir=""
    pf_binary=""
    pf_addr=""
    pf_memlimit=""

    if [ -f "$SELFHOST_SERVICES_FILE" ]; then
        while IFS='|' read -r pf_l_name pf_l_dir pf_l_binary pf_l_addr pf_l_mem pf_l_extra || [ -n "$pf_l_name" ]; do
            case "$pf_l_name" in
                ""|'#'*) continue ;;
            esac
            if [ "$pf_l_name" = "$pf_lookup_name" ]; then
                pf_name="$pf_l_name"
                pf_dir=$(expand_path "$pf_l_dir")
                pf_binary="$pf_l_binary"
                pf_addr="$pf_l_addr"
                pf_memlimit="$pf_l_mem"
                break
            fi
        done <"$SELFHOST_SERVICES_FILE"
    fi

    if [ -n "$pf_name" ]; then
        if [ -z "$pf_dir" ]; then pf_dir="$HOME/$pf_lookup_name"; fi
        if [ -z "$pf_binary" ]; then pf_binary="./$pf_lookup_name"; fi
        if [ -z "$pf_addr" ]; then pf_addr="$PF_DEFAULT_ADDR"; fi
        if [ -z "$pf_memlimit" ]; then pf_memlimit="$PF_DEFAULT_MEMLIMIT"; fi
        return 0
    fi

    if [ "$pf_lookup_name" = "$PF_DEFAULT_NAME" ]; then
        pf_name="$PF_DEFAULT_NAME"
        pf_dir="$HOME/pocketforge"
        pf_binary="./pocketforge"
        pf_addr="$PF_DEFAULT_ADDR"
        pf_memlimit="$PF_DEFAULT_MEMLIMIT"
        return 0
    fi

    pf_name="$pf_lookup_name"
    return 1
}

# resolve_service NAME DIR BINARY ADDR MEMLIMIT
# Like lookup_service, but explicit --dir/--binary (or --addr/--memlimit)
# for a known service updates it, and for an unknown service creates a
# registry entry (defaults: dir=~/<name>, binary=./<name>).
resolve_service() {
    pf_r_name="${1:-$PF_DEFAULT_NAME}"
    pf_r_dir="${2:-}"
    pf_r_binary="${3:-}"
    pf_r_addr="${4:-}"
    pf_r_mem="${5:-}"

    pf_validate_name "$pf_r_name" || return 1

    if [ -z "$pf_r_dir" ] && [ -z "$pf_r_binary" ] && [ -z "$pf_r_addr" ] && [ -z "$pf_r_mem" ]; then
        lookup_service "$pf_r_name"
        return $?
    fi

    pf_r_found=0
    if lookup_service "$pf_r_name"; then
        pf_r_found=1
    fi
    if [ "$pf_r_found" -eq 0 ] && [ -z "$pf_r_dir" ] && [ -z "$pf_r_binary" ]; then
        printf 'error: unknown service: %s\n' "$pf_r_name" >&2
        printf 'hint: register it with explicit dir/binary, e.g.:\n' >&2
        printf '  git-start %s --dir %s/%s --binary ./%s\n' "$pf_r_name" "$HOME" "$pf_r_name" "$pf_r_name" >&2
        return 1
    fi

    pf_new_dir="$pf_dir"
    pf_new_binary="$pf_binary"
    pf_new_addr="$pf_addr"
    pf_new_mem="$pf_memlimit"
    if [ -n "$pf_r_dir" ]; then pf_new_dir=$(expand_path "$pf_r_dir"); fi
    if [ -z "$pf_new_dir" ]; then pf_new_dir="$HOME/$pf_r_name"; fi
    if [ -n "$pf_r_binary" ]; then pf_new_binary="$pf_r_binary"; fi
    if [ -z "$pf_new_binary" ]; then pf_new_binary="./$pf_r_name"; fi
    if [ -n "$pf_r_addr" ]; then pf_new_addr="$pf_r_addr"; fi
    if [ -z "$pf_new_addr" ]; then pf_new_addr="$PF_DEFAULT_ADDR"; fi
    if [ -n "$pf_r_mem" ]; then pf_new_mem="$pf_r_mem"; fi
    if [ -z "$pf_new_mem" ]; then pf_new_mem="$PF_DEFAULT_MEMLIMIT"; fi

    register_service "$pf_r_name" "$pf_new_dir" "$pf_new_binary" "$pf_new_addr" "$pf_new_mem"
    return $?
}

# --- Listing / status --------------------------------------------------------

list_services() {
    printf 'Services registry: %s\n' "$SELFHOST_SERVICES_FILE"
    pf_pocket_seen=0
    pf_found=0

    if [ -f "$SELFHOST_SERVICES_FILE" ]; then
        printf '%-16s %-10s %-44s %s\n' "NAME" "ADDR" "DIR" "BINARY (MEMLIMIT)"
        while IFS='|' read -r pf_s_name pf_s_dir pf_s_binary pf_s_addr pf_s_mem pf_s_extra || [ -n "$pf_s_name" ]; do
            case "$pf_s_name" in
                ""|'#'*) continue ;;
            esac
            pf_found=1
            if [ "$pf_s_name" = "$PF_DEFAULT_NAME" ]; then
                pf_pocket_seen=1
            fi
            printf '%-16s %-10s %-44s %s (%s)\n' "$pf_s_name" "$pf_s_addr" "$pf_s_dir" "$pf_s_binary" "$pf_s_mem"
        done <"$SELFHOST_SERVICES_FILE"
        if [ "$pf_found" -eq 0 ]; then
            printf '%s\n' "  (registry is empty)"
        fi
    else
        printf '%s\n' "  (no registry file yet; pocketforge built-in default shown below)"
    fi

    if [ "$pf_pocket_seen" -eq 0 ]; then
        printf '%-16s %-10s %-44s %s (%s) %s\n' "$PF_DEFAULT_NAME" "$PF_DEFAULT_ADDR" "$HOME/pocketforge" "./pocketforge" "$PF_DEFAULT_MEMLIMIT" "[built-in default, not registered]"
    fi
    return 0
}

# Return 0 if the currently resolved service (pf_* globals) appears to be
# running. A live nohup pidfile counts (it covers the sv-up-failed fallback,
# so a second start cannot duplicate it), as does `sv status` reporting
# "run:" for a runit service. Pidfiles only ever record our own starts.
pf_is_running() {
    pf_run_pid_file="$SELFHOST_LOG_DIR/$pf_name.pid"
    if [ -f "$pf_run_pid_file" ]; then
        pf_run_pid=$(cat "$pf_run_pid_file" 2>/dev/null || true)
        case "$pf_run_pid" in
            ""|*[!0-9]*)
                ;;
            *)
                if kill -0 "$pf_run_pid" 2>/dev/null; then
                    return 0
                fi
                ;;
        esac
    fi

    pf_run_runit=$(pf_runit_dir "$pf_name")
    if [ -f "$pf_run_runit/run" ] && command -v sv >/dev/null 2>&1; then
        pf_sv_out=$(sv status "$pf_name" 2>/dev/null || true)
        if [ -z "$pf_sv_out" ]; then
            pf_sv_out=$(sv status "$pf_run_runit" 2>/dev/null || true)
        fi
        case "$pf_sv_out" in
            run:*) return 0 ;;
        esac
    fi
    return 1
}

# status_service NAME [DIR BINARY ADDR MEMLIMIT]
status_service() {
    pf_status_name="${1:-$PF_DEFAULT_NAME}"
    pf_status_explicit=0
    if [ -n "${2:-}" ] || [ -n "${3:-}" ] || [ -n "${4:-}" ] || [ -n "${5:-}" ]; then
        pf_status_explicit=1
    fi

    if [ "$pf_status_explicit" -eq 1 ]; then
        resolve_service "$pf_status_name" "${2:-}" "${3:-}" "${4:-}" "${5:-}" || return 1
    elif ! lookup_service "$pf_status_name"; then
        printf 'error: unknown service: %s\n' "$pf_status_name" >&2
        printf 'hint: %s\n' "run 'git-start list', or register it with --dir/--binary" >&2
        return 1
    fi

    pf_status_runit=$(pf_runit_dir "$pf_name")
    pf_status_pid_file="$SELFHOST_LOG_DIR/$pf_name.pid"
    pf_status_log_file="$SELFHOST_LOG_DIR/$pf_name.log"

    if [ -f "$pf_status_runit/run" ] && command -v sv >/dev/null 2>&1; then
        printf 'Service %s (runit, %s)\n' "$pf_name" "$pf_status_runit"
        printf '  dir:    %s\n' "$pf_dir"
        printf '  binary: %s\n' "$pf_binary"
        printf '  addr:   %s  memlimit: %s\n' "$pf_addr" "$pf_memlimit"
        pf_status_sv_out=$(sv status "$pf_name" 2>/dev/null || true)
        if [ -z "$pf_status_sv_out" ]; then
            pf_status_sv_out=$(sv status "$pf_status_runit" 2>/dev/null || true)
        fi
        if [ -n "$pf_status_sv_out" ]; then
            printf '  sv: %s\n' "$pf_status_sv_out"
        else
            printf '%s\n' "  sv: (no status available; is runsvdir running?)"
        fi
        if pf_is_running; then
            return 0
        fi
        printf '%s\n' "  state: not running"
        return 1
    fi

    printf 'Service %s (direct/nohup)\n' "$pf_name"
    printf '  dir:    %s\n' "$pf_dir"
    printf '  binary: %s\n' "$pf_binary"
    printf '  addr:   %s  memlimit: %s\n' "$pf_addr" "$pf_memlimit"
    printf '  log:    %s\n' "$pf_status_log_file"
    if pf_is_running; then
        pf_status_pid=$(cat "$pf_status_pid_file" 2>/dev/null || true)
        printf '  state: running (pid %s)\n' "$pf_status_pid"
        return 0
    fi
    printf '%s\n' "  state: not running"
    return 1
}

# --- Start / stop ------------------------------------------------------------

# start_service NAME [DIR BINARY ADDR MEMLIMIT]
start_service() {
    pf_start_name="${1:-$PF_DEFAULT_NAME}"
    pf_start_dir="${2:-}"
    pf_start_binary="${3:-}"
    pf_start_addr="${4:-}"
    pf_start_mem="${5:-}"

    resolve_service "$pf_start_name" "$pf_start_dir" "$pf_start_binary" "$pf_start_addr" "$pf_start_mem" || return 1

    if [ ! -d "$pf_dir" ]; then
        printf 'error: service directory not found: %s\n' "$pf_dir" >&2
        printf 'hint: clone/copy the project there first (Termux home, never /sdcard)\n' >&2
        return 1
    fi

    pf_bin_path=$(resolve_binary_path)
    if [ ! -x "$pf_bin_path" ]; then
        case "$pf_binary" in
            */*) ;;
            *) pf_bin_path=$(command -v "$pf_binary" 2>/dev/null || true) ;;
        esac
    fi
    if [ -z "$pf_bin_path" ] || [ ! -x "$pf_bin_path" ]; then
        printf 'error: binary not executable: %s (dir: %s)\n' "$pf_binary" "$pf_dir" >&2
        printf '%s\n' "hint: build it first, e.g. for pocketforge:" >&2
        printf '  cd %s && CGO_ENABLED=0 GOMEMLIMIT=%s go build -trimpath -ldflags="-s -w" -o pocketforge .\n' "$pf_dir" "$pf_memlimit" >&2
        return 1
    fi

    pf_wake_lock

    pf_start_runit=$(pf_runit_dir "$pf_name")
    if [ -f "$pf_start_runit/run" ] && command -v sv >/dev/null 2>&1; then
        chmod +x "$pf_start_runit/run" 2>/dev/null || true
        printf 'Starting %s via runit (sv up) ...\n' "$pf_name"
        if command -v sv-enable >/dev/null 2>&1; then
            sv-enable "$pf_name" >/dev/null 2>&1 || true
        fi
        pf_sv_started=0
        if sv up "$pf_name" >/dev/null 2>&1; then
            pf_sv_started=1
        elif sv up "$pf_start_runit" >/dev/null 2>&1; then
            pf_sv_started=1
        fi
        if [ "$pf_sv_started" -eq 1 ]; then
            printf 'Started %s via runit.\n' "$pf_name"
            status_service "$pf_name" || true
            return 0
        fi
        printf 'warning: sv up failed for %s; falling back to direct nohup start\n' "$pf_name" >&2
        printf '%s\n' "warning: if runsvdir starts later it may try to start the same service again" >&2
    elif [ -f "$pf_start_runit/run" ]; then
        printf 'warning: runit service exists at %s but sv was not found; using nohup fallback\n' "$pf_start_runit" >&2
    fi

    # Fallback: direct nohup run (no runit service / no sv available).
    mkdir -p "$SELFHOST_LOG_DIR" || return 1
    pf_pid_file="$SELFHOST_LOG_DIR/$pf_name.pid"
    pf_log_file="$SELFHOST_LOG_DIR/$pf_name.log"

    if pf_is_running; then
        printf '%s already running.\n' "$pf_name"
        status_service "$pf_name" || true
        return 0
    fi
    rm -f "$pf_pid_file"

    printf 'Starting %s directly (nohup) ...\n' "$pf_name"
    printf '  dir: %s  binary: %s  addr: %s  memlimit: %s\n' "$pf_dir" "$pf_bin_path" "$pf_addr" "$pf_memlimit"
    printf '  log: %s\n' "$pf_log_file"

    (
        cd "$pf_dir" || exit 1
        GOMEMLIMIT="$pf_memlimit"
        export GOMEMLIMIT
        if [ "$pf_name" = "pocketforge" ]; then
            POCKETFORGE_ADDR="$pf_addr"
            export POCKETFORGE_ADDR
            POCKETFORGE_DATA_DIR="${POCKETFORGE_DATA_DIR:-$pf_dir/data}"
            export POCKETFORGE_DATA_DIR
        fi
        exec nohup "$pf_bin_path" >>"$pf_log_file" 2>&1
    ) &
    pf_pid=$!
    printf '%s\n' "$pf_pid" >"$pf_pid_file"
    printf 'Started %s (pid %s)\n' "$pf_name" "$pf_pid"
    return 0
}

# stop_service NAME [DIR BINARY ADDR MEMLIMIT]
stop_service() {
    pf_stop_name="${1:-$PF_DEFAULT_NAME}"
    pf_stop_dir="${2:-}"
    pf_stop_binary="${3:-}"
    pf_stop_addr="${4:-}"
    pf_stop_mem="${5:-}"

    if [ -n "$pf_stop_dir" ] || [ -n "$pf_stop_binary" ] || [ -n "$pf_stop_addr" ] || [ -n "$pf_stop_mem" ]; then
        resolve_service "$pf_stop_name" "$pf_stop_dir" "$pf_stop_binary" "$pf_stop_addr" "$pf_stop_mem" || return 1
    elif ! lookup_service "$pf_stop_name"; then
        printf 'error: unknown service: %s\n' "$pf_stop_name" >&2
        return 1
    fi

    pf_stop_runit=$(pf_runit_dir "$pf_name")
    if [ -f "$pf_stop_runit/run" ] && command -v sv >/dev/null 2>&1; then
        printf 'Stopping %s via runit (sv down) ...\n' "$pf_name"
        if sv down "$pf_name" >/dev/null 2>&1 || sv down "$pf_stop_runit" >/dev/null 2>&1; then
            return 0
        fi
        printf 'warning: sv down failed for %s\n' "$pf_name" >&2
        return 1
    fi

    pf_stop_pid_file="$SELFHOST_LOG_DIR/$pf_name.pid"
    if [ ! -f "$pf_stop_pid_file" ]; then
        printf '%s is not running (no pidfile)\n' "$pf_name"
        return 0
    fi
    pf_stop_pid=$(cat "$pf_stop_pid_file" 2>/dev/null || true)
    case "$pf_stop_pid" in
        ""|*[!0-9]*)
            printf '%s: stale/invalid pidfile %s, removing\n' "$pf_name" "$pf_stop_pid_file"
            rm -f "$pf_stop_pid_file"
            return 0
            ;;
    esac
    if ! kill -0 "$pf_stop_pid" 2>/dev/null; then
        printf '%s is not running (stale pid %s)\n' "$pf_name" "$pf_stop_pid"
        rm -f "$pf_stop_pid_file"
        return 0
    fi

    printf 'Stopping %s (pid %s) ...\n' "$pf_name" "$pf_stop_pid"
    kill "$pf_stop_pid" 2>/dev/null || true
    pf_stop_i=0
    while [ "$pf_stop_i" -lt 5 ] && kill -0 "$pf_stop_pid" 2>/dev/null; do
        sleep 1 2>/dev/null || true
        pf_stop_i=$((pf_stop_i + 1))
    done
    if kill -0 "$pf_stop_pid" 2>/dev/null; then
        kill -9 "$pf_stop_pid" 2>/dev/null || true
    fi
    rm -f "$pf_stop_pid_file"
    printf 'Stopped %s\n' "$pf_name"
    return 0
}

# --- Main (only when executed, not when sourced) -----------------------------

main() {
    pf_main_mode="start"
    pf_prog="${0##*/}"
    if [ "$pf_prog" = "git-s" ]; then
        pf_main_mode="toggle"
    fi

    pf_main_name=""
    pf_main_dir=""
    pf_main_binary=""
    pf_main_addr=""
    pf_main_mem=""

    while [ $# -gt 0 ]; do
        case "$1" in
            list)
                pf_main_mode="list"
                shift
                ;;
            status|start|stop|restart|toggle)
                pf_main_mode="$1"
                shift
                if [ $# -gt 0 ]; then
                    case "$1" in
                        -*) ;;
                        *)
                            pf_main_name="$1"
                            shift
                            ;;
                    esac
                fi
                ;;
            -h|--help|help)
                usage
                return 0
                ;;
            --dir)
                if [ $# -lt 2 ]; then
                    printf '%s\n' "error: --dir requires an argument" >&2
                    return 2
                fi
                pf_main_dir="$2"
                shift 2
                ;;
            --dir=*)
                pf_main_dir="${1#--dir=}"
                shift
                ;;
            --binary|--bin)
                if [ $# -lt 2 ]; then
                    printf '%s\n' "error: --binary requires an argument" >&2
                    return 2
                fi
                pf_main_binary="$2"
                shift 2
                ;;
            --binary=*)
                pf_main_binary="${1#--binary=}"
                shift
                ;;
            --bin=*)
                pf_main_binary="${1#--bin=}"
                shift
                ;;
            --addr|--listen)
                if [ $# -lt 2 ]; then
                    printf '%s\n' "error: --addr requires an argument" >&2
                    return 2
                fi
                pf_main_addr="$2"
                shift 2
                ;;
            --addr=*)
                pf_main_addr="${1#--addr=}"
                shift
                ;;
            --listen=*)
                pf_main_addr="${1#--listen=}"
                shift
                ;;
            --memlimit|--memory)
                if [ $# -lt 2 ]; then
                    printf '%s\n' "error: --memlimit requires an argument" >&2
                    return 2
                fi
                pf_main_mem="$2"
                shift 2
                ;;
            --memlimit=*)
                pf_main_mem="${1#--memlimit=}"
                shift
                ;;
            --memory=*)
                pf_main_mem="${1#--memory=}"
                shift
                ;;
            --)
                shift
                if [ $# -gt 0 ] && [ -z "$pf_main_name" ]; then
                    pf_main_name="$1"
                    shift
                fi
                ;;
            -*)
                printf 'error: unknown option: %s\n' "$1" >&2
                usage >&2
                return 2
                ;;
            *)
                if [ -n "$pf_main_name" ]; then
                    printf 'error: unexpected argument: %s\n' "$1" >&2
                    usage >&2
                    return 2
                fi
                pf_main_name="$1"
                shift
                ;;
        esac
    done

    if [ -z "$pf_main_name" ]; then
        pf_main_name="$PF_DEFAULT_NAME"
    fi

    case "$pf_main_mode" in
        list)
            list_services
            ;;
        status)
            status_service "$pf_main_name" "$pf_main_dir" "$pf_main_binary" "$pf_main_addr" "$pf_main_mem"
            ;;
        stop)
            stop_service "$pf_main_name" "$pf_main_dir" "$pf_main_binary" "$pf_main_addr" "$pf_main_mem"
            ;;
        restart)
            stop_service "$pf_main_name" "$pf_main_dir" "$pf_main_binary" "$pf_main_addr" "$pf_main_mem" || true
            start_service "$pf_main_name" "$pf_main_dir" "$pf_main_binary" "$pf_main_addr" "$pf_main_mem"
            ;;
        toggle)
            # git-s semantics: status if running, otherwise start.
            if lookup_service "$pf_main_name" && pf_is_running; then
                status_service "$pf_main_name"
            else
                start_service "$pf_main_name" "$pf_main_dir" "$pf_main_binary" "$pf_main_addr" "$pf_main_mem"
            fi
            ;;
        start|*)
            start_service "$pf_main_name" "$pf_main_dir" "$pf_main_binary" "$pf_main_addr" "$pf_main_mem"
            ;;
    esac
}

# Run main() only when executed as git-start / git-s / selfhost-launch.sh.
# When sourced, $0 is the calling shell/script, so only functions are defined.
case "$0" in
    */git-start|*/git-s|"git-start"|"git-s"|*/selfhost-launch.sh|"selfhost-launch.sh")
        main "$@"
        ;;
esac
