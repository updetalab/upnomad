// Package sshx executes idempotent provisioning scripts and secure file uploads
// over OpenSSH, supporting custom NAT ports and private keys.
package sshx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/updetalab/upnomad/internal/config"
)

// Runner abstracts remote shell execution and file uploads for testability.
type Runner interface {
	Run(ctx context.Context, script string) (stdout string, err error)
	RunCmd(ctx context.Context, remoteCmd, stdin string) (stdout string, err error)
	Interactive(ctx context.Context, remoteCmd string) error
	Upload(ctx context.Context, remotePath string, mode string, data []byte) error
}

// CLI executes remote commands via the local `ssh` binary.
type CLI struct {
	Target config.SSHTarget
	// BeforeInteractive, if set, is invoked right before spawning an interactive
	// SSH session (e.g. password prompt or sudoers setup) so TTY spinners can stop.
	BeforeInteractive func()
}

// BaseArgs returns common OpenSSH CLI arguments for this target.
func BaseArgs(t config.SSHTarget) []string {
	strictMode := "accept-new"
	if strings.EqualFold(strings.TrimSpace(os.Getenv("UN_SSH_STRICT_HOSTKEY")), "yes") ||
		strings.TrimSpace(os.Getenv("UN_SSH_STRICT_HOSTKEY")) == "1" {
		strictMode = "yes"
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=" + strictMode,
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
	return c.RunCmd(ctx, "bash -se", script)
}

// RunCmd executes an explicit remote command with optional stdin data.
func (c *CLI) RunCmd(ctx context.Context, remoteCmd, stdin string) (string, error) {
	var r io.Reader
	if stdin != "" {
		r = strings.NewReader(stdin)
	}
	return c.RunInput(ctx, r, remoteCmd)
}

// RunInput executes remoteCmd feeding binary or text stdin cleanly.
func (c *CLI) RunInput(ctx context.Context, stdin io.Reader, remoteCmd string) (string, error) {
	args := append(BaseArgs(c.Target), c.Target.Destination(), remoteCmd)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), formatSSHError(c.Target, err, msg)
	}
	return stdout.String(), nil
}

// RunBytes executes script via `bash -se` and returns raw binary stdout bytes.
func (c *CLI) RunBytes(ctx context.Context, script string) ([]byte, error) {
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
		return nil, formatSSHError(c.Target, err, msg)
	}
	return stdout.Bytes(), nil
}

func formatSSHError(t config.SSHTarget, err error, detail string) error {
	var hints []string
	var exitErr *exec.ExitError
	isTransportFailure := errors.As(err, &exitErr) && exitErr.ExitCode() == 255
	if isTransportFailure && strings.Contains(detail, "Connection refused") && (t.Port == 0 || t.Port == 22) {
		hints = append(hints, "if the VPS uses a custom NAT SSH port, pass `user@host:PORT` or `-p PORT`")
	}
	if isTransportFailure && strings.Contains(detail, "Permission denied") {
		hints = append(hints, "verify username and private key with `-i /path/to/private_key` (not `.pub`)")
	}
	if len(hints) > 0 {
		return fmt.Errorf("ssh %s:%d failed: %w (%s)\n  hint: %s", t.Destination(), effectivePort(t.Port), err, detail, strings.Join(hints, "; "))
	}
	return fmt.Errorf("ssh %s:%d failed: %w (%s)", t.Destination(), effectivePort(t.Port), err, detail)
}

func effectivePort(p int) int {
	if p <= 0 {
		return 22
	}
	return p
}

// Interactive attaches local stdio to a remote SSH command (allocates TTY when stdin is a terminal).
func (c *CLI) Interactive(ctx context.Context, remoteCmd string) error {
	if c.BeforeInteractive != nil {
		c.BeforeInteractive()
	}
	var args []string
	if isTerminal(os.Stdin) {
		args = append(args, "-t")
	}
	args = append(args, BaseArgs(c.Target)...)
	args = append(args, c.Target.Destination(), remoteCmd)

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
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

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// EnsureAccess verifies key-based SSH login (and passwordless sudo), offering to
// inject the matching `.pub` key via SSH password when interactive.
func (c *CLI) EnsureAccess(ctx context.Context, autoCopyID bool, promptFn func(string) (bool, error)) error {
	if _, err := c.RunCmd(ctx, "true", ""); err != nil {
		errText := err.Error()
		if !strings.Contains(errText, "Permission denied") || c.Target.KeyPath == "" {
			return err
		}
		pubPath := c.Target.KeyPath + ".pub"
		pubData, readErr := os.ReadFile(pubPath)
		if readErr != nil {
			return err
		}
		if !autoCopyID {
			if promptFn == nil || !isTerminal(os.Stdin) {
				return fmt.Errorf("%w\n  hint: run with `--copy-id` or inject %s manually", err, pubPath)
			}
			ok, pErr := promptFn(fmt.Sprintf("SSH key is not installed on %s. Copy %s now (will ask for SSH password)?", c.Target.Destination(), pubPath))
			if pErr != nil || !ok {
				return err
			}
		}
		if copyErr := c.copyPublicKey(ctx, pubData); copyErr != nil {
			return copyErr
		}
	}

	if _, err := c.RunCmd(ctx, "sudo -n true", ""); err != nil {
		if !isTerminal(os.Stdin) || promptFn == nil {
			return fmt.Errorf("passwordless sudo is required on %s (run `sudo visudo` or add NOPASSWD)", c.Target.Destination())
		}
		ok, pErr := promptFn(fmt.Sprintf("User on %s requires a password for sudo. Configure passwordless sudo now?", c.Target.Destination()))
		if pErr != nil || !ok {
			return fmt.Errorf("passwordless sudo is required on %s", c.Target.Destination())
		}
		setupCmd := "sudo sh -c 'u=$(whoami); echo \"$u ALL=(ALL) NOPASSWD:ALL\" > /etc/sudoers.d/upnomad-$u && chmod 440 /etc/sudoers.d/upnomad-$u'"
		if interErr := c.Interactive(ctx, setupCmd); interErr != nil {
			return fmt.Errorf("configure passwordless sudo on %s: %w", c.Target.Destination(), interErr)
		}
	}
	return nil
}

func (c *CLI) copyPublicKey(ctx context.Context, pubData []byte) error {
	if c.BeforeInteractive != nil {
		c.BeforeInteractive()
	}
	if c.Target.KeyPath != "" {
		_, _ = fmt.Fprintf(os.Stderr, "Copying %s.pub to %s (enter SSH password if prompted)...\n", c.Target.KeyPath, c.Target.Destination())
	}
	args := []string{
		"-o", "PubkeyAuthentication=no",
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=accept-new",
	}
	if c.Target.Port > 0 {
		args = append(args, "-p", strconv.Itoa(c.Target.Port))
	}
	pubLine := strings.TrimSpace(string(pubData))
	remoteCmd := fmt.Sprintf(
		"mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys && grep -qxF %q ~/.ssh/authorized_keys || printf '%%s\\n' %q >> ~/.ssh/authorized_keys",
		pubLine, pubLine,
	)
	args = append(args, c.Target.Destination(), remoteCmd)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("copy SSH public key to %s: %w", c.Target.Destination(), err)
	}
	return nil
}
