#!/usr/bin/env bash
# Build agent-statusline from this checkout and install it to ~/.local/bin.
set -euo pipefail

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Windows (Git Bash / MSYS) needs the .exe on disk; a bare `agent-statusline`
# still resolves to it there, so harness configs and smoke tests stay as they are.
case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe ;; *) EXE= ;; esac
BIN="$SRC/bin/agent-statusline$EXE"
DEST_DIR="$HOME/.local/bin"

usage() {
  cat <<'USAGE'
Usage: install.sh [--dest DIR]

Builds bin/agent-statusline when Go is available, then copies it to
DIR/agent-statusline (default: ~/.local/bin).

Needs Go 1.26+ to build. Without Go, an existing bin/agent-statusline is used.
USAGE
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    --dest) DEST_DIR="$2"; shift 2 ;;
    *) echo "unknown arg: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if command -v go >/dev/null 2>&1; then
  VER="$(git -C "$SRC" describe --tags --always --dirty 2>/dev/null || echo dev)"
  if (cd "$SRC" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$VER" -o "$BIN" .); then
    echo "ok    built $BIN ($VER)"
  elif [[ -x "$BIN" ]]; then
    echo "warn  go build failed; installing the existing $BIN, which may be stale" >&2
  else
    echo "error: go build failed and there is no $BIN" >&2
    exit 1
  fi
elif [[ -x "$BIN" ]]; then
  echo "note  no go on PATH; using the prebuilt $BIN"
else
  echo "error: no go on PATH and no prebuilt $BIN" >&2
  exit 1
fi

if ! "$BIN" --version >/dev/null 2>&1; then
  echo "error: $BIN does not run on this host" >&2
  exit 1
fi

DEST="$DEST_DIR/agent-statusline$EXE"
mkdir -p "$DEST_DIR"
if cmp -s "$BIN" "$DEST"; then
  echo "skip  $DEST (already current)"
else
  # Rename over it: a running --watch keeps its old inode, and the next render of
  # any harness gets the new binary, never a partial one.
  tmp="$(mktemp "$DEST.XXXXXX")"
  install -m 755 "$BIN" "$tmp"
  mv -f "$tmp" "$DEST"
  echo "ok    $DEST"
fi
