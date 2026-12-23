// Package tunnel manages direct HTTPS connections and automatic ephemeral OpenSSH
// tunnels for Nomad API endpoints.
package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/sshx"
)

const defaultRemoteNomadPort = 4646

// Session represents an active Nomad API endpoint and optional cleanup hook.
type Session struct {
	Address string
	cleanup func()
}

// Close terminates any ephemeral SSH tunnel opened for this session.
func (s *Session) Close() {
	if s != nil && s.cleanup != nil {
		s.cleanup()
	}
}

// Open ensures a reachable Nomad HTTPS endpoint for the supplied context.
func Open(ctx context.Context, spec *config.ContextSpec) (*Session, error) {
	if spec != nil && strings.TrimSpace(spec.Address) != "" {
		addr := strings.TrimRight(spec.Address, "/")
		if err := ensureReachableURL(addr, "context "+spec.Name); err != nil {
			return nil, err
		}
		return &Session{Address: addr, cleanup: func() {}}, nil
	}
	if spec == nil {
		if envAddr := strings.TrimSpace(os.Getenv("NOMAD_ADDR")); envAddr != "" {
			addr := strings.TrimRight(envAddr, "/")
			if portOpenURL(addr, 300*time.Millisecond) {
				return &Session{Address: addr, cleanup: func() {}}, nil
			}
			return nil, fmt.Errorf(
				"NOMAD_ADDR (%s) is unreachable and no upnomad context is active.\n"+
					"  - If using an external cluster tunnel, start the tunnel first\n"+
					"  - Or configure upnomad via `un master init <user@host[:port]>` / `un context create <name> ...` (and unset NOMAD_ADDR)",
				addr,
			)
		}
		if portOpen("127.0.0.1", defaultRemoteNomadPort, 300*time.Millisecond) {
			return &Session{
				Address: fmt.Sprintf("https://127.0.0.1:%d", defaultRemoteNomadPort),
				cleanup: func() {},
			}, nil
		}
		return nil, errors.New("no active upnomad context or reachable Nomad API (run `un master init <user@host[:port]>` or `un context create`)")
	}
	if spec.SSH == nil || spec.SSH.Host == "" {
		if envAddr := strings.TrimSpace(os.Getenv("NOMAD_ADDR")); envAddr != "" {
			addr := strings.TrimRight(envAddr, "/")
			if err := ensureReachableURL(addr, "NOMAD_ADDR"); err != nil {
				return nil, err
			}
			return &Session{Address: addr, cleanup: func() {}}, nil
		}
		return nil, fmt.Errorf("context %q has neither address nor ssh target configured", spec.Name)
	}

	remotePort := spec.RemotePort
	if remotePort <= 0 {
		remotePort = defaultRemoteNomadPort
	}

	localPort, err := freeLocalPort()
	if err != nil {
		return nil, err
	}

	args := append([]string{}, sshx.BaseArgs(*spec.SSH)...)
	args = append(
		args,
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15",
		"-N",
		"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", localPort, remotePort),
		spec.SSH.Destination(),
	)

	cmd := exec.Command("ssh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start SSH tunnel to %s: %w", spec.SSH.Destination(), err)
	}

	cleanup := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}

	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			cleanup()
			return nil, ctx.Err()
		}
		if portOpen("127.0.0.1", localPort, 250*time.Millisecond) {
			return &Session{
				Address: fmt.Sprintf("https://127.0.0.1:%d", localPort),
				cleanup: cleanup,
			}, nil
		}
		time.Sleep(120 * time.Millisecond)
	}

	cleanup()
	errMsg := strings.TrimSpace(stderr.String())
	if errMsg != "" {
		return nil, fmt.Errorf("SSH tunnel timeout to %s: %s", spec.SSH.Destination(), errMsg)
	}
	return nil, fmt.Errorf("SSH tunnel timeout to %s", spec.SSH.Destination())
}

// NewNomadClient returns an authenticated HashiCorp Nomad API client for addr.
func NewNomadClient(addr string, spec *config.ContextSpec) (*api.Client, error) {
	cfg := api.DefaultConfig()
	cfg.Address = addr

	if spec != nil && spec.CACert != "" {
		expanded, err := config.ExpandPath(spec.CACert)
		if err != nil {
			return nil, err
		}
		cfg.TLSConfig.CACert = expanded
	} else if caEnv := strings.TrimSpace(os.Getenv("NOMAD_CACERT")); caEnv != "" {
		cfg.TLSConfig.CACert = caEnv
	}

	token, err := spec.ResolveToken()
	if err != nil {
		return nil, err
	}
	if token != "" {
		cfg.SecretID = token
	}

	return api.NewClient(cfg)
}

func portOpenURL(rawURL string, timeout time.Duration) bool {
	return ensureReachableURL(rawURL, "") == nil
}

func ensureReachableURL(rawURL, label string) error {
	host, port := hostPortFromURL(rawURL)
	if host == "" || port <= 0 {
		return nil
	}
	if portOpen(host, port, timeoutOrDefault(350*time.Millisecond)) {
		return nil
	}
	if label == "" {
		return fmt.Errorf("Nomad endpoint %s is not reachable", rawURL)
	}
	return fmt.Errorf("Nomad endpoint %s (%s) is not reachable — verify tunnel/VPN or cluster status", rawURL, label)
}

func timeoutOrDefault(d time.Duration) time.Duration {
	if d <= 0 {
		return 300 * time.Millisecond
	}
	return d
}

func hostPortFromURL(rawURL string) (string, int) {
	s := strings.TrimSpace(rawURL)
	scheme := "https"
	if idx := strings.Index(s, "://"); idx >= 0 {
		scheme = strings.ToLower(s[:idx])
		s = s[idx+3:]
	}
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		s = s[:slash]
	}
	if h, p, err := net.SplitHostPort(s); err == nil {
		pn, _ := strconv.Atoi(p)
		return h, pn
	}
	if scheme == "http" {
		return strings.Trim(s, "[]"), 80
	}
	return strings.Trim(s, "[]"), 443
}

func portOpen(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func freeLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate local port: %w", err)
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address type")
	}
	return addr.Port, nil
}
