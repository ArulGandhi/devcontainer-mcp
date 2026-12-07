package main

import (
	"github.com/ArulGandhi/devcontainer-mcp/internal/boxagent"

	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// serviceCmd installs a systemd user unit that runs `combo <sub>` and keeps it running, also after logout
// when lingering can be enabled.
func serviceCmd(args []string, sub string) error {
	if len(args) == 0 || args[0] != "install" {
		return errors.New("usage: combo service install")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemd is not available")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		// sd_booted(3): Codespaces and some containers have a systemctl stub that succeeds and does nothing
		return errors.New("systemd is not running")
	}
	if err := exec.Command("systemctl", "--user", "show-environment").Run(); err != nil {
		return errors.New("no systemd user session")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	unit := "combo"
	desc := "combo instance"
	extra := strings.Join(args[1:], " ")
	if sub == "box run" {
		unit, desc = "combo-box", "combo box worker"
	} else {
		extra = strings.TrimSpace("-interactive=false " + extra)
	}
	pre := ""
	if sub == "box run" {
		c, err := boxagent.Load(boxagent.DefaultPath())
		if err == nil && c.RequireMount != "" {
			pre = "ExecStartPre=/usr/bin/mountpoint -q " + c.RequireMount + "\n"
		}
		if p := os.Getenv("COMBO_BOX_CONFIG"); p != "" && err == nil {
			unit = "combo-box-" + c.Agent
			pre += "Environment=COMBO_BOX_CONFIG=" + p + "\n"
		}
		// Stop only the worker: the containers' conmon processes live in this unit's cgroup, and killing
		// them breaks the containers ("conmon exited prematurely"). They keep running (--restart=always).
		pre += "KillMode=process\nTimeoutStopSec=20\n"
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf(`[Unit]
Description=%s
After=network-online.target
Wants=network-online.target

[Service]
%sExecStart=%s %s %s
Restart=always
RestartSec=5
Environment=PATH=%s

[Install]
WantedBy=default.target
`, desc, pre, exe, sub, extra, os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, unit+".service"), []byte(content), 0o644); err != nil {
		return err
	}
	for _, c := range [][]string{{"--user", "daemon-reload"}, {"--user", "enable", "--now", unit}, {"--user", "restart", unit}} {
		if out, err := exec.Command("systemctl", c...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(c, " "), err, out)
		}
	}
	if user := os.Getenv("USER"); user != "" {
		if err := exec.Command("loginctl", "enable-linger", user).Run(); err != nil {
			fmt.Fprintln(os.Stderr, "combo: could not enable lingering; the service stops when you log out (sudo loginctl enable-linger $USER fixes that)")
		}
	}
	fmt.Fprintf(os.Stderr, "combo: %s.service installed and running (journalctl --user -u %s -f)\n", unit, unit)
	return nil
}
