package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/ArulGandhi/devcontainer-mcp/internal/machine"
	"github.com/ArulGandhi/devcontainer-mcp/internal/runner"
)

// hostConfig is /var/lib/combo/host.json, written by host-setup.
type hostConfig struct {
	Agents []string `json:"agents"`
	Admins []string `json:"admins"`
}

func loadHostConfig() (hostConfig, error) {
	var c hostConfig
	raw, err := os.ReadFile(filepath.Join(stateDir(), "host.json"))
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(raw, &c)
}

// savedAgents is the agent list from host-setup, or the default pair.
func savedAgents() []string {
	if c, err := loadHostConfig(); err == nil && len(c.Agents) > 0 {
		return c.Agents
	}
	return []string{"claude", "codex"}
}

const sudoersFile = `# Written by combo host-setup. The combo service runs each agent's commands as that agent's user.
Defaults:combo !use_pty, !requiretty, !lecture, !syslog
combo ALL=(%combo-agents) NOPASSWD: ALL
`

const unitFile = `# Written by combo host-setup.
[Unit]
Description=combo: multi-agent workspace
After=network-online.target tailscaled.service
Wants=network-online.target

[Service]
User=combo
Group=combo
Environment=COMBO_HOME=/var/lib/combo
Environment=COMBO_RUN=/run/combo
ExecStart=/usr/local/bin/combo up -interactive=false
Restart=always
RestartSec=3
# combo makes one cgroup per agent under its own, with the -memory/-swap/-cpus limits.
Delegate=yes
# Everything (combo and every agent) together; the rest of the 1GB stays for the system.
MemoryMax=%s
OOMPolicy=continue
RuntimeDirectory=combo
RuntimeDirectoryMode=0755
UMask=0027

[Install]
WantedBy=multi-user.target
`

