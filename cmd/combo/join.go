package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// registerJoin serves the one-line box installer: curl -fsSL URL/join/AGENT | sh
// and the combo binaries it downloads: this instance's own build, plus any in ~/.combo/dl/.
func registerJoin(mux *http.ServeMux, publicURL string, agents []string) {
	mux.HandleFunc("GET /join/{agent}", func(w http.ResponseWriter, r *http.Request) {
		agent := r.PathValue("agent")
		if !slices.Contains(agents, agent) {
			http.Error(w, fmt.Sprintf("echo 'combo: no agent %q here; agents are %s' >&2; exit 1\n", agent, strings.Join(agents, ", ")), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, joinScript, publicURL, agent)
	})
	mux.HandleFunc("GET /join", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/join/"+agents[0], http.StatusFound)
	})
	mux.HandleFunc("GET /dl/{file}", func(w http.ResponseWriter, r *http.Request) {
		file := r.PathValue("file")
		if !dlName.MatchString(file) {
			http.NotFound(w, r)
			return
		}
		path := filepath.Join(stateDir(), "dl", file)
		if file == fmt.Sprintf("combo-%s-%s", runtime.GOOS, runtime.GOARCH) {
			if _, err := os.Stat(path); err != nil {
				path, _ = os.Executable()
			}
		}
		if _, err := os.Stat(path); err != nil {
			// Not built here: the release of the same project has it.
			http.Redirect(w, r, "https://github.com/ArulGandhi/devcontainer-mcp/releases/latest/download/"+file, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, path)
	})
}

var dlName = regexp.MustCompile(`^combo-(linux|darwin)-(amd64|arm64)$`)

const joinScript = `#!/bin/sh
# combo box installer. Usage: curl -fsSL <instance>/join/<agent> | sh [-s -- -count 2 -slots 4]
set -eu
INSTANCE='%s'
AGENT='%s'
say() { printf 'combo: %%s\n' "$*" >&2; }
if ! command -v podman >/dev/null 2>&1; then
  say "podman is required (combo never runs work outside a container). Install it, then run this again:"
  say "  Debian/Ubuntu: sudo apt install podman   Fedora: sudo dnf install podman   Arch: sudo pacman -S podman"
  exit 1
fi
podman info >/dev/null 2>&1 || { say "podman is installed but not working for $(id -un); check 'podman info'"; exit 1; }
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) say "unsupported CPU $(uname -m)"; exit 1 ;;
esac
bin="$HOME/.local/bin"
mkdir -p "$bin"
say "downloading combo ($os/$arch) from $INSTANCE"
curl -fsSL "$INSTANCE/dl/combo-$os-$arch" -o "$bin/combo.tmp" || { say "the instance has no $os/$arch build"; exit 1; }
chmod 755 "$bin/combo.tmp" && mv "$bin/combo.tmp" "$bin/combo"
"$bin/combo" box join "$INSTANCE" -agent "$AGENT" "$@"
if "$bin/combo" box service; then
  say "done: this machine now works for $AGENT and starts again on boot. Logs: journalctl --user -u combo-box* -f"
else
  say "no systemd user session; running in the foreground (Ctrl+C stops)"
  exec "$bin/combo" box run
fi
`
