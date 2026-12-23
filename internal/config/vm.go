package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// VMSpec stores a registered VPS SSH endpoint and metadata in ~/.config/un/vms.yaml.
type VMSpec struct {
	Name    string    `yaml:"-" json:"name"`
	SSH     SSHTarget `yaml:"ssh" json:"ssh"`
	Role    string    `yaml:"role,omitempty" json:"role,omitempty"` // stock | master | master+worker | worker | db
	Context string    `yaml:"context,omitempty" json:"context,omitempty"`
	Env     string    `yaml:"env,omitempty" json:"env,omitempty"`
	Region  string    `yaml:"region,omitempty" json:"region,omitempty"`
	MeshIP  string    `yaml:"mesh_ip,omitempty" json:"mesh_ip,omitempty"`
}

// IsMasterRole reports whether a VM role includes Nomad Server (Master) responsibilities.
func IsMasterRole(role string) bool {
	return role == "master" || role == "master+worker"
}

// IsWorkerRole reports whether a VM role includes Nomad Client (Worker) scheduling.
func IsWorkerRole(role string) bool {
	return role == "worker" || role == "master+worker"
}

// VMStore represents ~/.config/un/vms.yaml.
type VMStore struct {
	VMs map[string]*VMSpec `yaml:"vms,omitempty"`
}

// VMsFile returns the path to vms.yaml.
func VMsFile() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vms.yaml"), nil
}

// LoadVMStore loads vms.yaml, returning an empty store when absent.
func LoadVMStore() (*VMStore, error) {
	path, err := VMsFile()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &VMStore{VMs: map[string]*VMSpec{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read VMs file %s: %w", path, err)
	}
	var st VMStore
	if err := yaml.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse VMs file %s: %w", path, err)
	}
	if st.VMs == nil {
		st.VMs = map[string]*VMSpec{}
	}
	for name, vm := range st.VMs {
		if vm != nil {
			vm.Name = name
		}
	}
	return &st, nil
}

// SaveVMStore writes vms.yaml with 0600 permissions.
func SaveVMStore(st *VMStore) error {
	path, err := VMsFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	out, err := yaml.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode VMs YAML: %w", err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("write VMs file: %w", err)
	}
	return nil
}

// UpsertVM records or updates a VM entry in vms.yaml.
func UpsertVM(spec *VMSpec) error {
	if spec == nil || strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("VM name must not be empty")
	}
	st, err := LoadVMStore()
	if err != nil {
		return err
	}
	st.VMs[spec.Name] = spec
	return SaveVMStore(st)
}

// RemoveVM deletes a VM entry from vms.yaml if present.
func RemoveVM(name string) error {
	st, err := LoadVMStore()
	if err != nil {
		return err
	}
	if _, ok := st.VMs[name]; !ok {
		return nil
	}
	delete(st.VMs, name)
	return SaveVMStore(st)
}

// ResolveSSHTarget resolves either a registered VM alias from vms.yaml or `[user@]host[:port]`,
// inheriting SSH key from the active context (or ~/.ssh/id_ed25519 / id_rsa) when keyOverride is empty.
func ResolveSSHTarget(rawOrAlias string, portOverride int, keyOverride string, activeCtx *ContextSpec) (SSHTarget, *VMSpec, error) {
	trimmed := strings.TrimSpace(rawOrAlias)
	var saved *VMSpec
	if trimmed != "" && !strings.ContainsAny(trimmed, "@:/") {
		st, err := LoadVMStore()
		if err == nil {
			if vm, ok := st.VMs[trimmed]; ok && vm != nil {
				saved = vm
			}
		}
	}

	var target SSHTarget
	if saved != nil {
		target = saved.SSH
		if portOverride > 0 {
			target.Port = portOverride
		}
		if strings.TrimSpace(keyOverride) != "" {
			norm, err := NormalizePrivateKeyPath(keyOverride)
			if err != nil {
				return SSHTarget{}, nil, err
			}
			target.KeyPath = norm
		}
	} else {
		parsed, err := ParseSSHTarget(trimmed, portOverride, keyOverride)
		if err != nil {
			return SSHTarget{}, nil, err
		}
		target = parsed
	}

	if target.KeyPath == "" && activeCtx != nil && activeCtx.SSH != nil && activeCtx.SSH.KeyPath != "" {
		target.KeyPath = activeCtx.SSH.KeyPath
	}
	if target.KeyPath == "" {
		target.KeyPath = detectDefaultSSHKey()
	}
	return target, saved, nil
}

func detectDefaultSSHKey() string {
	for _, candidate := range []string{"~/.ssh/id_ed25519", "~/.ssh/id_rsa"} {
		expanded, err := ExpandPath(candidate)
		if err != nil || expanded == "" {
			continue
		}
		if info, err := os.Stat(expanded); err == nil && !info.IsDir() {
			return expanded
		}
	}
	return ""
}
