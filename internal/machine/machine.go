// Package machine keeps each agent's own machine on the instance: a podman container on the combo network
// with the agent's socket mounted, its hub credentials, and the repl prelude.
package machine

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ArulGandhi/devcontainer-mcp/internal/hub"
)

//go:embed prelude.ts
var prelude []byte

type Spec struct {
	Podman    string
	Agent     string
	Image     string
	SocketDir string // host directory with the agent's api.sock; mounted at /run/combo
	HubToken  string
	Memory    string
	CPUs      string
}

func Name(agent string) string { return "combo-" + agent }

func podman(ctx context.Context, bin string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("podman %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Ensure creates or starts the machine and (re)applies its setup. A machine built from an older image is
// replaced; its ~/work lives in a volume and survives.
func Ensure(ctx context.Context, s Spec) error {
	if s.Podman == "" {
		s.Podman = "podman"
	}
	if err := os.WriteFile(filepath.Join(s.SocketDir, "prelude.ts"), prelude, 0o644); err != nil {
		return err
	}
	name := Name(s.Agent)
	state, err := podman(ctx, s.Podman, "container", "inspect", "--format", "{{.State.Status}}|{{.Config.Image}}", name)
	state = strings.TrimSpace(state)
	if err == nil && !strings.HasSuffix(state, "|"+s.Image) {
		if _, err := podman(ctx, s.Podman, "rm", "-f", "-t", "0", name); err != nil {
			return err
		}
		err = errors.New("replaced")
	}
	if err != nil {
		args := []string{"run", "--detach", "--name", name, "--hostname", s.Agent, "--network", hub.Network, "--init",
			"--restart=unless-stopped", "--label", "combo=machine", "--security-opt", "no-new-privileges", "--pids-limit", "4096",
			// keep-id makes the container user the host user, so it can use the socket in the 0700 directory.
			"--userns=keep-id:uid=1000,gid=1000",
			// SELinux forbids container_t from connecting to a socket served by a host process, so label
			// separation is off for agent machines (as for podman's own socket). They stay rootless with
			// no-new-privileges; boxes, which run nothing but tasks, keep full labels.
			"--security-opt", "label=disable",
			"--volume", s.SocketDir + ":/run/combo",
			"--volume", name + "-work:/home/dev/work",
			"--env", "COMBO_AGENT=" + s.Agent}
		if s.Memory != "" {
			args = append(args, "--memory", s.Memory)
		}
		if s.CPUs != "" {
			args = append(args, "--cpus", s.CPUs)
		}
		if _, err := podman(ctx, s.Podman, append(args, s.Image)...); err != nil {
			return err
		}
	} else if !strings.HasPrefix(state, "running|") {
		if _, err := podman(ctx, s.Podman, "start", name); err != nil {
			return err
		}
	}
	setup := fmt.Sprintf(`set -e
mkdir -p ~/.config/combo ~/work
umask 077
printf '%%s' "$HUB_TOKEN" > ~/.config/combo/hub-token
git config --global user.name %[1]q
git config --global user.email %[1]q@combo.local
git config --global init.defaultBranch main
git config --global --replace-all url."http://%[1]s:$HUB_TOKEN@combo-hub:3000/".insteadOf http://combo-hub:3000/
printf 'preload = ["/run/combo/prelude.ts"]\n' > ~/bunfig.toml
cp ~/bunfig.toml ~/work/bunfig.toml
`, s.Agent)
	cmd := exec.CommandContext(ctx, s.Podman, "exec", "-i", "--env", "HUB_TOKEN", name, "bash", "-s")
	cmd.Env = append(os.Environ(), "HUB_TOKEN="+s.HubToken)
	cmd.Stdin = strings.NewReader(setup)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("machine %s setup: %v: %s", name, err, out)
	}
	return nil
}
