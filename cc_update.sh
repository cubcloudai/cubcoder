#!/usr/bin/env bash
set -euo pipefail

# Updates the cubcoder executable from the Gitea raw endpoint.
# Redistributable: copy to any Linux machine and run. Overridable via env:
#   CUBCODER_BASE_URL  base raw URL (default points at the build server)
#   CUBCODER_DEST      install path (default /usr/local/bin/cubcoder)
#   CUBCODER_ARCH      override arch detection (amd64|arm64)

BASE_URL="${CUBCODER_BASE_URL:-http://10.10.20.19:3000/cubby/cubcoder/raw/branch/main/dist}"
DEST="${CUBCODER_DEST:-/usr/local/bin/cubcoder}"

# Detect arch unless overridden
if [ -n "${CUBCODER_ARCH:-}" ]; then
  ARCH="$CUBCODER_ARCH"
else
  case "$(uname -m)" in
    x86_64|amd64)        ARCH="amd64" ;;
    aarch64|arm64)       ARCH="arm64" ;;
    *) echo "ERROR: unsupported architecture: $(uname -m)" >&2; exit 1 ;;
  esac
fi

URL="${BASE_URL}/cubcoder-linux-${ARCH}"

# Pick a downloader that's actually installed
if command -v curl >/dev/null 2>&1; then
  DL() { curl -fsSL -o "$1" "$2"; }
elif command -v wget >/dev/null 2>&1; then
  DL() { wget -qO "$1" "$2"; }
else
  echo "ERROR: need curl or wget installed" >&2
  exit 1
fi

TMP="$(mktemp)"
trap 'rm -f "$TMP"' EXIT

echo "Downloading cubcoder (${ARCH}) from ${URL}"
if ! DL "$TMP" "$URL"; then
  echo "ERROR: download failed from $URL" >&2
  exit 1
fi

# Sanity check: must be an ELF binary, not a Gitea HTML page
if command -v file >/dev/null 2>&1; then
  if ! file "$TMP" | grep -q 'ELF'; then
    echo "ERROR: download is not an ELF binary (got: $(file -b "$TMP"))" >&2
    echo "Check the URL — /src/ returns the HTML viewer, use /raw/." >&2
    exit 1
  fi
else
  # No `file` available: check the ELF magic bytes directly
  if [ "$(head -c 4 "$TMP" | od -An -tx1 | tr -d ' \n')" != "7f454c46" ]; then
    echo "ERROR: download is not an ELF binary (bad magic)" >&2
    exit 1
  fi
fi

# Remove any stale copy that shadows DEST earlier in PATH
rm -f "$HOME/.local/bin/cubcoder"

# Install, using sudo only when we can't write the destination ourselves
if [ -w "$(dirname "$DEST")" ]; then
  install -m 0755 "$TMP" "$DEST"
else
  sudo install -m 0755 "$TMP" "$DEST"
fi

# Verify the binary we just installed (not whatever PATH resolves to)
"$DEST" --version
