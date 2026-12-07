package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Limits caps one agent's processes on the host. Empty fields mean no limit.
type Limits struct {
	Memory     string // memory.max, e.g. "350M"
	MemorySwap string // memory.swap.max, e.g. "512M"
	CPU        string // cpu.max, e.g. "150000 100000" (1.5 CPUs)
	Pids       string // pids.max
}

const cgroupRoot = "/sys/fs/cgroup"

// SetupCgroups makes one cgroup per agent under the cgroup this process runs in, which systemd must have
// delegated to it (Delegate=yes). The process moves itself into a "main" leaf first, as cgroup v2 allows
// controllers only on groups without processes of their own. It returns agent -> cgroup directory.
func SetupCgroups(agents []string, lim Limits) (map[string]string, error) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	var rel string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			rel = p
		}
	}
	if rel == "" {
		return nil, errors.New("no cgroup v2 hierarchy")
	}
	base := filepath.Join(cgroupRoot, rel)
	if filepath.Base(base) == "main" {
		base = filepath.Dir(base) // a restart in place: we already live in the leaf
	}
	if err := syscall.Access(filepath.Join(base, "cgroup.procs"), 2); err != nil {
		return nil, fmt.Errorf("cgroup %s is not delegated to this user (run combo as the systemd service from `combo host-setup`)", base)
	}
	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(main, "cgroup.procs"), []byte("0"), 0); err != nil {
		return nil, fmt.Errorf("move into %s: %w", main, err)
	}
	ctl := "+memory +cpu +pids"
	if err := os.WriteFile(filepath.Join(base, "cgroup.subtree_control"), []byte(ctl), 0); err != nil {
		return nil, fmt.Errorf("enable controllers in %s: %w", base, err)
	}
	parent := filepath.Join(base, "agents")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte(ctl), 0); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, a := range agents {
		dir := filepath.Join(parent, a)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		for file, v := range map[string]string{"memory.max": lim.Memory, "memory.swap.max": lim.MemorySwap, "cpu.max": lim.CPU, "pids.max": lim.Pids} {
			if v == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(v), 0); err != nil {
				return nil, fmt.Errorf("%s/%s = %s: %w", dir, file, v, err)
			}
		}
		out[a] = dir
	}
	return out, nil
}

// JoinCgroup moves the calling process into dir; used by `combo cgexec` just before it execs the command.
func JoinCgroup(dir string) error {
	return os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte("0"), 0)
}
