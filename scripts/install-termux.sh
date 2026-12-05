#!/data/data/com.termux/files/usr/bin/sh
# shellcheck shell=sh
# install-termux.sh -- PocketForge one-copy-paste installer for Termux.
#
# Run ON THE PHONE, inside Termux, from the project checkout in Termux home:
#   cd ~/pocketforge
#   chmod +x scripts/install-termux.sh scripts/selfhost-launch.sh scripts/pocketforge.run
#   ./scripts/install-termux.sh
#   # equivalent: sh scripts/install-termux.sh
#
# Desktop dry test only (skips pkg, still needs Go and this checkout):
#   sh scripts/install-termux.sh --force
# Useful overrides:
#   sh scripts/install-termux.sh --addr :8080 --memlimit 200MiB
#   POCKETFORGE_ADDR=:8080 POCKETFORGE_DATA_DIR=~/pocketforge/data sh scripts/install-termux.sh
#
# What it does:
#   1. Detects Termux (TERMUX_VERSION or $PREFIX containing com.termux),
#      otherwise aborts -- unless --force is given (desktop testing: warn).
#   2. Refuses to run from /sdcard (project must live in Termux home ~,
#      NEVER /sdcard: symlinks/exec/locking break there).
#   3. pkg install if needed: git golang termux-services, plus the optional
#      termux-api (termux-wake-lock binary) / wake-lock packages.
#   4. Builds: CGO_ENABLED=0 GOMEMLIMIT=... go build -trimpath
#      -ldflags="-s -w" -o pocketforge .   (pure-Go sqlite via modernc,
#      so CGO stays off -- also what you want on an 8 GB phone).
#   5. Creates the data dir (POCKETFORGE_DATA_DIR, default ~/pocketforge/data).
#   6. Installs the runit service at $PREFIX/var/service/pocketforge/run
#      (copied from scripts/pocketforge.run, or generated if missing),
#      chmod +x, and sv-enable's it when available.
#   7. Installs the generic launcher scripts/selfhost-launch.sh as
#      $PREFIX/bin/git-start with $PREFIX/bin/git-s symlinked to it
#      (git-start [name] starts, git-s shows status if running else starts).
#   8. Registers pocketforge in ${SELFHOST_SERVICES_FILE:-~/.config/selfhost/services.conf}
#      as: pocketforge|<project-dir>|./pocketforge|<addr>|<memlimit>
#
# Re-running it after `git pull` rebuilds and re-registers in place.
set -e
umask 022

# --- Usage / progress helpers ------------------------------------------------

usage() {
    printf '%s\n' "Usage: sh scripts/install-termux.sh [--force] [--addr :PORT] [--memlimit LIMIT] [--data-dir DIR]"
    printf '%s\n' "  Run in ~/pocketforge inside Termux. --force allows a desktop dry test."
    printf '%s\n' "  Overrides may also be set via POCKETFORGE_ADDR, POCKETFORGE_DATA_DIR, GOMEMLIMIT."
}

# Progress bars: begin_step prints "[ NN%] (n/N) label"; progress_bar prints
# a 20-character bar plus percentage for long-running sections.
TOTAL_STEPS=8
STEP=0

progress_bar() {
    pf_bar_pct="$1"
    pf_bar_label="$2"
    pf_bar_filled=$((pf_bar_pct / 5))
    pf_bar=""
    pf_bar_i=0
    while [ "$pf_bar_i" -lt 20 ]; do
        if [ "$pf_bar_i" -lt "$pf_bar_filled" ]; then
            pf_bar="${pf_bar}#"
        else
            pf_bar="${pf_bar}."
        fi
        pf_bar_i=$((pf_bar_i + 1))
    done
    printf '\r[%s] %3d%% %s' "$pf_bar" "$pf_bar_pct" "$pf_bar_label"
}

begin_step() {
    STEP=$((STEP + 1))
    pf_step_pct=$((STEP * 100 / TOTAL_STEPS))
    printf '\n[%3d%%] (%d/%d) %s\n' "$pf_step_pct" "$STEP" "$TOTAL_STEPS" "$1"
}

