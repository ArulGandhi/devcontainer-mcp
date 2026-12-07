// Package machine prepares each agent's own workspace on the instance host: its home directory, git
// identity and credentials, and the repl prelude. The agent's commands run there as its own unix user
// (see internal/runner); this package only sets things up through that runner.
package machine

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ArulGandhi/devcontainer-mcp/internal/runner"
)

//go:embed prelude.ts
var prelude []byte

type Spec struct {
	Agent     string
	Runner    runner.Runner
	SocketDir string // directory with the agent's api.sock; prelude.ts is written next to it
	LocalGit  string // git base reachable from this host, e.g. http://127.0.0.1:7777/git/
	PublicGit string // canonical clone prefix used everywhere, e.g. https://host/git/
}

// User is the unix user an agent runs as when `combo host-setup` has created it.
func User(agent string) string { return "combo-" + agent }

// PreludePath is where the agent's prelude lives.
func PreludePath(socketDir string) string { return filepath.Join(socketDir, "prelude.ts") }

// Ensure writes the prelude and (re)applies the agent's home setup.
func Ensure(ctx context.Context, s Spec) error {
	if err := os.WriteFile(PreludePath(s.SocketDir), prelude, 0o644); err != nil {
		return err
	}
	// The service runs with umask 027 and the agent is another user: make the prelude readable explicitly.
	if err := os.Chmod(PreludePath(s.SocketDir), 0o644); err != nil {
		return err
	}
	sock := filepath.Join(s.SocketDir, "api.sock")
	helper := fmt.Sprintf(`!f() { [ "$1" = get ] && curl -fsS --unix-socket %s http://combo/git-credential; }; f`, sock)
	setup := fmt.Sprintf(`set -e
umask 077
mkdir -p "$HOME/work" "$HOME/.config/combo"
git config --global user.name %[1]q
git config --global user.email %[1]q@combo.local
git config --global init.defaultBranch main
git config --global --unset-all url.%[2]q.insteadOf 2>/dev/null || true
git config --global url.%[2]q.insteadOf %[3]q
git config --global --replace-all credential.%[2]q.helper %[4]q
git config --global credential.%[2]q.useHttpPath false
printf 'preload = [%[5]q]\n' > "$HOME/bunfig.toml"
cp "$HOME/bunfig.toml" "$HOME/work/bunfig.toml"
`, s.Agent, s.LocalGit, s.PublicGit, helper, PreludePath(s.SocketDir))
	res, err := s.Runner.Exec(ctx, strings.NewReader(setup), "sh", "-s")
	if err != nil {
		return fmt.Errorf("set up %s: %w", s.Agent, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("set up %s: exit %d: %s", s.Agent, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}
