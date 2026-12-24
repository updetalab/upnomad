package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	DefaultPGPort        = 5432
	DefaultPgBouncerPort = 6432
	DefaultDBBaseDir     = "/opt/upnomad/postgres"
	DefaultDBDataDir     = "/opt/upnomad/volumes/postgres"
)

// DbHostSpec stores connection and endpoint settings for a dedicated PostgreSQL VPS.
type DbHostSpec struct {
	Name          string    `yaml:"-" json:"name"`
	SSH           SSHTarget `yaml:"ssh" json:"ssh"`
	Mesh          string    `yaml:"mesh,omitempty" json:"mesh,omitempty"`
	MeshIP        string    `yaml:"mesh_ip,omitempty" json:"mesh_ip,omitempty"`
	PGPort        int       `yaml:"pg_port,omitempty" json:"pg_port,omitempty"`
	PgBouncerPort int       `yaml:"pgbouncer_port,omitempty" json:"pgbouncer_port,omitempty"`
	Env           string    `yaml:"env,omitempty" json:"env,omitempty"`
	BaseDir       string    `yaml:"base_dir,omitempty" json:"base_dir,omitempty"`
	DataDir       string    `yaml:"data_dir,omitempty" json:"data_dir,omitempty"`
	TLS           bool      `yaml:"tls,omitempty" json:"tls,omitempty"`
}

// EffectiveBaseDir returns BaseDir or the default `/opt/upnomad/postgres`.
func (d *DbHostSpec) EffectiveBaseDir() string {
	if d != nil && strings.TrimSpace(d.BaseDir) != "" {
		return strings.TrimRight(strings.TrimSpace(d.BaseDir), "/")
	}
	return DefaultDBBaseDir
}

// EffectivePGPort returns PGPort or 5432.
func (d *DbHostSpec) EffectivePGPort() int {
	if d != nil && d.PGPort > 0 {
		return d.PGPort
	}
	return DefaultPGPort
}

// EffectivePgBouncerPort returns PgBouncerPort or 6432.
func (d *DbHostSpec) EffectivePgBouncerPort() int {
	if d != nil && d.PgBouncerPort > 0 {
		return d.PgBouncerPort
	}
	return DefaultPgBouncerPort
}

// EffectiveDataHost returns MeshIP if set, falling back to SSH.Host.
func (d *DbHostSpec) EffectiveDataHost() string {
	if d != nil && strings.TrimSpace(d.MeshIP) != "" {
		return strings.TrimSpace(d.MeshIP)
	}
	if d != nil {
		return strings.TrimSpace(d.SSH.Host)
	}
	return ""
}

// DbStore represents ~/.config/un/db_hosts.yaml.
type DbStore struct {
	Default string                 `yaml:"default,omitempty"`
	Hosts   map[string]*DbHostSpec `yaml:"hosts,omitempty"`
}

// DbHostsFile returns the path to db_hosts.yaml.
func DbHostsFile() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "db_hosts.yaml"), nil
}

// LoadDbStore loads db_hosts.yaml, returning an empty DbStore when absent.
func LoadDbStore() (*DbStore, error) {
	path, err := DbHostsFile()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &DbStore{Hosts: map[string]*DbHostSpec{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read db hosts file %s: %w", path, err)
	}
	var st DbStore
	if err := yaml.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse db hosts file %s: %w", path, err)
	}
	if st.Hosts == nil {
		st.Hosts = map[string]*DbHostSpec{}
	}
	for name, spec := range st.Hosts {
		if spec != nil {
			spec.Name = name
		}
	}
	return &st, nil
}

// SaveDbStore writes db_hosts.yaml with 0600 permissions.
func SaveDbStore(st *DbStore) error {
	path, err := DbHostsFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	out, err := marshalYAMLWithHeader("`un db init-node/use/rm`", st)
	if err != nil {
		return fmt.Errorf("encode db hosts YAML: %w", err)
	}
	if err := WriteFileAtomicLocked(path, out, 0o600); err != nil {
		return fmt.Errorf("write db hosts file: %w", err)
	}
	return nil
}

// ResolveDbHost picks the target Postgres host from flag -> UN_DB_HOST -> active context -> default -> sole host.
func ResolveDbHost(requested string, activeCtx *ContextSpec) (*DbHostSpec, error) {
	st, err := LoadDbStore()
	if err != nil {
		return nil, err
	}

	chosen := strings.TrimSpace(requested)
	if chosen == "" {
		chosen = strings.TrimSpace(os.Getenv("UN_DB_HOST"))
	}
	if chosen == "" && activeCtx != nil {
		chosen = strings.TrimSpace(activeCtx.DBHost)
	}
	if chosen == "" {
		chosen = strings.TrimSpace(st.Default)
	}
	if chosen == "" && len(st.Hosts) == 1 {
		for k := range st.Hosts {
			chosen = k
		}
	}
	if chosen == "" {
		return nil, fmt.Errorf("no default Postgres host configured (run `un db init-node <user@host[:port]>` or pass `--host <name>`)")
	}
	spec, ok := st.Hosts[chosen]
	if !ok || spec == nil {
		return nil, fmt.Errorf("DB host %q not found (list: `un db hosts`, register: `un db init-node`)", chosen)
	}
	spec.Name = chosen
	return spec, nil
}