end_step() {
    progress_bar 100 "$1"
    printf '\n'
}

# --- Defaults and arguments --------------------------------------------------

if [ -z "${HOME:-}" ]; then
    HOME="/data/data/com.termux/files/home"
    export HOME
fi

FORCE=0
PF_ADDR="${POCKETFORGE_ADDR:-:8080}"
MEMLIMIT="${GOMEMLIMIT:-200MiB}"
DATA_DIR="${POCKETFORGE_DATA_DIR:-$HOME/pocketforge/data}"

while [ $# -gt 0 ]; do
    case "$1" in
        --force)
            FORCE=1
            shift
            ;;
        --addr)
            if [ $# -lt 2 ]; then
                printf '%s\n' "error: --addr requires an argument" >&2
                exit 2
            fi
            PF_ADDR="$2"
            shift 2
            ;;
        --addr=*)
            PF_ADDR="${1#--addr=}"
            shift
            ;;
        --memlimit)
            if [ $# -lt 2 ]; then
                printf '%s\n' "error: --memlimit requires an argument" >&2
                exit 2
            fi
            MEMLIMIT="$2"
            shift 2
            ;;
        --memlimit=*)
            MEMLIMIT="${1#--memlimit=}"
            shift
            ;;
        --data-dir)
            if [ $# -lt 2 ]; then
                printf '%s\n' "error: --data-dir requires an argument" >&2
                exit 2
            fi
            DATA_DIR="$2"
            shift 2
            ;;
        --data-dir=*)
            DATA_DIR="${1#--data-dir=}"
            shift
            ;;
        -h|--help|help)
            usage
            exit 0
            ;;
        *)
            printf 'error: unknown argument: %s\n' "$1" >&2
            usage >&2
            exit 2
            ;;
    esac
done

# A quoted "~/..." or '$HOME/...' in --data-dir / POCKETFORGE_DATA_DIR is not
# expanded by the shell, so expand a leading ~ or $HOME/ ourselves.
case "$DATA_DIR" in
    "~") DATA_DIR="$HOME" ;;
    "~/"*) DATA_DIR="$HOME/${DATA_DIR#\~/}" ;;
    '$HOME') DATA_DIR="$HOME" ;;
    '$HOME/'*) DATA_DIR="$HOME/${DATA_DIR#\$HOME/}" ;;
esac

# Work out the project directory. Normal case: this file lives in
# <project>/scripts/, so the project is its parent. If it was pasted/copied
# into the project root (or read from stdin), the project is $PWD.
pf_script_dir="."
case "$0" in
    */*) pf_script_dir=$(dirname -- "$0") ;;
esac
pf_script_abs=""
if [ -d "$pf_script_dir" ]; then
    pf_script_abs=$(CDPATH= cd -- "$pf_script_dir" 2>/dev/null && pwd || true)
fi
PROJECT_DIR="$PWD"
case "$pf_script_abs" in
    */scripts)
        PROJECT_DIR=$(dirname -- "$pf_script_abs")
        ;;
    "")
        PROJECT_DIR="$PWD"
        ;;
    *)
        if [ -f "$PWD/go.mod" ]; then
            PROJECT_DIR="$PWD"
        else
            PROJECT_DIR="$pf_script_abs"
        fi
        ;;
esac

# --- Step 1: detect Termux, refuse /sdcard -----------------------------------

begin_step "Detecting Termux and checking project location"

IS_TERMUX=0
if [ -n "${TERMUX_VERSION:-}" ]; then
    IS_TERMUX=1
fi
case "${PREFIX:-}" in
    *com.termux*) IS_TERMUX=1 ;;
esac
case "$HOME" in
    *com.termux*) IS_TERMUX=1 ;;
esac

if [ "$IS_TERMUX" -eq 0 ] && [ "$FORCE" -eq 0 ]; then
    printf '%s\n' "ERROR: this installer must run in Termux on the phone." >&2
    printf '%s\n' "Detected neither TERMUX_VERSION nor a \$PREFIX containing com.termux." >&2
    printf '%s\n' "Open Termux, then run:" >&2
    printf '%s\n' "  cd ~/pocketforge" >&2
    printf '%s\n' "  chmod +x scripts/install-termux.sh scripts/selfhost-launch.sh scripts/pocketforge.run" >&2
    printf '%s\n' "  ./scripts/install-termux.sh" >&2
    printf '%s\n' "Desktop test only (skips pkg): sh scripts/install-termux.sh --force" >&2
    exit 1
