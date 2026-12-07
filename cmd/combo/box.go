package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxagent"
	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/image"
)

func boxCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: combo box join|run|service|status")
	}
	switch args[0] {
	case "join":
		return boxJoin(ctx, args[1:])
	case "run":
		return boxRun(ctx, args[1:])
	case "service":
		return serviceCmd(append([]string{"install"}, args[1:]...), "box run")
	case "status":
		return boxStatus()
	}
	return fmt.Errorf("unknown box command %q", args[0])
}

func boxJoin(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: combo box join INSTANCE-URL -agent NAME [-count N] [-slots N]")
	}
	instance := strings.TrimSuffix(args[0], "/")
	fs := flag.NewFlagSet("box join", flag.ContinueOnError)
	agent := fs.String("agent", "", "agent this machine works for")
	count := fs.Int("count", 1, "boxes to run on this machine (each is its own container)")
	slots := fs.Int("slots", 0, "tasks each box runs at once (default: CPUs / count, at least 1)")
	name := fs.String("name", "", "box name prefix (default: host name)")
	memory := fs.String("memory", "", "memory limit per box, e.g. 4g (default: none)")
	cpus := fs.String("cpus", "", "CPU limit per box, e.g. 2 (default: none)")
	requireMount := fs.String("require-mount", "", "only run while this path is mounted (e.g. /mnt/ssd holding podman's storage)")
	github := fs.Bool("github", false, "give tasks GitHub access with this machine's gh login (gh auth token) or $GH_TOKEN")
	ticket := fs.String("ticket", os.Getenv("COMBO_JOIN_TICKET"), "pre-approved join ticket from the instance (for boxes it starts itself)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *agent == "" {
		return errors.New("-agent is required")
	}
	if *count < 1 || *count > 16 {
		return errors.New("-count must be 1 to 16")
	}
	if _, err := image.CheckPodman(ctx, "podman"); err != nil {
		return err
	}
	host, _ := os.Hostname()
	prefix := *name
	if prefix == "" {
		prefix = sanitize(host)
	}
	cfg, err := boxagent.Load(boxagent.DefaultPath())
	if err != nil || cfg.Instance != instance || cfg.Agent != *agent {
		cfg = boxagent.Config{Instance: instance, Agent: *agent}
	}
	taken := map[string]bool{}
	for _, b := range cfg.Boxes {
		taken[b.Name] = true
	}
	var names []string
	for i := 1; len(names) < *count; i++ {
		n := prefix
		if *count > 1 || taken[n] {
			n = fmt.Sprintf("%s-%d", prefix, i)
		}
		if !taken[n] {
			names = append(names, n)
			taken[n] = true
		}
	}
	perBox := *slots
	if perBox == 0 {
		perBox = max(runtime.NumCPU()/(*count+len(cfg.Boxes)), 1)
	}
	joined, err := boxagent.Join(ctx, instance, boxes.JoinRequest{Agent: *agent, Boxes: names, Host: host, Slots: perBox, CPUs: runtime.NumCPU(), Arch: runtime.GOARCH, OS: runtime.GOOS, Ticket: *ticket},
		func(code, url string) {
			fmt.Fprintf(os.Stderr, "\n  Approve this machine on the instance. Code:\n\n      %s\n\n  Type it in the terminal running `combo up`, run `combo approve %s` there,\n  or open %s in a signed-in browser. Waiting...\n\n", code, code, url)
		})
	if err != nil {
		return err
	}
	cfg.Agent = joined.Agent
	cfg.Boxes = append(cfg.Boxes, joined.Boxes...)
	cfg.Slots = perBox
	if *memory != "" {
		cfg.Memory = *memory
	}
	if *cpus != "" {
		cfg.CPUs = *cpus
	}
	if *requireMount != "" {
		cfg.RequireMount = *requireMount
	}
	if *github {
		tok := os.Getenv("GH_TOKEN")
		if tok == "" {
			out, err := exec.Command("gh", "auth", "token").Output()
			if err != nil {
				return fmt.Errorf("-github: no $GH_TOKEN and `gh auth token` failed (%v); log in with gh first", err)
			}
			tok = strings.TrimSpace(string(out))
		}
		cfg.GitHubToken = tok
	}
	if err := boxagent.Save(boxagent.DefaultPath(), cfg); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "approved: %d box(es) working for %s, %d slot(s) each. Saved to %s\n", len(joined.Boxes), joined.Agent, perBox, boxagent.DefaultPath())
	return nil
}

func sanitize(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 24 {
		out = out[:24]
	}
	if out == "" {
		out = "box"
	}
	return out
}

func boxRun(ctx context.Context, args []string) error {
	cfg, err := boxagent.Load(boxagent.DefaultPath())
	if err != nil {
		return err
	}
	if len(cfg.Boxes) == 0 {
		return errors.New("no boxes joined; run `combo box join` first")
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	r := &boxagent.Runner{Cfg: cfg, Log: log, Out: os.Stderr}
	err = r.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func boxStatus() error {
	cfg, err := boxagent.Load(boxagent.DefaultPath())
	if err != nil {
		return err
	}
	fmt.Printf("instance %s\nagent    %s\nslots    %d per box\nboxes:\n", cfg.Instance, cfg.Agent, cfg.Slots)
	for _, b := range cfg.Boxes {
		fmt.Printf("  %s (container combo-box-%s-%s)\n", b.Name, cfg.Agent, b.Name)
	}
	return nil
}
