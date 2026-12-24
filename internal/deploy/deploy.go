// Package deploy parses, validates, and compiles declarative `un.yaml`
// application manifests into HashiCorp Nomad HCL2 job specifications.
package deploy

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/db"
	"gopkg.in/yaml.v3"
)

var validJobNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// StringList unmarshals either a single YAML string or a YAML list of strings.
type StringList []string

// UnmarshalYAML decodes a scalar string or string sequence into StringList.
func (s *StringList) UnmarshalYAML(value *yaml.Node) error {
	if value == nil {
		return nil
	}
	if value.Kind == yaml.ScalarNode {
		var single string
		if err := value.Decode(&single); err != nil {
			return err
		}
		if strings.TrimSpace(single) != "" {
			*s = StringList{single}
		}
		return nil
	}
	var many []string
	if err := value.Decode(&many); err != nil {
		return err
	}
	*s = StringList(many)
	return nil
}

// Manifest represents a declarative `un.yaml` workload definition.
type Manifest struct {
	Name        string            `yaml:"name"`
	Project     string            `yaml:"project,omitempty"`
	Datacenter  string            `yaml:"datacenter,omitempty"`
	Type        string            `yaml:"type,omitempty"`
	Tags        []string          `yaml:"tags,omitempty"`
	Image       string            `yaml:"image"`
	Command     []string          `yaml:"command,omitempty"`
	Args        []string          `yaml:"args,omitempty"`
	Replicas    *int              `yaml:"replicas,omitempty"`
	Port        int               `yaml:"port,omitempty"`
	StaticPort  bool              `yaml:"static_port,omitempty"`
	Network     string            `yaml:"network,omitempty"`
	Domains     []string          `yaml:"domains,omitempty"`
	Volumes     []VolumeSpec      `yaml:"volumes,omitempty"`
	Resources   ResourceSpec      `yaml:"resources,omitempty"`
	Placement   PlacementSpec     `yaml:"placement,omitempty"`
	Health      HealthSpec        `yaml:"health,omitempty"`
	Update      UpdateSpec        `yaml:"update,omitempty"`
	Prestart    *PrestartSpec     `yaml:"prestart,omitempty"`
	SecretsMode string            `yaml:"secrets_mode,omitempty"` // "env" (default) | "nomad-var"
	EnvVars     map[string]string `yaml:"env_vars,omitempty"`
	EnvFile     StringList        `yaml:"env_file,omitempty"`
	BWS         *BWSSpec          `yaml:"bws,omitempty"`
}

// VolumeSpec attaches a Nomad host volume or CSI volume to the service container.
type VolumeSpec struct {
	Name        string `yaml:"name"`
	Source      string `yaml:"source"`
	Type        string `yaml:"type,omitempty"` // "host" (default) | "csi"
	Destination string `yaml:"destination"`
	ReadOnly    bool   `yaml:"read_only,omitempty"`
}

// ResourceSpec controls Nomad CPU (MHz) and RAM (MB) reservations.
type ResourceSpec struct {
	CPU      int `yaml:"cpu,omitempty"`
	MemoryMB int `yaml:"memory,omitempty"`
}

// PlacementSpec defines node constraints and allocation spread preferences.
type PlacementSpec struct {
	Env    string `yaml:"env,omitempty"`
	Region string `yaml:"region,omitempty"`
	Node   string `yaml:"node,omitempty"`
	Spread string `yaml:"spread,omitempty"`
}

// HealthSpec configures HTTP health checks for Nomad native service discovery.
type HealthSpec struct {
	Path     string `yaml:"path,omitempty"`
	Interval string `yaml:"interval,omitempty"`
	Timeout  string `yaml:"timeout,omitempty"`
}

// UpdateSpec defines Nomad rolling deployment behavior.
type UpdateSpec struct {
	MaxParallel     *int   `yaml:"max_parallel,omitempty"`
	MinHealthyTime  string `yaml:"min_healthy_time,omitempty"`
	HealthyDeadline string `yaml:"healthy_deadline,omitempty"`
	AutoRevert      *bool  `yaml:"auto_revert,omitempty"`
}

// PrestartSpec defines an optional lifecycle prestart task (e.g., DB migration).
type PrestartSpec struct {
	Name    string            `yaml:"name,omitempty"`
	Image   string            `yaml:"image,omitempty"`
	Command []string          `yaml:"command,omitempty"`
	Args    []string          `yaml:"args,omitempty"`
	Sidecar bool              `yaml:"sidecar,omitempty"`
	EnvVars map[string]string `yaml:"env_vars,omitempty"`
}

