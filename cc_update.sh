#!/usr/bin/env bash
set -euo pipefail

URL="http://10.10.20.19:3000/cubby/cubcoder/raw/branch/main/dist/cubcoder-linux-amd64"
TMP="$(mktemp)"
DEST="/usr/local/bin/cubcoder"

# Download to a temp file first
wget -O "$TMP" "$URL"

# Sanity check: must be an ELF binary, not a Gitea HTML page
if ! file "$TMP" | grep -q 'ELF'; then
  echo "ERROR: download is not an ELF binary (got: $(file -b "$TMP"))" >&2
  echo "Check the URL — /src/ returns the HTML viewer, use /raw/." >&2
  rm -f "$TMP"
  exit 1
fi

# Remove any stale copy that shadows DEST earlier in PATH
rm -f "$HOME/.local/bin/cubcoder"

sudo install -m 0755 "$TMP" "$DEST"
rm -f "$TMP"

# Verify the binary we just installed (not whatever PATH resolves to)
"$DEST" --version