// hostSetupCmd prepares a small Linux server (Ubuntu/Debian) to run combo as a system service: users,
// sudo rule, memory tuning (zram + swap), packages and the unit. It is safe to run again; it only adds.
func hostSetupCmd(args []string) error {
	fs := flag.NewFlagSet("host-setup", flag.ContinueOnError)
	agents := fs.String("agents", "", "agents to add (comma-separated); existing ones are kept (default claude,codex on first run)")
	admin := fs.String("admin", os.Getenv("SUDO_USER"), "user allowed to run combo approve/status")
	swapSize := fs.String("swapfile", "1G", `size of a /swapfile to add when the machine has no disk swap at all ("0" to skip); existing swap is left alone`)
	memMax := fs.String("service-memory", "400M", "memory cap for combo and all agents together")
	noStart := fs.Bool("no-start", false, "write everything but do not (re)start the service")
	tools := fs.Bool("compute-tools", true, "install the kaggle, colab (google-colab-cli) and gh CLIs for `combo compute`")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("host-setup changes the system; run it with sudo")
	}
	cfg, _ := loadHostConfig()
	add := cfg.Agents
	if *agents == "" && len(add) == 0 {
		*agents = "claude,codex"
	}
	for _, a := range strings.Split(*agents, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		if !agentName.MatchString(a) || a == "all" || a == "owner" {
			return fmt.Errorf("agent name %q: lower-case letters, digits and -, starting with a letter", a)
		}
		if !slices.Contains(add, a) {
			add = append(add, a)
		}
	}
	cfg.Agents = add
	if *admin != "" && *admin != "root" && !slices.Contains(cfg.Admins, *admin) {
		cfg.Admins = append(cfg.Admins, *admin)
	}

	step := func(what string) { fmt.Fprintf(os.Stderr, "==> %s\n", what) }
	step("packages")
	if _, err := exec.LookPath("apt-get"); err == nil {
		if err := sh("DEBIAN_FRONTEND=noninteractive apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git curl unzip sudo python3 zram-tools acl poppler-utils >/dev/null"); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(os.Stderr, "    no apt-get: install git, curl, unzip, sudo, python3 and zram yourself")
	}
	if _, err := os.Stat("/usr/local/bin/bun"); err != nil {
		step("bun")
		if err := sh("curl -fsSL https://bun.sh/install | BUN_INSTALL=/usr/local bash >/dev/null"); err != nil {
			return err
		}
	}

	if *tools {
		step("compute CLIs: kaggle, colab, gh")
		script := `set -e
command -v gh >/dev/null || DEBIAN_FRONTEND=noninteractive apt-get install -y -qq gh >/dev/null || true
command -v pipx >/dev/null || DEBIAN_FRONTEND=noninteractive apt-get install -y -qq pipx >/dev/null
# pipx (pip) uses the system resolver; uv's own resolver timed out on hosts with broken IPv6.
export PIPX_HOME=/opt/combo/pipx PIPX_BIN_DIR=/usr/local/bin
command -v kaggle >/dev/null || { pipx install --quiet kaggle && pipx inject --quiet kaggle six; }
command -v colab >/dev/null || pipx install --quiet google-colab-cli`
		if err := sh(script); err != nil {
			fmt.Fprintf(os.Stderr, "    could not install every compute CLI (%v); combo works without them\n", err)
		}
	}

	// Agents run `box` from their shell to use their boxes; it is the combo binary under another name.
	_ = os.Remove("/usr/local/bin/box")
	if err := os.Symlink("/usr/local/bin/combo", "/usr/local/bin/box"); err != nil {
		fmt.Fprintf(os.Stderr, "    could not link /usr/local/bin/box: %v\n", err)
	}

	step("memory: zram, swap, sysctl, journald")
	if _, err := os.Stat("/etc/default/zramswap"); err == nil {
		if err := os.WriteFile("/etc/default/zramswap", []byte("# combo host-setup\nALGO=zstd\nPERCENT=100\nPRIORITY=100\n"), 0o644); err != nil {
			return err
		}
		_ = sh("systemctl enable --now zramswap >/dev/null 2>&1; systemctl restart zramswap")
	}
	if *swapSize != "0" && !hasDiskSwap() {
		if _, err := os.Stat("/swapfile"); err != nil {
			if err := sh(fmt.Sprintf("fallocate -l %s /swapfile && chmod 600 /swapfile && mkswap /swapfile >/dev/null && swapon -p 10 /swapfile && (grep -q '^/swapfile' /etc/fstab || echo '/swapfile none swap sw,pri=10 0 0' >> /etc/fstab)", *swapSize)); err != nil {
				return err
			}
		}
	}
	if err := os.WriteFile("/etc/sysctl.d/90-combo.conf", []byte("# combo host-setup: zram makes swapping cheap\nvm.swappiness=100\nvm.page-cluster=0\n"), 0o644); err != nil {
		return err
	}
	_ = sh("sysctl -q --system")
	_ = os.MkdirAll("/etc/systemd/journald.conf.d", 0o755)
	if err := os.WriteFile("/etc/systemd/journald.conf.d/combo.conf", []byte("[Journal]\nSystemMaxUse=50M\n"), 0o644); err != nil {
		return err
	}
	_ = sh("systemctl restart systemd-journald")

	step("users")
	if _, err := user.Lookup("combo"); err != nil {
		if err := run("useradd", "--system", "--home-dir", systemStateDir, "--shell", "/usr/sbin/nologin", "--user-group", "combo"); err != nil {
			return err
		}
	}
	if _, err := user.LookupGroup("combo-agents"); err != nil {
		if err := run("groupadd", "--system", "combo-agents"); err != nil {
			return err
		}
	}
	for _, a := range cfg.Agents {
		name := machine.User(a)
		if _, err := user.Lookup(name); err != nil {
			if err := run("useradd", "--create-home", "--home-dir", "/home/"+name, "--shell", "/bin/bash", "--user-group", "--groups", "combo-agents", name); err != nil {
				return err
			}
		}
		if err := os.Chmod("/home/"+name, 0o700); err != nil {
			return err
		}
		if err := run("usermod", "-aG", name, "combo"); err != nil {
			return err
		}
	}
	for _, a := range cfg.Admins {
		if err := run("usermod", "-aG", "combo", a); err != nil {
			return err
		}
	}
	if err := os.WriteFile("/etc/sudoers.d/combo.tmp", []byte(sudoersFile), 0o440); err != nil {
		return err
	}
	if err := run("visudo", "-cqf", "/etc/sudoers.d/combo.tmp"); err != nil {
		os.Remove("/etc/sudoers.d/combo.tmp")
		return err
	}
	if err := os.Rename("/etc/sudoers.d/combo.tmp", "/etc/sudoers.d/combo"); err != nil {
		return err
	}

	step("no containers for agents")
	if err := restrictContainers(cfg.Agents); err != nil {
		fmt.Fprintf(os.Stderr, "    could not keep agents away from podman: %v\n", err)
	}

	step("state and service")
	if err := os.MkdirAll(systemStateDir, 0o750); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(filepath.Join(systemStateDir, "host.json"), raw, 0o640); err != nil {
		return err
	}
	if err := sh("chown -R combo:combo " + systemStateDir + " && chmod 750 " + systemStateDir); err != nil {
		return err
	}
	if err := installSelf("/usr/local/bin/combo"); err != nil {
		return err
	}
	if _, err := exec.LookPath("tailscale"); err == nil {
		_ = run("tailscale", "set", "--operator=combo")
	}
	if err := os.WriteFile("/etc/systemd/system/combo.service", []byte(fmt.Sprintf(unitFile, *memMax)), 0o644); err != nil {
		return err
	}
	if *noStart {
		return sh("systemctl daemon-reload")
	}
	if err := sh("systemctl daemon-reload && systemctl enable combo >/dev/null 2>&1 && systemctl restart combo"); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, `
combo runs as a service with agents: %s
  logs and connect info   journalctl -u combo -f      (or: combo status)
  approve a login         combo approve               (log out and in once so your user is in group "combo")
  add an agent            sudo combo host-setup -agents NAME
`, strings.Join(cfg.Agents, ", "))
	return nil
}

