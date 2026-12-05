#!/data/data/com.termux/files/usr/bin/sh
# PocketForge — one-copy-paste Termux installer entry point.
# Run inside Termux from your ~/pocketforge checkout:
#   sh install.sh
# It delegates to scripts/install-termux.sh (build + runit service + git-start/git-s).
set -e
DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
exec sh "$DIR/scripts/install-termux.sh" "$@"