fi

if [ "$IS_TERMUX" -eq 0 ]; then
    printf '%s\n' "WARNING: not detected as Termux; --force given, continuing for desktop testing (pkg steps skipped)." >&2
    PREFIX="${PREFIX:-$HOME/.local}"
else
    PREFIX="${PREFIX:-/data/data/com.termux/files/usr}"
fi
export PREFIX

pf_under_sdcard=0
case "$PWD" in
    /sdcard|/sdcard/*|/storage/emulated/*|/mnt/sdcard/*) pf_under_sdcard=1 ;;
esac
case "$PROJECT_DIR" in
    /sdcard|/sdcard/*|/storage/emulated/*|/mnt/sdcard/*) pf_under_sdcard=1 ;;
esac
if [ "$pf_under_sdcard" -eq 1 ]; then
    if [ "$FORCE" -eq 0 ]; then
        printf '%s\n' "ERROR: PocketForge must live in Termux home (~), NEVER /sdcard." >&2
        printf '%s\n' "Shared storage breaks symlinks, exec permission and file locking (sqlite)." >&2
        printf '%s\n' "Move the project, e.g.:" >&2
        printf '%s\n' "  cp -a /sdcard/pocketforge ~/pocketforge   # or clone fresh into ~" >&2
        printf '%s\n' "  cd ~/pocketforge && ./scripts/install-termux.sh" >&2
        exit 1
    fi
    printf '%s\n' "WARNING: project is under /sdcard; --force given, continuing (desktop testing only)." >&2
fi

if [ "$PROJECT_DIR" != "$HOME/pocketforge" ]; then
    printf 'WARNING: project dir is %s (expected %s/pocketforge). Continuing; runit service still starts it from ~/pocketforge.\n' "$PROJECT_DIR" "$HOME"
fi

if [ ! -f "$PROJECT_DIR/go.mod" ]; then
    printf 'ERROR: no go.mod in %s -- run this from the PocketForge checkout root.\n' "$PROJECT_DIR" >&2
    printf '%s\n' "Expected layout: ~/pocketforge/go.mod and ~/pocketforge/scripts/install-termux.sh" >&2
    exit 1
fi

if [ ! -f "$PROJECT_DIR/scripts/selfhost-launch.sh" ]; then
    if [ -f "$PWD/scripts/selfhost-launch.sh" ]; then
        PROJECT_DIR="$PWD"
    else
        printf 'ERROR: %s/scripts/selfhost-launch.sh not found.\n' "$PROJECT_DIR" >&2
        printf '%s\n' "This installer installs that file as git-start; run it from a full checkout." >&2
        exit 1
    fi
fi

printf 'Termux: %s  PREFIX: %s\n' "$IS_TERMUX" "$PREFIX"
printf 'Project: %s\n' "$PROJECT_DIR"
end_step "environment OK"

# --- Step 2: packages ---------------------------------------------------------

begin_step "Installing packages if needed (git golang termux-services, wake-lock)"

if [ "$IS_TERMUX" -eq 1 ]; then
    if ! command -v pkg >/dev/null 2>&1; then
        printf '%s\n' "ERROR: pkg not found. This does not look like a Termux environment; install Termux and rerun." >&2
        exit 1
    fi

    pf_need_pkg=0
    command -v git >/dev/null 2>&1 || pf_need_pkg=1
    command -v go >/dev/null 2>&1 || pf_need_pkg=1
    command -v sv >/dev/null 2>&1 || pf_need_pkg=1

    if [ "$pf_need_pkg" -eq 1 ]; then
        progress_bar 50 "pkg install -y git golang termux-services"
        printf '\n'
        pkg install -y git golang termux-services
    else
        printf '%s\n' "git, go (golang) and sv (termux-services) already available; skipping pkg install."
    fi

    progress_bar 75 "wake-lock (optional)"
    printf '\n'
    if command -v termux-wake-lock >/dev/null 2>&1 || command -v wake-lock >/dev/null 2>&1; then
        printf '%s\n' "wake-lock binary already available."
    else
        # termux-wake-lock is provided by termux-api. Optional: never fatal.
        pkg install -y termux-api || printf '%s\n' "WARNING: optional termux-api install failed; wake lock will be skipped at runtime." >&2
        if ! command -v termux-wake-lock >/dev/null 2>&1 && ! command -v wake-lock >/dev/null 2>&1; then
            pkg install -y wake-lock || printf '%s\n' "WARNING: optional wake-lock package not available; wake lock will be skipped at runtime." >&2
        fi
    fi
else
    printf '%s\n' "Skipping pkg install (not Termux / --force desktop test)."
fi
end_step "packages ready"

# --- Step 3: build ------------------------------------------------------------

begin_step "Building pocketforge (CGO_ENABLED=0, pure-Go build for an 8 GB phone)"

if ! command -v go >/dev/null 2>&1; then
    printf '%s\n' "ERROR: go not found, cannot build pocketforge." >&2
    printf '%s\n' "In Termux run:  pkg install golang" >&2
    printf '%s\n' "then rerun:    ./scripts/install-termux.sh" >&2
    exit 1
fi

# Stop a supervised instance first so the linker can replace the binary.
if command -v sv >/dev/null 2>&1 && [ -f "$PREFIX/var/service/pocketforge/run" ]; then
    sv down pocketforge >/dev/null 2>&1 || true
fi

progress_bar 50 "go build -trimpath -ldflags=-s -w -o pocketforge ."
printf '\n'
(
    cd "$PROJECT_DIR" || exit 1
    CGO_ENABLED=0 GOMEMLIMIT="$MEMLIMIT" go build -trimpath -ldflags="-s -w" -o pocketforge .
)

if [ ! -x "$PROJECT_DIR/pocketforge" ]; then
    printf 'ERROR: build did not produce executable %s/pocketforge\n' "$PROJECT_DIR" >&2
    exit 1
fi
printf 'Built %s/pocketforge\n' "$PROJECT_DIR"
end_step "build done"

# --- Step 4: directories -------------------------------------------------------

begin_step "Creating data and config directories"

mkdir -p "$DATA_DIR"
mkdir -p "$HOME/.config/selfhost/logs"
mkdir -p "$PREFIX/bin"
mkdir -p "$PREFIX/var/service/pocketforge"

printf 'Data dir: %s\n' "$DATA_DIR"
printf 'Config:   %s/.config/selfhost/\n' "$HOME"
end_step "directories ready"

# --- Step 5: runit service -----------------------------------------------------

begin_step "Installing runit service ($PREFIX/var/service/pocketforge/run)"

SERVICE_DIR="$PREFIX/var/service/pocketforge"
mkdir -p "$SERVICE_DIR"

if [ -f "$PROJECT_DIR/scripts/pocketforge.run" ]; then
    cp "$PROJECT_DIR/scripts/pocketforge.run" "$SERVICE_DIR/run"
    printf 'Copied scripts/pocketforge.run -> %s/run\n' "$SERVICE_DIR"
elif [ -f "$PWD/scripts/pocketforge.run" ]; then
    cp "$PWD/scripts/pocketforge.run" "$SERVICE_DIR/run"
    printf 'Copied %s/scripts/pocketforge.run -> %s/run\n' "$PWD" "$SERVICE_DIR"
else
    printf '%s\n' "WARNING: scripts/pocketforge.run not found; generating embedded run script."
    cat >"$SERVICE_DIR/run" <<'PF_RUN_EOF'
#!/data/data/com.termux/files/usr/bin/sh
# shellcheck shell=sh
# PocketForge -- runit run script (generated by install-termux.sh).
# runit restarts this script if pocketforge exits; exec, no retry loop.
HOME="${HOME:-/data/data/com.termux/files/home}"
export HOME
PREFIX="${PREFIX:-/data/data/com.termux/files/usr}"
PATH="$PREFIX/bin:${PATH:-/system/bin}"
export PREFIX PATH
if command -v termux-wake-lock >/dev/null 2>&1; then
    termux-wake-lock >/dev/null 2>&1 || true
elif command -v wake-lock >/dev/null 2>&1; then
    wake-lock >/dev/null 2>&1 || true
fi
cd ~/pocketforge || exit 1
export GOMEMLIMIT="${GOMEMLIMIT:-200MiB}"
export POCKETFORGE_DATA_DIR="${POCKETFORGE_DATA_DIR:-$HOME/pocketforge/data}"
export POCKETFORGE_ADDR="${POCKETFORGE_ADDR:-:8080}"
mkdir -p "$POCKETFORGE_DATA_DIR" || true
exec ./pocketforge
PF_RUN_EOF
fi

chmod +x "$SERVICE_DIR/run"
end_step "runit service installed"

# --- Step 6: generic launcher git-start / git-s --------------------------------

begin_step "Installing generic launcher as git-start / git-s"

LAUNCHER_SRC="$PROJECT_DIR/scripts/selfhost-launch.sh"
if [ ! -f "$LAUNCHER_SRC" ]; then
    LAUNCHER_SRC="$PWD/scripts/selfhost-launch.sh"
fi
if [ ! -f "$LAUNCHER_SRC" ]; then
    printf '%s\n' "ERROR: cannot find scripts/selfhost-launch.sh to install as git-start." >&2
    printf 'Looked in: %s/scripts/selfhost-launch.sh and %s/scripts/selfhost-launch.sh\n' "$PROJECT_DIR" "$PWD" >&2
    exit 1
fi

cp "$LAUNCHER_SRC" "$PREFIX/bin/git-start"
chmod +x "$PREFIX/bin/git-start"
# git-s is the same launcher via symlink: status-if-running else start.
# The symlink target is relative, so it resolves inside $PREFIX/bin.
ln -sf git-start "$PREFIX/bin/git-s"

printf 'Launcher: %s/bin/git-start\n' "$PREFIX"
printf 'Shortcut: %s/bin/git-s -> git-start\n' "$PREFIX"
end_step "launcher installed"

# --- Step 7: registry + sv-enable ----------------------------------------------

begin_step "Registering pocketforge and enabling the service"

SERVICES_FILE="${SELFHOST_SERVICES_FILE:-$HOME/.config/selfhost/services.conf}"
pf_registry_dir="."
case "$SERVICES_FILE" in
    */*) pf_registry_dir="${SERVICES_FILE%/*}" ;;