func installSelf(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	if src, _ = filepath.EvalSymlinks(src); src == dst {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func run(name string, args ...string) error {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func sh(script string) error {
	cmd := exec.Command("sh", "-c", script)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", script, err)
	}
	return nil
}

// cgexecCmd is internal: `combo cgexec DIR -- CMD...` joins the cgroup, then becomes CMD. The runner uses it
// so a command is inside its agent's limits from its first instruction.
func cgexecCmd(args []string) error {
	if len(args) < 3 || args[1] != "--" {
		return errors.New("usage: combo cgexec DIR -- CMD...")
	}
	if err := runner.JoinCgroup(args[0]); err != nil {
		fmt.Fprintf(os.Stderr, "combo: agent limits not applied: %v\n", err)
	}
	path, err := exec.LookPath(args[2])
	if err != nil {
		return err
	}
	return syscall.Exec(path, args[2:], os.Environ())
}

// hasDiskSwap reports whether any swap other than zram is active.
func hasDiskSwap() bool {
	raw, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n")[1:] {
		if f := strings.Fields(line); len(f) > 0 && !strings.HasPrefix(f[0], "/dev/zram") {
			return true
		}
	}
	return false
}

// containerTools are the programs agents must not run on the instance: it is too small, and containers
// belong on boxes. The owner keeps using them (e.g. for their own services).
var containerTools = []string{"podman", "buildah", "skopeo", "podman-compose", "docker", "crun", "runc", "conmon", "newuidmap", "newgidmap", "slirp4netns", "pasta"}

// restrictContainers denies the combo-agents group execute access to container tools (a file ACL, so
// nobody else is affected) and removes the agents' subordinate ID ranges, which rootless containers need.
func restrictContainers(agents []string) error {
	if _, err := exec.LookPath("setfacl"); err != nil {
		return errors.New("setfacl is missing (apt install acl)")
	}
	for _, t := range containerTools {
		p, err := exec.LookPath(t)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		if err := run("setfacl", "-m", "g:combo-agents:---", p); err != nil {
			return err
		}
	}
	for _, a := range agents {
		for _, f := range []string{"/etc/subuid", "/etc/subgid"} {
			_ = sh(fmt.Sprintf("sed -i '/^%s:/d' %s", machine.User(a), f))
		}
	}
	return nil
}
