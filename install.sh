#!/bin/sh
# Installs the gantry engine and runs what you ask it to. This is what install.fleetbase.io serves, and
# it's short on purpose so you can read it first. It installs one program, checks its signature and
# changes nothing else.
#
#   curl -fsSL https://install.fleetbase.io | sudo sh -s -- agent enroll --token TOKEN
#   curl -fsSL https://install.fleetbase.io | sudo sh -s -- install --domain fleet.example.com
set -eu

BASE="https://github.com/fleetbase/gantry/releases/latest/download"
BIN="/usr/local/bin/gantry"

[ "$(id -u)" = "0" ] || { echo "Run this as root, for example with sudo." >&2; exit 1; }
[ "$(uname -s)" = "Linux" ] || { echo "Gantry runs on Linux." >&2; exit 1; }
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  *) echo "Gantry needs an amd64 server for now." >&2; exit 1 ;;
esac
command -v curl >/dev/null || { echo "Please install curl first." >&2; exit 1; }
command -v sha256sum >/dev/null || { echo "Please install sha256sum (coreutils) first." >&2; exit 1; }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
NAME="gantry_linux_$ARCH"
curl -fsSL "$BASE/$NAME" -o "$TMP/$NAME"
curl -fsSL "$BASE/checksums.txt" -o "$TMP/checksums.txt"
(cd "$TMP" && grep " $NAME\$" checksums.txt | sha256sum -c - >/dev/null) || {
  echo "The download doesn't match its checksum, so it wasn't installed." >&2
  exit 1
}
install -m 0755 "$TMP/$NAME" "$BIN"
echo "Installed $("$BIN" version) to $BIN."

[ $# -eq 0 ] || exec "$BIN" "$@"