// BWSSpec maps runtime env variables to Bitwarden Secrets Manager (`bws`) secret keys.
type BWSSpec struct {
	ProjectID string            `yaml:"project_id,omitempty"`
	Secrets   map[string]string `yaml:"secrets,omitempty"`
}

// EnvResolution summarizes resolved runtime environment variables and secret keys.
type EnvResolution struct {
	Values      map[string]string
	SecretKeys  map[string]bool
	FromEnvVars int
	FromEnvFile int
	FromBWS     int
}

// InitOptions configures `un init` when scaffolding a starter `un.yaml`.
type InitOptions struct {
	Name       string
	Image      string
	Port       int
	Replicas   int
	Project    string
	Datacenter string
	Env        string
	Region     string
	Network    string
	Domain     string
}

// LoadManifest reads, applies defaults, and validates an `un.yaml` manifest file.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	m.ApplyDefaults()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// ApplyDefaults fills standard defaults for omitted manifest fields.
func (m *Manifest) ApplyDefaults() {
	m.Name = strings.TrimSpace(m.Name)
	m.Project = strings.TrimSpace(m.Project)
	m.Datacenter = strings.TrimSpace(m.Datacenter)
	if m.Datacenter == "" {
		m.Datacenter = "lab"
	}
	m.Type = strings.ToLower(strings.TrimSpace(m.Type))
	if m.Type == "" {
		m.Type = "service"
	}
	m.Network = strings.ToLower(strings.TrimSpace(m.Network))
	if m.Network == "" {
		m.Network = "default"
	}
	m.SecretsMode = strings.ToLower(strings.TrimSpace(m.SecretsMode))
	if m.SecretsMode == "" {
		m.SecretsMode = "env"
	}
	for i := range m.Volumes {
		m.Volumes[i].Type = strings.ToLower(strings.TrimSpace(m.Volumes[i].Type))
		if m.Volumes[i].Type == "" {
			m.Volumes[i].Type = "host"
		}
	}
	if m.Replicas == nil {
		one := 1
		m.Replicas = &one
	}
	if m.Resources.CPU <= 0 {
		m.Resources.CPU = 250
	}
	if m.Resources.MemoryMB <= 0 {
		m.Resources.MemoryMB = 256
	}
	if m.Health.Interval == "" {
		m.Health.Interval = "10s"
	}
	if m.Health.Timeout == "" {
		m.Health.Timeout = "2s"
	}
	if m.Update.MaxParallel == nil {
		one := 1
		m.Update.MaxParallel = &one
	}
	if m.Update.MinHealthyTime == "" {
		m.Update.MinHealthyTime = "10s"
	}
	if m.Update.HealthyDeadline == "" {
		m.Update.HealthyDeadline = "3m"
	}
	if m.Update.AutoRevert == nil {
		t := true
		m.Update.AutoRevert = &t
	}
}

