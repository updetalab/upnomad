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
	Name       string    `yaml:"-" json:"name"`
	SSH        SSHTarget `yaml:"ssh" json:"ssh"`
	Roles      []string  `yaml:"roles,omitempty" json:"roles,omitempty"`
	LegacyRole string    `yaml:"role,omitempty" json:"-"`
	NodeName   string    `yaml:"node_name,omitempty" json:"node_name,omitempty"`
	Context    string    `yaml:"context,omitempty" json:"context,omitempty"`
	Env        string    `yaml:"env,omitempty" json:"env,omitempty"`
	Region     string    `yaml:"region,omitempty" json:"region,omitempty"`
	MeshIP     string    `yaml:"mesh_ip,omitempty" json:"mesh_ip,omitempty"`
}

var canonicalRoleOrder = []string{"master", "worker", "db"}

// NormalizeRoles canonicalizes VM role tags into ordered unique roles (`master`, `worker`, `db`),
// defaulting to `["stock"]` when no active service roles are present.
func NormalizeRoles(in []string) []string {
	seen := map[string]bool{}
	for _, raw := range in {
		for _, token := range strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
			return r == ',' || r == '+' || r == ' '
		}) {
			switch token {
			case "master", "worker", "db":
				seen[token] = true
			}
		}
	}
	var out []string
	for _, role := range canonicalRoleOrder {
		if seen[role] {
			out = append(out, role)
		}
	}
	if len(out) == 0 {
		return []string{"stock"}
	}
	return out
}

// Normalize migrates legacy single `role:` YAML values into `Roles` and enforces canonical order.
func (v *VMSpec) Normalize() {
	if v == nil {
		return
	}
	combined := append([]string{}, v.Roles...)
	if strings.TrimSpace(v.LegacyRole) != "" {
		combined = append(combined, v.LegacyRole)
		v.LegacyRole = ""
	}
	v.Roles = NormalizeRoles(combined)
}

// HasRole reports whether the VM holds the specified role tag.
func (v *VMSpec) HasRole(role string) bool {
	if v == nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(role))
	for _, r := range NormalizeRoles(v.Roles) {
		if r == want {
			return true
		}
	}
	return false
}

// AddRole merges an active service role (`master`, `worker`, `db`) into Roles.
func (v *VMSpec) AddRole(role string) {
	if v == nil {
		return
	}
	v.Roles = NormalizeRoles(append(v.Roles, role))
}

// RemoveRole strips a service role tag, falling back to `["stock"]` when none remain.
func (v *VMSpec) RemoveRole(role string) {
	if v == nil {
		return
	}
	drop := strings.ToLower(strings.TrimSpace(role))
	var kept []string
	for _, r := range NormalizeRoles(v.Roles) {
		if r != drop && r != "stock" {
			kept = append(kept, r)
		}
	}
	v.Roles = NormalizeRoles(kept)
}

// FormatEndpoint renders `user@host:port` (or `user@host` when port is default/unset).
func (v *VMSpec) FormatEndpoint() string {
	if v == nil {
		return "-"
	}
	if v.SSH.Port > 0 {
		return fmt.Sprintf("%s:%d", v.SSH.Destination(), v.SSH.Port)
	}
	return v.SSH.Destination()
}

// FindBySSHEndpoint locates a registered VM matching the given SSH host/port or Tailscale mesh IP.
func (st *VMStore) FindBySSHEndpoint(host string, port int, meshIP string) *VMSpec {
	if st == nil || len(st.VMs) == 0 {
		return nil
	}
	effPort := func(p int) int {
		if p <= 0 {
			return 22
		}
		return p
	}
	for _, vm := range st.VMs {
		if vm == nil {
			continue
		}
		if host != "" && strings.EqualFold(vm.SSH.Host, host) && effPort(vm.SSH.Port) == effPort(port) {
			return vm
		}
		if meshIP != "" && vm.MeshIP == meshIP {
			return vm
		}
	}
	return nil
}

// FindByNomadNode matches a Nomad Server or Client node to its registered VM entry
// by alias, saved NodeName, Tailscale mesh IP, or SSH host.
func (st *VMStore) FindByNomadNode(nodeName, nodeAddr string) *VMSpec {
	if st == nil || len(st.VMs) == 0 {
		return nil
	}
	cleanName := strings.TrimSuffix(strings.TrimSpace(nodeName), ".global")
	if nodeName != "" {
		if vm := st.VMs[nodeName]; vm != nil {
			return vm
		}
	}
	if cleanName != "" {
		if vm := st.VMs[cleanName]; vm != nil {
			return vm
		}
	}
	for _, vm := range st.VMs {
		if vm == nil {
			continue
		}
		if cleanName != "" && vm.NodeName != "" && strings.EqualFold(strings.TrimSuffix(vm.NodeName, ".global"), cleanName) {
			return vm
		}
	}
	for _, vm := range st.VMs {
		if vm == nil {
			continue
		}
		if nodeAddr != "" && (vm.MeshIP == nodeAddr || vm.SSH.Host == nodeAddr) {
			return vm
		}
	}
	return nil
}

// RoleSummary formats Roles cleanly for CLI tables and messages (e.g. "master,worker" or "stock").
func (v *VMSpec) RoleSummary() string {
	if v == nil {
		return "-"
	}
	return strings.Join(NormalizeRoles(v.Roles), ",")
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
			vm.Normalize()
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
	for _, vm := range st.VMs {
		if vm != nil {
			vm.Normalize()
		}
	}
	out, err := marshalYAMLWithHeader("`un vm register/set/sync/rm`", st)
	if err != nil {
		return fmt.Errorf("encode VMs YAML: %w", err)
	}
	if err := WriteFileAtomicLocked(path, out, 0o600); err != nil {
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
	spec.Normalize()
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

// RenameVM renames a registered VM alias in vms.yaml without touching any remote VPS.
func RenameVM(oldName, newName string) (*VMSpec, error) {
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if oldName == "" || newName == "" {
		return nil, fmt.Errorf("old and new VM names must not be empty")
	}
	if strings.ContainsAny(newName, " \t@:/") {
		return nil, fmt.Errorf("invalid VM alias %q (cannot contain whitespace, '@', ':', or '/')", newName)
	}
	if oldName == newName {
		return nil, fmt.Errorf("new VM name %q matches existing name", newName)
	}

	st, err := LoadVMStore()
	if err != nil {
		return nil, err
	}
	vm, ok := st.VMs[oldName]
	if !ok || vm == nil {
		return nil, fmt.Errorf("VM %q not found in ~/.config/un/vms.yaml (list with `un vm ls`)", oldName)
	}
	if _, exists := st.VMs[newName]; exists {
		return nil, fmt.Errorf("VM alias %q already exists in ~/.config/un/vms.yaml", newName)
	}

	delete(st.VMs, oldName)
	vm.Name = newName
	st.VMs[newName] = vm
	if err := SaveVMStore(st); err != nil {
		return nil, err
	}
	return vm, nil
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
