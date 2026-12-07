// Package image builds the one container image combo runs everywhere: agent machines on the instance and
// boxes on other hosts. The tag carries a hash of the Containerfile, so a changed file means a rebuild.
package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

//go:embed Containerfile
var containerfile []byte

func Tag() string {
	sum := sha256.Sum256(containerfile)
	return "localhost/combo:" + hex.EncodeToString(sum[:6])
}

// CheckPodman refuses to go on without a working podman: combo never runs work outside a container.
func CheckPodman(ctx context.Context, bin string) (string, error) {
	if _, err := exec.LookPath(bin); err != nil {
		return "", fmt.Errorf("podman is required and was not found (%v). Install it: https://podman.io/docs/installation", err)
	}
	out, err := exec.CommandContext(ctx, bin, "version", "--format", "{{.Client.Version}}").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("podman is installed but does not work: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// Ensure builds the image if it is missing and returns its tag. Build output goes to progress.
func Ensure(ctx context.Context, bin string, progress io.Writer) (string, error) {
	tag := Tag()
	if exec.CommandContext(ctx, bin, "image", "exists", tag).Run() == nil {
		return tag, nil
	}
	dir, err := os.MkdirTemp("", "combo-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), containerfile, 0o600); err != nil {
		return "", err
	}
	fmt.Fprintf(progress, "building image %s (first time only, about a minute)\n", tag)
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "build", "--tag", tag, "--build-arg", "TARGETARCH="+runtime.GOARCH, "--file", filepath.Join(dir, "Containerfile"), dir)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		tail := out.String()
		if len(tail) > 4000 {
			tail = tail[len(tail)-4000:]
		}
		return "", fmt.Errorf("build image: %v\n%s", err, tail)
	}
	return tag, nil
}
