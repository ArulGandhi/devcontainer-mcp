// combo runs a multi-agent workspace: each agent (Claude, Codex, ...) connects over MCP, gets its own machine,
// a mailbox to the others, a shared git hub, and any number of remote boxes to spread work over.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
)

var version = ""

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

const usage = `combo: one workspace for several AI agents, their machines and their boxes.

Instance (the machine the agents connect to):
  combo up                  start everything and print how to connect (approve logins right in this terminal)
  combo approve [CODE]      approve a waiting login or box (no code: list what is waiting)
  combo deny CODE           refuse one
  combo status              agents, boxes, jobs and waiting approvals
  combo boxes rm AGENT/BOX  remove a box
  combo revoke AGENT|browsers|all   log clients out (they must be approved again)
  combo say AGENT|all MSG   message agents (they see it with wait()/inbox(); their replies to "owner" print in combo up)
  sudo combo host-setup     make this server a combo host: a system service, one unix user per agent,
                            zram/swap tuning for small VMs (-agents NAME adds an agent)
  sudo combo compute setup kaggle|colab|codespaces ...   give agents outside compute (keys stay on the instance)
  combo service install     run "combo up" in the background at boot (systemd user service; no sudo)

Box (any other machine with podman):
  curl -fsSL https://INSTANCE/join/AGENT | sh      the easy way: install, join, start
  combo box join URL -agent A [-count N]           join (prints a code to approve on the instance)
  combo box run                                    serve tasks in the foreground
  combo box service                                run in the background at boot
  combo box status                                 what this machine runs

  combo version
Run any command with -h for its flags.`

func main() {
	// Installed as /usr/local/bin/box too: agents use it from their shell to run work on their boxes.
	if filepath.Base(os.Args[0]) == "box" {
		if err := boxClient(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "box:", err)
			os.Exit(1)
		}
		return
	}
	args := os.Args[1:]
	cmd := "up"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	ctx := context.Background()
	var err error
	switch cmd {
	case "up":
		err = up(ctx, args)
	case "approve":
		err = approveCmd(args, true)
	case "deny":
		err = approveCmd(args, false)
	case "status":
		err = statusCmd(args)
	case "boxes":
		err = boxesCmd(args)
	case "say":
		err = sayCmd(args)
	case "revoke":
		err = revokeCmd(args)
	case "service":
		err = serviceCmd(args, "up")
	case "host-setup":
		err = hostSetupCmd(args)
	case "boxctl": // the same as running it as `box`
		err = boxClient(args)
	case "cgexec":
		err = cgexecCmd(args)
	case "compute":
		err = computeCmd(args)
	case "box":
		err = boxCmd(ctx, args)
	case "version", "-version", "--version":
		fmt.Println(buildVersion())
	case "help", "-h", "--help":
		fmt.Println(usage)
	default:
		err = fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "combo: %v\n", err)
		os.Exit(1)
	}
}

// systemStateDir and systemRunDir are where the system service from `combo host-setup` keeps its state.
const (
	systemStateDir = "/var/lib/combo"
	systemRunDir   = "/run/combo"
)

// stateDir holds the instance's secrets, repos and files.
func stateDir() string {
	if d := os.Getenv("COMBO_HOME"); d != "" {
		return d
	}
	if _, err := os.Stat(filepath.Join(systemStateDir, "host.json")); err == nil {
		return systemStateDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".combo"
	}
	return filepath.Join(home, ".combo")
}

// runDir holds the sockets: admin.sock for the owner, AGENT/api.sock for each agent.
func runDir() string {
	if d := os.Getenv("COMBO_RUN"); d != "" {
		return d
	}
	if stateDir() == systemStateDir {
		return systemRunDir
	}
	return filepath.Join(stateDir(), "run")
}

func adminSocket() string { return filepath.Join(runDir(), "admin.sock") }