// Validate checks manifest syntax, required fields, and bounds before compilation.
func (m *Manifest) Validate() error {
	if !validJobNameRe.MatchString(m.Name) {
		return fmt.Errorf("invalid manifest name %q: must match ^[a-z0-9][a-z0-9-]{0,62}$", m.Name)
	}
	if strings.TrimSpace(m.Image) == "" {
		return fmt.Errorf("manifest image is required")
	}
	switch m.Type {
	case "service", "batch", "system":
	default:
		return fmt.Errorf("invalid manifest type %q (supported: service, batch, system)", m.Type)
	}
	if m.Replicas != nil && *m.Replicas < 0 {
		return fmt.Errorf("replicas cannot be negative (%d)", *m.Replicas)
	}
	if m.Port < 0 || m.Port > 65535 {
		return fmt.Errorf("port %d out of range (0..65535)", m.Port)
	}
	if m.StaticPort && m.Port == 0 {
		return fmt.Errorf("static_port requires port > 0")
	}
	switch m.Network {
	case "default", "mesh":
	default:
		return fmt.Errorf("invalid network %q (supported: default, mesh)", m.Network)
	}
	switch m.SecretsMode {
	case "", "env", "nomad-var":
	default:
		return fmt.Errorf("invalid secrets_mode %q (supported: env, nomad-var)", m.SecretsMode)
	}
	for _, v := range m.Volumes {
		if !validJobNameRe.MatchString(strings.TrimSpace(v.Name)) {
			return fmt.Errorf("invalid volume name %q", v.Name)
		}
		if strings.TrimSpace(v.Source) == "" {
			return fmt.Errorf("volume %q requires non-empty source", v.Name)
		}
		if !strings.HasPrefix(strings.TrimSpace(v.Destination), "/") {
			return fmt.Errorf("volume %q destination %q must be an absolute container path", v.Name, v.Destination)
		}
		if v.Type != "" && v.Type != "host" && v.Type != "csi" {
			return fmt.Errorf("volume %q invalid type %q (supported: host, csi)", v.Name, v.Type)
		}
	}
	for _, d := range m.Domains {
		if strings.TrimSpace(d) == "" {
			return fmt.Errorf("domains list contains empty entry")
		}
	}
	for _, rawDur := range []struct {
		name string
		val  string
	}{
		{"health.interval", m.Health.Interval},
		{"health.timeout", m.Health.Timeout},
		{"update.min_healthy_time", m.Update.MinHealthyTime},
		{"update.healthy_deadline", m.Update.HealthyDeadline},
	} {
		if rawDur.val != "" {
			if _, err := time.ParseDuration(rawDur.val); err != nil {
				return fmt.Errorf("invalid duration for %s (%q): %w", rawDur.name, rawDur.val, err)
			}
		}
	}
	if m.Prestart != nil {
		if len(m.Prestart.Command) == 0 && len(m.Prestart.Args) == 0 {
			return fmt.Errorf("prestart requires non-empty command or args")
		}
	}
	if m.BWS != nil {
		for envName, bwsKey := range m.BWS.Secrets {
			if strings.TrimSpace(envName) == "" || strings.TrimSpace(bwsKey) == "" {
				return fmt.Errorf("bws.secrets entries must map non-empty ENV_VAR: BWS_KEY")
			}
		}
	}
	return nil
}

// ResolveEnv loads and merges env_vars, env_file (.env), and optional Bitwarden Secrets (bws).
func ResolveEnv(ctx context.Context, m *Manifest, baseDir string, bwsClient db.BWSClient, bwsProjectOverride string) (EnvResolution, error) {
	res := EnvResolution{
		Values:     map[string]string{},
		SecretKeys: map[string]bool{},
	}

	for k, v := range m.EnvVars {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		res.Values[k] = v
		res.FromEnvVars++
	}

	for _, relPath := range m.EnvFile {
		path := strings.TrimSpace(relPath)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) && baseDir != "" {
			path = filepath.Join(baseDir, path)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return res, fmt.Errorf("read env_file %s: %w", path, err)
		}
		parsed, err := ParseDotEnv(string(raw))
		if err != nil {
			return res, fmt.Errorf("parse env_file %s: %w", path, err)
		}
		for k, v := range parsed {
			res.Values[k] = v
			res.SecretKeys[k] = true
			res.FromEnvFile++
		}
	}

	if m.BWS != nil && len(m.BWS.Secrets) > 0 {
		pid := strings.TrimSpace(bwsProjectOverride)
		if pid == "" {
			pid = strings.TrimSpace(m.BWS.ProjectID)
		}
		resolvedPID, err := db.ResolveBWSProjectID(pid)
		if err != nil {
			return res, err
		}
		if bwsClient == nil {
			bwsClient = db.CLIBWSClient{}
		}
		secrets, err := bwsClient.ListSecrets(ctx, resolvedPID)
		if err != nil {
			return res, err
		}
		envNames := make([]string, 0, len(m.BWS.Secrets))
		for envName := range m.BWS.Secrets {
			envNames = append(envNames, envName)
		}
		sort.Strings(envNames)
		for _, envName := range envNames {
			bwsKey := m.BWS.Secrets[envName]
			sec, ok := secrets[bwsKey]
			if !ok {
				return res, fmt.Errorf("secret %q (for env %s) not found in BWS project %s", bwsKey, envName, resolvedPID)
			}
			res.Values[envName] = sec.Value
			res.SecretKeys[envName] = true
			res.FromBWS++
		}
	}

	return res, nil
}

