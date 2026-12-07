#!/bin/sh
# combo installer: curl -fsSL https://raw.githubusercontent.com/ArulGandhi/devcontainer-mcp/combo/install.sh | sh
# Installs the combo binary. On a Linux server with systemd and sudo it then runs `sudo combo host-setup`:
# a system service, one unix user per agent, and memory tuning for small VMs. Elsewhere (or with COMBO_MODE=user)
# it starts `combo up` in this terminal. Set COMBO_NO_START=1 to only install.
set -eu
REPO=ArulGandhi/devcontainer-mcp
say() { printf 'combo: %s\n' "$*" >&2; }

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
if [ "$os" = linux ] && [ "${COMBO_MODE:-}" != user ] && command -v systemctl >/dev/null 2>&1 && command -v sudo >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  say "setting this server up as a combo host (asks for your sudo password)"
  if [ -r /dev/tty ]; then sudo "$bin/combo" host-setup </dev/tty; else sudo "$bin/combo" host-setup; fi
  say "connect info: sudo journalctl -u combo -n 40   (after logging in again: combo status, combo approve)"
  exit 0
fi
say "starting: combo up   (background instead: combo service install)"
if [ -r /dev/tty ]; then exec "$bin/combo" up </dev/tty; else exec "$bin/combo" up; fi
