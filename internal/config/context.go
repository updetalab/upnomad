// Package config manages persistent upnomad contexts (~/.config/un/contexts.yaml)
// and resolves credentials, SSH targets, and Nomad connection defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// SSHTarget describes how to reach a remote VPS over SSH, including NAT custom ports.
type SSHTarget struct {
	User    string `yaml:"user,omitempty" json:"user,omitempty"`
	Host    string `yaml:"host,omitempty" json:"host,omitempty"`
	Port    int    `yaml:"port,omitempty" json:"port,omitempty"`
	KeyPath string `yaml:"key_path,omitempty" json:"key_path,omitempty"`
}

// Destination formats the user@host argument expected by OpenSSH.
func (s SSHTarget) Destination() string {
	if s.User != "" {
		return s.User + "@" + s.Host
	}
	return s.Host
}

// ContextSpec stores connection settings and optional project/tag filters for a cluster or app group.
type ContextSpec struct {
	Name        string     `yaml:"-" json:"name"`
	Description string     `yaml:"description,omitempty" json:"description,omitempty"`
	Datacenter  string     `yaml:"datacenter,omitempty" json:"datacenter,omitempty"`
	Project     string     `yaml:"project,omitempty" json:"project,omitempty"`
	Prefix      string     `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Env         string     `yaml:"env,omitempty" json:"env,omitempty"`
	Region      string     `yaml:"region,omitempty" json:"region,omitempty"`
	Tags        []string   `yaml:"tags,omitempty" json:"tags,omitempty"`
	Address     string     `yaml:"address,omitempty" json:"address,omitempty"`
	RemotePort  int        `yaml:"remote_port,omitempty" json:"remote_port,omitempty"`
	SSH         *SSHTarget `yaml:"ssh,omitempty" json:"ssh,omitempty"`
	CACert      string     `yaml:"ca_cert,omitempty" json:"ca_cert,omitempty"`
	Token       string     `yaml:"token,omitempty" json:"-"`
	TokenFile   string     `yaml:"token_file,omitempty" json:"token_file,omitempty"`
	TokenEnv    string     `yaml:"token_env,omitempty" json:"token_env,omitempty"`
	ClusterDir   string     `yaml:"cluster_dir,omitempty" json:"cluster_dir,omitempty"`
	MasterNode   string     `yaml:"master_node,omitempty" json:"master_node,omitempty"`
	MeshIP       string     `yaml:"mesh_ip,omitempty" json:"mesh_ip,omitempty"`
	DBHost       string     `yaml:"db_host,omitempty" json:"db_host,omitempty"`
	TailscaleKey string     `yaml:"tailscale_key,omitempty" json:"-"`
}

// Store represents ~/.config/un/contexts.yaml.
type Store struct {
	Current  string                  `yaml:"current,omitempty"`
	Contexts map[string]*ContextSpec `yaml:"contexts,omitempty"`
}

// ConfigDir returns the base directory for un configuration (honors UN_CONFIG_DIR).
func ConfigDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("UN_CONFIG_DIR")); override != "" {
		return ExpandPath(override)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "un"), nil
}

// ContextsFile returns the path to contexts.yaml.
func ContextsFile() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "contexts.yaml"), nil
}

// LoadStore loads contexts.yaml, returning an empty Store when absent.
func LoadStore() (*Store, error) {
	path, err := ContextsFile()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &Store{Contexts: map[string]*ContextSpec{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read contexts file %s: %w", path, err)
	}
	var st Store
	if err := yaml.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse contexts file %s: %w", path, err)
	}
	if st.Contexts == nil {
		st.Contexts = map[string]*ContextSpec{}
	}
	for name, spec := range st.Contexts {
		if spec != nil {
			spec.Name = name
		}
	}
	return &st, nil
}

// SaveStore writes contexts.yaml atomically with 0600 permissions.
func SaveStore(st *Store) error {
	path, err := ContextsFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	out, err := yaml.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode contexts YAML: %w", err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("write contexts file: %w", err)
	}
	return nil
}

// ResolveActiveContext selects the active context from CLI flag -> UN_CONTEXT -> saved current.
func ResolveActiveContext(cliContext string) (*ContextSpec, string, error) {
	st, err := LoadStore()
	if err != nil {
		return nil, "", err
	}

	chosen := ""
	source := "none"
	if v := strings.TrimSpace(cliContext); v != "" {
		chosen = v
		source = "flag -c"
	} else if v := strings.TrimSpace(os.Getenv("UN_CONTEXT")); v != "" {
		chosen = v
		source = "env UN_CONTEXT"
	} else if st.Current != "" {
		chosen = st.Current
		source = "saved"
	}

	if chosen == "" || chosen == "all" || chosen == "none" || chosen == "default" {
		if chosen == "" {
			return nil, "none", nil
		}
		return nil, source, nil
	}

	spec, ok := st.Contexts[chosen]
	if !ok || spec == nil {
		return nil, "", fmt.Errorf("context %q not found (list: un context ls)", chosen)
	}
	spec.Name = chosen
	return spec, source, nil
}

// ParseSSHTarget parses `[user@]host[:port]` (also accepts `ssh://user@host:port`).
// When no port is specified (and portOverride == 0), Port stays 0 so OpenSSH can
// fall back to ~/.ssh/config or default port 22.
func ParseSSHTarget(raw string, portOverride int, keyOverride string) (SSHTarget, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SSHTarget{}, fmt.Errorf("SSH target must not be empty")
	}
	s = strings.TrimPrefix(s, "ssh://")

	user := ""
	if at := strings.Index(s, "@"); at >= 0 {
		user = s[:at]
		s = s[at+1:]
	}

	host := s
	port := 0
	if colon := strings.LastIndex(s, ":"); colon >= 0 && !strings.Contains(s[colon+1:], "]") {
		p, err := strconv.Atoi(s[colon+1:])
		if err != nil || p <= 0 || p > 65535 {
			return SSHTarget{}, fmt.Errorf("invalid SSH port in %q", raw)
		}
		host = s[:colon]
		port = p
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return SSHTarget{}, fmt.Errorf("invalid SSH host in %q", raw)
	}
	if portOverride > 0 {
		port = portOverride
	}
	keyPath, err := NormalizePrivateKeyPath(keyOverride)
	if err != nil {
		return SSHTarget{}, err
	}
	return SSHTarget{
		User:    user,
		Host:    host,
		Port:    port,
		KeyPath: keyPath,
	}, nil
}