// ParseDotEnv parses `.env` lines supporting comments, `export`, and quoted values.
func ParseDotEnv(content string) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(content))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		line = strings.TrimSpace(line)
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", lineNo)
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				if val[0] == '"' {
					if unq, err := strconv.Unquote(val); err == nil {
						val = unq
					} else {
						val = val[1 : len(val)-1]
					}
				} else {
					val = val[1 : len(val)-1]
				}
			}
		}
		out[key] = val
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// NomadVarPath returns the Nomad Variable path storing this job's runtime secrets.
func (m *Manifest) NomadVarPath() string {
	return "nomad/jobs/" + strings.TrimSpace(m.Name)
}

// SplitEnv separates non-secret env vars from secret keys (loaded from .env / bws).
func (e EnvResolution) SplitEnv() (plain map[string]string, secrets map[string]string) {
	plain = map[string]string{}
	secrets = map[string]string{}
	for k, v := range e.Values {
		if e.SecretKeys != nil && e.SecretKeys[k] {
			secrets[k] = v
		} else {
			plain[k] = v
		}
	}
	return plain, secrets
}

// CompileHCL compiles a validated Manifest and resolved env map into Nomad HCL2.
func CompileHCL(m *Manifest, env EnvResolution, showSecrets bool) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# Code generated by upnomad (un) from un.yaml. DO NOT EDIT manually.\n")
	fmt.Fprintf(&b, "job %s {\n", hclQuote(m.Name))
	fmt.Fprintf(&b, "  datacenters = [%s]\n", hclQuote(m.Datacenter))
	fmt.Fprintf(&b, "  type        = %s\n", hclQuote(m.Type))

	// Job metadata for `un ls` / `un ps` filtering (`meta.project`, `meta.tags`).
	meta := map[string]string{}
	if m.Project != "" {
		meta["project"] = m.Project
	}
	if len(m.Tags) > 0 {
		meta["tags"] = strings.Join(cleanTags(m.Tags), ",")
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, "\n  meta {\n")
		writeHCLMap(&b, meta, "    ", nil, true)
		fmt.Fprintf(&b, "  }\n")
	}

	if m.Placement.Env != "" {
		writeConstraint(&b, "  ", "${meta.env}", "=", m.Placement.Env)
	}
	if m.Placement.Region != "" {
		writeConstraint(&b, "  ", "${meta.region}", "=", m.Placement.Region)
	}
	if m.Placement.Node != "" {
		writeConstraint(&b, "  ", "${node.unique.name}", "=", m.Placement.Node)
	}
	if spreadAttr := resolveSpreadAttribute(m.Placement.Spread); spreadAttr != "" {
		fmt.Fprintf(&b, "\n  spread {\n    attribute = %s\n  }\n", hclQuote(spreadAttr))
	}

	fmt.Fprintf(&b, "\n  group %s {\n", hclQuote(m.Name))
	if m.Type != "system" && m.Replicas != nil {
		fmt.Fprintf(&b, "    count = %d\n", *m.Replicas)
	}

	if m.Type == "service" {
		healthMode := "task_states"
		if m.Port > 0 && strings.TrimSpace(m.Health.Path) != "" {
			healthMode = "checks"
		}
		fmt.Fprintf(&b, "\n    update {\n")
		fmt.Fprintf(&b, "      max_parallel      = %d\n", *m.Update.MaxParallel)
		fmt.Fprintf(&b, "      health_check      = %s\n", hclQuote(healthMode))
		fmt.Fprintf(&b, "      min_healthy_time  = %s\n", hclQuote(m.Update.MinHealthyTime))
		fmt.Fprintf(&b, "      healthy_deadline  = %s\n", hclQuote(m.Update.HealthyDeadline))
		fmt.Fprintf(&b, "      auto_revert       = %t\n", *m.Update.AutoRevert)
		fmt.Fprintf(&b, "    }\n")
	}

	if m.Port > 0 {
		fmt.Fprintf(&b, "\n    network {\n")
		fmt.Fprintf(&b, "      port \"http\" {\n")
		if m.StaticPort {
			fmt.Fprintf(&b, "        static = %d\n", m.Port)
		} else {
			fmt.Fprintf(&b, "        to = %d\n", m.Port)
		}
		if m.Network == "mesh" {
			fmt.Fprintf(&b, "        host_network = \"mesh\"\n")
		}
		fmt.Fprintf(&b, "      }\n")
		fmt.Fprintf(&b, "    }\n")

		svcTags := buildServiceTags(m.Tags, m.Domains)
		fmt.Fprintf(&b, "\n    service {\n")
		fmt.Fprintf(&b, "      provider = \"nomad\"\n")
		fmt.Fprintf(&b, "      name     = %s\n", hclQuote(m.Name))
		fmt.Fprintf(&b, "      port     = \"http\"\n")
		if len(svcTags) > 0 {
			fmt.Fprintf(&b, "      tags     = %s\n", hclStringList(svcTags))
		}
		if strings.TrimSpace(m.Health.Path) != "" {
			fmt.Fprintf(&b, "\n      check {\n")
			fmt.Fprintf(&b, "        name     = \"http-health\"\n")
			fmt.Fprintf(&b, "        type     = \"http\"\n")
			fmt.Fprintf(&b, "        path     = %s\n", hclQuote(m.Health.Path))
			fmt.Fprintf(&b, "        interval = %s\n", hclQuote(m.Health.Interval))
			fmt.Fprintf(&b, "        timeout  = %s\n", hclQuote(m.Health.Timeout))
			fmt.Fprintf(&b, "      }\n")
		}
		fmt.Fprintf(&b, "    }\n")
	}

	for _, vol := range m.Volumes {
		vType := vol.Type
		if vType == "" {
			vType = "host"
		}
		fmt.Fprintf(&b, "\n    volume %s {\n", hclQuote(vol.Name))
		fmt.Fprintf(&b, "      type      = %s\n", hclQuote(vType))
		fmt.Fprintf(&b, "      source    = %s\n", hclQuote(vol.Source))
		fmt.Fprintf(&b, "      read_only = %t\n", vol.ReadOnly)
		fmt.Fprintf(&b, "    }\n")
	}

	plainEnv, secretEnv := env.SplitEnv()
	useNomadVar := strings.EqualFold(m.SecretsMode, "nomad-var") && len(secretEnv) > 0

	if m.Prestart != nil {
		preName := strings.TrimSpace(m.Prestart.Name)
		if preName == "" {
			preName = "prestart"
		}
		preImg := strings.TrimSpace(m.Prestart.Image)
		if preImg == "" {
			preImg = m.Image
		}
		sourceEnv := env.Values
		if useNomadVar {
			sourceEnv = plainEnv
		}
		preEnv := make(map[string]string, len(sourceEnv)+len(m.Prestart.EnvVars))
		for k, v := range sourceEnv {
			preEnv[k] = v
		}
		for k, v := range m.Prestart.EnvVars {
			preEnv[k] = v
		}

		fmt.Fprintf(&b, "\n    task %s {\n", hclQuote(preName))
		fmt.Fprintf(&b, "      driver = \"docker\"\n\n")
		fmt.Fprintf(&b, "      lifecycle {\n")
		fmt.Fprintf(&b, "        hook    = \"prestart\"\n")
		fmt.Fprintf(&b, "        sidecar = %t\n", m.Prestart.Sidecar)
		fmt.Fprintf(&b, "      }\n\n")
		fmt.Fprintf(&b, "      config {\n")
		fmt.Fprintf(&b, "        image = %s\n", hclQuote(preImg))
		if len(m.Prestart.Command) > 0 {
			fmt.Fprintf(&b, "        command = %s\n", hclQuote(m.Prestart.Command[0]))
			if len(m.Prestart.Command) > 1 && len(m.Prestart.Args) == 0 {
				fmt.Fprintf(&b, "        args = %s\n", hclStringList(m.Prestart.Command[1:]))
			}
		}
		if len(m.Prestart.Args) > 0 {
			fmt.Fprintf(&b, "        args = %s\n", hclStringList(m.Prestart.Args))
		}
		fmt.Fprintf(&b, "      }\n")
		if len(preEnv) > 0 {
			fmt.Fprintf(&b, "\n      env {\n")
			writeHCLMap(&b, preEnv, "        ", env.SecretKeys, showSecrets)
			fmt.Fprintf(&b, "      }\n")
		}
		if useNomadVar {
			writeNomadVarTemplate(&b, m.NomadVarPath(), "secrets/prestart.env")
		}
		fmt.Fprintf(&b, "\n      resources {\n")
		fmt.Fprintf(&b, "        cpu    = %d\n", minInt(m.Resources.CPU, 200))
		fmt.Fprintf(&b, "        memory = %d\n", minInt(m.Resources.MemoryMB, 256))
		fmt.Fprintf(&b, "      }\n")
		fmt.Fprintf(&b, "    }\n")
	}

	fmt.Fprintf(&b, "\n    task \"app\" {\n")
	fmt.Fprintf(&b, "      driver = \"docker\"\n\n")
	fmt.Fprintf(&b, "      config {\n")
	fmt.Fprintf(&b, "        image = %s\n", hclQuote(m.Image))
	if m.Port > 0 {
		fmt.Fprintf(&b, "        ports = [\"http\"]\n")
	}
	if len(m.Command) > 0 {
		fmt.Fprintf(&b, "        command = %s\n", hclQuote(m.Command[0]))
		if len(m.Command) > 1 && len(m.Args) == 0 {
			fmt.Fprintf(&b, "        args = %s\n", hclStringList(m.Command[1:]))
		}
	}
	if len(m.Args) > 0 {
		fmt.Fprintf(&b, "        args = %s\n", hclStringList(m.Args))
	}
	fmt.Fprintf(&b, "      }\n")

	for _, vol := range m.Volumes {
		fmt.Fprintf(&b, "\n      volume_mount {\n")
		fmt.Fprintf(&b, "        volume      = %s\n", hclQuote(vol.Name))
		fmt.Fprintf(&b, "        destination = %s\n", hclQuote(vol.Destination))
		fmt.Fprintf(&b, "        read_only   = %t\n", vol.ReadOnly)
		fmt.Fprintf(&b, "      }\n")
	}

	appEnv := env.Values
	if useNomadVar {
		appEnv = plainEnv
	}
	if len(appEnv) > 0 {
		fmt.Fprintf(&b, "\n      env {\n")
		writeHCLMap(&b, appEnv, "        ", env.SecretKeys, showSecrets)
		fmt.Fprintf(&b, "      }\n")
	}
	if useNomadVar {
		writeNomadVarTemplate(&b, m.NomadVarPath(), "secrets/app.env")
	}

	fmt.Fprintf(&b, "\n      resources {\n")
	fmt.Fprintf(&b, "        cpu    = %d\n", m.Resources.CPU)
	fmt.Fprintf(&b, "        memory = %d\n", m.Resources.MemoryMB)
	fmt.Fprintf(&b, "      }\n")
	fmt.Fprintf(&b, "    }\n")
	fmt.Fprintf(&b, "  }\n")
	fmt.Fprintf(&b, "}\n")

	return b.String()
}