esac
if [ -z "$pf_registry_dir" ]; then
    pf_registry_dir="/"
fi
mkdir -p "$pf_registry_dir"
mkdir -p "$HOME/.config/selfhost/logs"

pf_registry_tmp="$pf_registry_dir/.services.conf.tmp.$$"
if [ -f "$SERVICES_FILE" ]; then
    awk -F'|' -v n="pocketforge" '$1 != n' "$SERVICES_FILE" >"$pf_registry_tmp"
else
    : >"$pf_registry_tmp"
fi
printf '%s|%s|%s|%s|%s\n' "pocketforge" "$PROJECT_DIR" "./pocketforge" "$PF_ADDR" "$MEMLIMIT" >>"$pf_registry_tmp"
mv "$pf_registry_tmp" "$SERVICES_FILE"
chmod 644 "$SERVICES_FILE" 2>/dev/null || true

printf 'Registry: %s\n' "$SERVICES_FILE"
printf '%s\n' "  pocketforge|$PROJECT_DIR|./pocketforge|$PF_ADDR|$MEMLIMIT"

# Optional wake lock now that everything is installed; never fatal.
if command -v termux-wake-lock >/dev/null 2>&1; then
    termux-wake-lock >/dev/null 2>&1 || true
elif command -v wake-lock >/dev/null 2>&1; then
    wake-lock >/dev/null 2>&1 || true
