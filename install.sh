#!/bin/sh
# combo installer: curl -fsSL https://raw.githubusercontent.com/ArulGandhi/devcontainer-mcp/combo/install.sh | sh
# Installs the combo binary to ~/.local/bin and starts `combo up`. Set COMBO_NO_START=1 to only install.
set -eu
REPO=ArulGandhi/devcontainer-mcp
say() { printf 'combo: %s\n' "$*" >&2; }

if ! command -v podman >/dev/null 2>&1; then
  say "podman is required. Install it first:"
  say "  Debian/Ubuntu: sudo apt install podman uidmap   Fedora: sudo dnf install podman   Arch: sudo pacman -S podman"
  exit 1
fi
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) say "unsupported CPU $(uname -m)"; exit 1 ;;
esac
bin="$HOME/.local/bin"
mkdir -p "$bin"
url="https://github.com/$REPO/releases/latest/download/combo-$os-$arch"
if curl -fsSL "$url" -o "$bin/combo.tmp" 2>/dev/null; then
  if curl -fsSL "https://github.com/$REPO/releases/latest/download/SHA256SUMS" -o "$bin/combo.sums" 2>/dev/null; then
    want=$(grep " combo-$os-$arch\$" "$bin/combo.sums" | cut -d' ' -f1)
    got=$( (sha256sum "$bin/combo.tmp" 2>/dev/null || shasum -a 256 "$bin/combo.tmp") | cut -d' ' -f1)
    rm -f "$bin/combo.sums"
    [ -n "$want" ] && [ "$want" != "$got" ] && { rm -f "$bin/combo.tmp"; say "checksum mismatch; not installing"; exit 1; }
  fi
  chmod 755 "$bin/combo.tmp" && mv "$bin/combo.tmp" "$bin/combo"
elif command -v go >/dev/null 2>&1; then
  say "no release build for $os/$arch; building from source with go"
  GOBIN="$bin" go install "github.com/$REPO/cmd/combo@combo"
else
  rm -f "$bin/combo.tmp"
  say "no release build for $os/$arch and no Go toolchain to build one"
  exit 1
fi
say "installed $("$bin/combo" version) to $bin/combo"
case ":$PATH:" in *":$bin:"*) ;; *) say "add $bin to your PATH: export PATH=\"$bin:\$PATH\"" ;; esac
[ "${COMBO_NO_START:-}" = 1 ] && exit 0
say "starting: combo up   (background instead: combo service install)"
if [ -r /dev/tty ]; then exec "$bin/combo" up </dev/tty; else exec "$bin/combo" up; fi
