#!/usr/bin/env bash
# Build agent-statusline in this repo and copy it to ~/.local/bin. Every harness
# installer calls this, so running it directly is only needed after a code change.
#
# A host without Go installs the binary already sitting in bin/: build here, then
# ship platform/statusline with it (bin/ is gitignored, not excluded from a tarball).
set -euo pipefail

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Windows (Git Bash / MSYS) needs the .exe on disk; a bare `agent-statusline`
# still resolves to it there, so harness configs and smoke tests stay as they are.
case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe ;; *) EXE= ;; esac
BIN="$SRC/bin/agent-statusline$EXE"
DEST_DIR="$HOME/.local/bin"

usage() {
  cat <<'EOF'
Usage: install.sh [--dest DIR]

Builds bin/agent-statusline when Go is available, then copies it to
DIR/agent-statusline (default: ~/.local/bin).

Needs Go 1.26+ to build. Without Go, an existing bin/agent-statusline is used.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    --dest) DEST_DIR="$2"; shift 2 ;;
    *) echo "unknown arg: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if command -v go >/dev/null 2>&1; then
  if (cd "$SRC" && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$BIN" .); then
    echo "ok    built $BIN"
  elif [[ -x "$BIN" ]]; then
    echo "warn  go build failed; installing the existing $BIN, which may be stale" >&2
  else
    echo "error: go build failed and there is no $BIN" >&2
    exit 1
  fi
elif [[ -x "$BIN" ]]; then
  echo "note  no go on PATH; using the prebuilt $BIN"
else
  echo "error: no go on PATH and no prebuilt $BIN (build on another host and ship it)" >&2
  exit 1
fi

# A copied bin/ can be for the wrong architecture.
if ! "$BIN" -grok --version >/dev/null 2>&1; then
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