// ScaffoldYAML generates a starter `un.yaml` file inheriting active context defaults.
func ScaffoldYAML(opts InitOptions, activeCtx *config.ContextSpec) string {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "my-service"
	}
	image := strings.TrimSpace(opts.Image)
	if image == "" {
		image = "nginx:alpine"
	}
	port := opts.Port
	if port <= 0 {
		port = 80
	}
	replicas := opts.Replicas
	if replicas <= 0 {
		replicas = 1
	}

	project := strings.TrimSpace(opts.Project)
	dc := strings.TrimSpace(opts.Datacenter)
	env := strings.TrimSpace(opts.Env)
	region := strings.TrimSpace(opts.Region)
	network := strings.TrimSpace(opts.Network)

	if activeCtx != nil {
		if project == "" {
			project = activeCtx.Project
		}
		if dc == "" {
			dc = activeCtx.Datacenter
		}
		if env == "" {
			env = activeCtx.Env
		}
		if region == "" {
			region = activeCtx.Region
		}
		if network == "" && activeCtx.MeshIP != "" {
			network = "mesh"
		}
	}
	if dc == "" {
		dc = "lab"
	}
	if env == "" {
		env = "staging"
	}
	if network == "" {
		network = "default"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Declarative UpNomad service manifest (`un deploy`)\n")
	fmt.Fprintf(&b, "name: %s\n", name)
	if project != "" {
		fmt.Fprintf(&b, "project: %s\n", project)
	}
	fmt.Fprintf(&b, "datacenter: %s\n", dc)
	fmt.Fprintf(&b, "type: service\n")
	fmt.Fprintf(&b, "tags:\n  - web\n\n")
	fmt.Fprintf(&b, "image: %s\n", image)
	fmt.Fprintf(&b, "replicas: %d\n", replicas)
	fmt.Fprintf(&b, "port: %d\n", port)
	fmt.Fprintf(&b, "network: %s\n", network)
	if strings.TrimSpace(opts.Domain) != "" {
		fmt.Fprintf(&b, "domains:\n  - %s\n", strings.TrimSpace(opts.Domain))
	} else {
		fmt.Fprintf(&b, "# domains:\n#   - app.example.com\n")
	}
	fmt.Fprintf(&b, "\nresources:\n  cpu: 250\n  memory: 256\n")
	fmt.Fprintf(&b, "\nplacement:\n  env: %s\n", env)
	if region != "" {
		fmt.Fprintf(&b, "  region: %s\n", region)
	}
	fmt.Fprintf(&b, "  spread: node\n")
	fmt.Fprintf(&b, "\nhealth:\n  path: /\n  interval: 10s\n  timeout: 2s\n")
	fmt.Fprintf(&b, "\nupdate:\n  max_parallel: 1\n  min_healthy_time: 10s\n  healthy_deadline: 3m\n  auto_revert: true\n")
	fmt.Fprintf(&b, "\n# Optional DB migration or prestart command:\n# prestart:\n#   command: [\"./migrate\"]\n")
	fmt.Fprintf(&b, "\n# Plain environment variables:\nenv_vars:\n  PORT: \"%d\"\n", port)
	fmt.Fprintf(&b, "\n# Optional .env file & Bitwarden Secrets (`bws`):\n# env_file: .env\n# bws:\n#   secrets:\n#     DATABASE_URL: DB_URL_STAGING\n")
	return b.String()
}