fi

if [ "$IS_TERMUX" -eq 1 ] && command -v sv-enable >/dev/null 2>&1; then
    printf '%s\n' "Running: sv-enable pocketforge"
    sv-enable pocketforge || printf '%s\n' "WARNING: sv-enable pocketforge failed; start the service later with: git-start pocketforge" >&2
else
    printf '%s\n' "NOTE: sv-enable not available (termux-services missing, or desktop --force test); git-start will use its nohup fallback if pocketforge is not supervised."
fi

if command -v sv >/dev/null 2>&1; then
    if sv up pocketforge >/dev/null 2>&1; then
        printf '%s\n' "Started via runit: sv up pocketforge"
    else
        printf '%s\n' "NOTE: sv up pocketforge did not succeed yet (runsvdir may not be running in this fresh Termux session)."
        printf '%s\n' "Start it with: runsvdir-start  (from termux-services), then: sv up pocketforge  -- or simply: git-start pocketforge"
    fi
fi

end_step "pocketforge registered"

# --- Step 8: verify + final instructions ---------------------------------------

begin_step "Verifying installation"

printf 'Binary:  %s/pocketforge\n' "$PROJECT_DIR"
printf 'Service: %s/run\n' "$SERVICE_DIR"
printf 'Data:    %s\n' "$DATA_DIR"

