// Package tunnel manages direct HTTPS connections and automatic ephemeral OpenSSH
// tunnels for Nomad API endpoints.
package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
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
		envAddr := strings.TrimSpace(os.Getenv("NOMAD_ADDR"))
		if envAddr != "" {
			addr := strings.TrimRight(envAddr, "/")
			if portOpenURL(addr, 300*time.Millisecond) {
				return &Session{Address: addr, cleanup: func() {}}, nil
			}
			return nil, noMasterClusterError(nil, addr)
		}
		if portOpen("127.0.0.1", defaultRemoteNomadPort, 300*time.Millisecond) {
			return &Session{
				Address: fmt.Sprintf("https://127.0.0.1:%d", defaultRemoteNomadPort),
				cleanup: func() {},
			}, nil
		}
		return nil, noMasterClusterError(nil, "")
	}
	if spec.SSH == nil || spec.SSH.Host == "" {
		envAddr := strings.TrimSpace(os.Getenv("NOMAD_ADDR"))
		if envAddr != "" {
			addr := strings.TrimRight(envAddr, "/")
			if portOpenURL(addr, 300*time.Millisecond) {
				return &Session{Address: addr, cleanup: func() {}}, nil
			}
			return nil, noMasterClusterError(spec, addr)
		}
		return nil, noMasterClusterError(spec, "")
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
	if strings.HasPrefix(addr, "https://127.0.0.1:") {
		// Tunneled Master setups don't have direct laptop -> NAT-worker IP connectivity,
		// so fail fast on direct client dials and proxy Logs/Exec via Nomad Server.
		api.ClientConnTimeout = 50 * time.Millisecond
	}
	cfg := api.DefaultConfig()
	cfg.Address = addr

	caPath := resolveCACertPath(spec)
	if caPath != "" {
		cfg.TLSConfig.CACert = caPath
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

func resolveCACertPath(spec *config.ContextSpec) string {
	if spec != nil && spec.CACert != "" {
		if expanded, err := config.ExpandPath(spec.CACert); err == nil {
			return expanded
		}
	}
	return strings.TrimSpace(os.Getenv("NOMAD_CACERT"))
}

// NewHTTPClient creates an HTTP client trusting the context CA certificate.
func NewHTTPClient(spec *config.ContextSpec) (*http.Client, error) {
	transport := &http.Transport{}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	httpClient := &http.Client{Transport: transport}
	if caPath := resolveCACertPath(spec); caPath != "" {
		if err := api.ConfigureTLS(httpClient, &api.TLSConfig{CACert: caPath}); err != nil {
			return nil, fmt.Errorf("configure TLS with CA %s: %w", caPath, err)
		}
	}
	return httpClient, nil
}

func noMasterClusterError(spec *config.ContextSpec, envAddr string) error {
	var available []string
	if st, err := config.LoadStore(); err == nil && st != nil {
		for name, c := range st.Contexts {
			if c != nil && (strings.TrimSpace(c.Address) != "" || (c.SSH != nil && strings.TrimSpace(c.SSH.Host) != "")) {
				available = append(available, name)
			}
		}
		sort.Strings(available)
	}

	envNote := ""
	if envAddr != "" {
		envNote = fmt.Sprintf("\n  (fallback env NOMAD_ADDR=%s is also not reachable)", envAddr)
	}
	switchNote := ""
	if len(available) > 0 {
		switchNote = fmt.Sprintf("\n  - Or switch to an existing cluster : un context use %s (available: %s)", available[0], strings.Join(available, ", "))
	}

	if spec != nil {
		return fmt.Errorf(
			"no Nomad Master node is configured for active context %q%s\n"+
				"  - Bootstrap a new Nomad Master : un master init <vm_alias|user@host[:port]> --context-name %s\n"+
				"  - Or attach an existing Master : un context create %s --ssh <user@host[:port]> --ca-cert <ca.pem> --token-file <token> --use%s",
			spec.Name, envNote, spec.Name, spec.Name, switchNote,
		)
	}
	if len(available) > 0 {
		return fmt.Errorf(
			"no Nomad Master context selected (`all` is active)%s\n"+
				"  - Switch to a cluster context : un context use %s (available: %s)\n"+
				"  - Or bootstrap a new Master   : un master init <vm_alias|user@host[:port]>",
			envNote, available[0], strings.Join(available, ", "),
		)
	}
	return fmt.Errorf(
		"no Nomad Master node configured yet%s\n"+
			"  - Provision a new Nomad Master : un master init <vm_alias|user@host[:port]>\n"+
			"  - Or connect an existing one   : un context create <name> --ssh <user@host[:port]> --ca-cert <ca.pem> --token-file <token> --use",
		envNote,
	)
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