// NormalizePrivateKeyPath expands `~/` and resolves accidental `.pub` paths when the private pair exists.
func NormalizePrivateKeyPath(raw string) (string, error) {
	keyPath := strings.TrimSpace(raw)
	if keyPath == "" {
		return "", nil
	}
	expanded, err := ExpandPath(keyPath)
	if err == nil {
		keyPath = expanded
	}
	if strings.HasSuffix(keyPath, ".pub") {
		priv := strings.TrimSuffix(keyPath, ".pub")
		if info, statErr := os.Stat(priv); statErr == nil && !info.IsDir() {
			return priv, nil
		}
		return "", fmt.Errorf("SSH key must be a private key file, not a public key (%s); try `-i %s`", keyPath, priv)
	}
	return keyPath, nil
}

// ResolveToken extracts the Nomad ACL token from context config or environment.
func (c *ContextSpec) ResolveToken() (string, error) {
	if c != nil {
		if c.TokenEnv != "" {
			if v := strings.TrimSpace(os.Getenv(c.TokenEnv)); v != "" {
				return v, nil
			}
		}
		if strings.TrimSpace(c.Token) != "" {
			return strings.TrimSpace(c.Token), nil
		}
		if strings.TrimSpace(c.TokenFile) != "" {
			path, err := ExpandPath(c.TokenFile)
			if err != nil {
				return "", err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return "", fmt.Errorf("read token_file %s: %w", path, err)
			}
			return extractTokenFromText(string(raw)), nil
		}
	}
	if envTok := strings.TrimSpace(os.Getenv("NOMAD_TOKEN")); envTok != "" {
		return envTok, nil
	}
	return "", nil
}

var ymlOperatorRe = regexp.MustCompile(`(?m)^nomad_operator_token:\s*(\S+)`)

func extractTokenFromText(text string) string {
	if m := ymlOperatorRe.FindStringSubmatch(text); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(text)
}

// ExpandPath expands a leading `~/` to the user's home directory.
func ExpandPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