if [ -x "$PREFIX/bin/git-start" ]; then
    printf '%s\n' "Launcher check (git-start list):"
    sh "$PREFIX/bin/git-start" list || true
else
    printf 'WARNING: %s/bin/git-start is not executable.\n' "$PREFIX" >&2
fi

if command -v sv >/dev/null 2>&1; then
    printf '%s\n' "sv status pocketforge:"
    sv status pocketforge || true
fi

end_step "verification done"

progress_bar 100 "PocketForge installed"
printf '\n'
printf '\n==== PocketForge installed ====\n'
printf '\nNext steps:\n'
printf '%s\n' "  1. Start it:      git-start pocketforge        # or just: git-start"
printf '%s\n' "     Shortcut:      git-s                       # status if running, else start"
printf '%s\n' "     Runit only:    sv up pocketforge"
printf '%s\n' "  2. Check status:  git-start status pocketforge"
printf '%s\n' "                    sv status pocketforge"
printf '%s\n' "     All services:  git-start list"
printf '  3. Open in your browser (same Wi-Fi/LAN): http://<phone-ip>:8080\n'
printf '     Listen address: %s   Phone IP: run '\''ip addr show wlan0'\'' on the phone and use its inet address.\n' "$PF_ADDR"
printf '%s\n' "  4. The first registered user = admin: register the first account in the"
printf '%s\n' "     browser, and it becomes the administrator. Create normal users after that."
printf '\nPaths:\n'
printf '  * Binary:       %s/pocketforge\n' "$PROJECT_DIR"
printf '  * Data:         %s   (default: ~/pocketforge/data)\n' "$DATA_DIR"
printf '  * Registry:     %s   (override: SELFHOST_SERVICES_FILE)\n' "$SERVICES_FILE"
printf '  * Runit:        %s/var/service/pocketforge/run , supervise state in %s/var/service/pocketforge/supervise/\n' "$PREFIX" "$PREFIX"
# Logs live under $PREFIX/var/log/ (Termux runsvdir) and, with a log service,
# $PREFIX/var/service/pocketforge/log/; supervise/control state is in
# $PREFIX/var/service/pocketforge/supervise/.
printf '  * Logs:         runit/supervise output under %s/var/log/ (Termux runsvdir) and the service log dir if configured;\n' "$PREFIX"
printf '                  direct/nohup log: %s/.config/selfhost/logs/pocketforge.log\n' "$HOME"
printf '\nIf sv says the service is not supervised yet:\n'
printf '%s\n' "  runsvdir-start            # starts Termux runsvdir (termux-services)"
printf '%s\n' "  sv up pocketforge         # or: git-start pocketforge"
printf '\nUpdates:  git pull in ~/pocketforge, then rerun ./scripts/install-termux.sh'
printf '%s\n' "Keep the project in Termux home (~), NEVER on /sdcard."
printf '\nDone.\n'