func resolveSpreadAttribute(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "node", "host":
		return "${node.unique.id}"
	case "region":
		return "${meta.region}"
	case "dc", "datacenter":
		return "${node.datacenter}"
	default:
		return strings.TrimSpace(raw)
	}
}

func writeConstraint(b *strings.Builder, indent, attr, op, val string) {
	fmt.Fprintf(b, "\n%sconstraint {\n", indent)
	fmt.Fprintf(b, "%s  attribute = %s\n", indent, hclQuote(attr))
	fmt.Fprintf(b, "%s  operator  = %s\n", indent, hclQuote(op))
	fmt.Fprintf(b, "%s  value     = %s\n", indent, hclQuote(val))
	fmt.Fprintf(b, "%s}\n", indent)
}

func writeHCLMap(b *strings.Builder, m map[string]string, indent string, secretKeys map[string]bool, showSecrets bool) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := m[k]
		if !showSecrets && secretKeys != nil && secretKeys[k] {
			val = "***REDACTED***"
		}
		fmt.Fprintf(b, "%s%s = %s\n", indent, hclQuote(k), hclQuoteLiteral(val))
	}
}

func hclQuote(s string) string {
	return strconv.Quote(s)
}

func hclQuoteLiteral(s string) string {
	escaped := strconv.Quote(s)
	// Escape HCL interpolation markers (`${` / `%{`) so literal passwords/URLs in env vars stay verbatim.
	escaped = strings.ReplaceAll(escaped, "${", "$${")
	escaped = strings.ReplaceAll(escaped, "%{", "%%{")
	return escaped
}

