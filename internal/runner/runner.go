// Package runner runs an agent's commands. On a container host that is podman exec; on a small VPS it is
// the host itself, as the agent's own unix user, inside the agent's cgroup.
package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/podman"
)

// Result is one command's outcome.
type Result = podman.Result

// Runner runs argv with stdin and returns its output. Cancelling ctx kills everything the call started.
type Runner interface {
	Exec(ctx context.Context, stdin io.Reader, argv ...string) (Result, error)
}

var _ Runner = (*podman.Runner)(nil)

const (
	runIDEnv    = "MCP_RUN_ID"
	killTimeout = 10 * time.Second
	// killScript runs as the same user and kills every process carrying the run's id, including ones
	// that detached with setsid.
	killScript = `for p in /proc/[0-9]*; do
  if tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -qx "MCP_RUN_ID=$1"; then kill -9 "${p#/proc/}" 2>/dev/null; fi
done
rm -f "$HOME/.repl-$1.ts"; true`
)

// Host runs commands on this machine. With User set it goes through `sudo -n -u User`, which the
// one-time `combo host-setup` allows; without, it runs as the current user with its own HOME.
type Host struct {
	User      string   // unix user to run as; empty: the current user
	Home      string   // HOME for the command
	Env       []string // extra KEY=VALUE pairs
	Cgroup    string   // a cgroup v2 directory to run inside; empty: none
	Self      string   // path of the combo binary, which joins the cgroup before exec'ing the command
	MaxOutput int
}

func (h *Host) env(runID string) []string {
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if h.User == "" {
		path = os.Getenv("PATH")
	}
	env := []string{"HOME=" + h.Home, "PATH=" + h.Home + "/.local/bin:" + h.Home + "/.bun/bin:" + path,
		"LANG=C.UTF-8", runIDEnv + "=" + runID}
	if h.User != "" {
		env = append(env, "USER="+h.User, "LOGNAME="+h.User)
	} else if u := os.Getenv("USER"); u != "" {
		env = append(env, "USER="+u)
	}
	return append(env, h.Env...)
}

// command wraps argv: [combo cgexec DIR --] [sudo -n -u USER -- env -i ENV...] argv.
func (h *Host) command(ctx context.Context, env []string, argv []string) *exec.Cmd {
	var full []string
	if h.Cgroup != "" && h.Self != "" {
		full = append(full, h.Self, "cgexec", h.Cgroup, "--")
	}
	if h.User != "" {
		full = append(full, "sudo", "-n", "-u", h.User, "--", "env", "-i")
		full = append(full, env...)
	}
	full = append(full, argv...)
	cmd := exec.CommandContext(ctx, full[0], full[1:]...)
	if h.User == "" {
		cmd.Env = env
	} else {
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	}
	cmd.Dir = "/"
	return cmd
}

func (h *Host) Exec(ctx context.Context, stdin io.Reader, argv ...string) (Result, error) {
	if len(argv) == 0 {
		return Result{}, errors.New("exec needs a command")
	}
	if h.Home == "" || h.MaxOutput <= 0 {
		return Result{}, errors.New("runner: home and max output are required")
	}
	runID, err := newRunID()
	if err != nil {
		return Result{}, err
	}
	stdout := &limitedBuffer{max: h.MaxOutput}
	stderr := &limitedBuffer{max: h.MaxOutput}
	cmd := h.command(ctx, h.env(runID), argv)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	var cleanupMu sync.Mutex
	var cleanupErr error
	cmd.Cancel = func() error {
		err := h.kill(runID)
		cleanupMu.Lock()
		cleanupErr = err
		cleanupMu.Unlock()
		return cmd.Process.Kill()
	}
	runErr := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String(), Truncated: stdout.truncated || stderr.truncated}
	if ctxErr := ctx.Err(); ctxErr != nil {
		cleanupMu.Lock()
		defer cleanupMu.Unlock()
		if cleanupErr != nil {
			return res, fmt.Errorf("command stopped: %w; cleanup failed: %v", ctxErr, cleanupErr)
		}
		return res, fmt.Errorf("command stopped: %w", ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	if runErr != nil {
		return res, fmt.Errorf("run: %w", runErr)
	}
	return res, nil
}

func (h *Host) kill(runID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	defer cancel()
	env := h.env("kill-" + runID)
	cmd := h.command(ctx, env, []string{"sh", "-c", killScript, "sh", runID})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kill run %s: %w: %s", runID, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func newRunID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("run id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.max - b.buf.Len()
	if room >= len(p) {
		b.buf.Write(p)
		return len(p), nil
	}
	if room > 0 {
		b.buf.Write(p[:room])
	}
	b.truncated = true
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
