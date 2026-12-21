// Package sshx executes idempotent provisioning scripts and secure file uploads
// over OpenSSH, supporting custom NAT ports and private keys.
package sshx

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/updetalab/upnomad/internal/config"
)

// Runner abstracts remote shell execution and file uploads for testability.
type Runner interface {
	Run(ctx context.Context, script string) (stdout string, err error)
	Upload(ctx context.Context, remotePath string, mode string, data []byte) error
}

// CLI executes remote commands via the local `ssh` binary.
type CLI struct {
	Target config.SSHTarget
}

// BaseArgs returns common OpenSSH CLI arguments for this target.
func BaseArgs(t config.SSHTarget) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=accept-new",
	}
	if t.Port > 0 {
		args = append(args, "-p", strconv.Itoa(t.Port))
	}
	if t.KeyPath != "" {
		args = append(args, "-i", t.KeyPath)
	}
	return args
}

// Run executes script via `bash -s` on the remote host (using sudo when needed).
func (c *CLI) Run(ctx context.Context, script string) (string, error) {
	args := append(BaseArgs(c.Target), c.Target.Destination(), "bash -se")
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = strings.NewReader(script)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), fmt.Errorf("ssh %s failed: %w (%s)", c.Target.Destination(), err, msg)
	}
	return stdout.String(), nil
}

// Upload writes data atomically into remotePath with the specified octal permissions.
func (c *CLI) Upload(ctx context.Context, remotePath, mode string, data []byte) error {
	remoteCmd := fmt.Sprintf(
		"sudo install -d -m 755 $(dirname %q) && sudo tee %q >/dev/null && sudo chmod %s %q",
		remotePath, remotePath, mode, remotePath,
	)
	args := append(BaseArgs(c.Target), c.Target.Destination(), remoteCmd)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = bytes.NewReader(data)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("upload %s to %s failed: %w (%s)", remotePath, c.Target.Destination(), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