func hclStringList(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, it := range items {
		quoted = append(quoted, hclQuote(it))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func buildServiceTags(tags, domains []string) []string {
	out := cleanTags(tags)
	seen := make(map[string]bool, len(out))
	for _, t := range out {
		seen[strings.ToLower(t)] = true
	}
	for _, d := range domains {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		tag := "host=" + d
		if !seen[strings.ToLower(tag)] {
			seen[strings.ToLower(tag)] = true
			out = append(out, tag)
		}
	}
	return out
}

func cleanTags(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range in {
		for _, part := range strings.Split(raw, ",") {
			t := strings.TrimSpace(part)
			if t == "" || seen[strings.ToLower(t)] {
				continue
			}
			seen[strings.ToLower(t)] = true
			out = append(out, t)
		}
	}
	return out
}

func writeNomadVarTemplate(b *strings.Builder, varPath, dest string) {
	fmt.Fprintf(b, "\n      template {\n")
	fmt.Fprintf(b, "        data = <<-EOH\n")
	fmt.Fprintf(b, "        {{- with nomadVar %q -}}\n", varPath)
	fmt.Fprintf(b, "        {{- range $k, $v := . }}\n")
	fmt.Fprintf(b, "        {{ $k }}={{ $v }}\n")
	fmt.Fprintf(b, "        {{- end -}}\n")
	fmt.Fprintf(b, "        {{- end }}\n")
	fmt.Fprintf(b, "        EOH\n")
	fmt.Fprintf(b, "        destination = %s\n", hclQuote(dest))
	fmt.Fprintf(b, "        env         = true\n")
	fmt.Fprintf(b, "      }\n")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
