package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/db"
)

type fakeBWS struct {
	secrets map[string]db.BWSSecret
}

func (f *fakeBWS) ListSecrets(_ context.Context, _ string) (map[string]db.BWSSecret, error) {
	return f.secrets, nil
}

func (f *fakeBWS) UpsertSecret(_ context.Context, _, _, _, _ string) (string, error) {
	return "created", nil
}

func TestLoadValidateResolveAndCompileHCL(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("# db config\nexport API_KEY=\"secret-${key}\"\nPORT='8080'\n"), 0600); err != nil {
		t.Fatal(err)
	}

	manifestYAML := `name: web-api
project: updeta
datacenter: lab
tags: [api, public]
image: ghcr.io/updetalab/web-api:v1.2.3
command: ["./server", "--serve"]
replicas: 2
port: 3000
network: mesh
domains:
  - api.updeta.id
resources:
  cpu: 300
  memory: 512
placement:
  env: prod
  region: germany
  spread: node
health:
  path: /healthz
  interval: 15s
  timeout: 3s
update:
  max_parallel: 1
  auto_revert: true
prestart:
  command: ["./migrate", "up"]
env_vars:
  APP_ENV: prod
  PORT: "3000"
env_file: .env
bws:
  project_id: proj-123
  secrets:
    DATABASE_URL: DB_URL_PROD
`
	manifestPath := filepath.Join(dir, "un.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifestYAML), 0644); err != nil {
		t.Fatal(err)
	}

	m, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("BWS_ACCESS_TOKEN", "bws-test-token")
	// Fake lookup won't inspect PATH unless bws binary check triggers, so test BWS binary check fallback cleanly.
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "bws")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	bwsMock := &fakeBWS{
		secrets: map[string]db.BWSSecret{
			"DB_URL_PROD": {ID: "1", Key: "DB_URL_PROD", Value: "postgresql://u:p@100.1.2.3:6432/app"},
		},
	}

	res, err := ResolveEnv(context.Background(), m, dir, bwsMock, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.FromEnvVars != 2 || res.FromEnvFile != 2 || res.FromBWS != 1 {
		t.Fatalf("unexpected env source counts: %+v", res)
	}
	// .env overrides env_vars PORT=3000 -> 8080
	if res.Values["PORT"] != "8080" || res.Values["DATABASE_URL"] != "postgresql://u:p@100.1.2.3:6432/app" {
		t.Fatalf("unexpected resolved env values: %+v", res.Values)
	}

	maskedHCL := CompileHCL(m, res, false)
	for _, want := range []string{
		`job "web-api"`,
		`"project" = "updeta"`,
		`attribute = "${meta.env}"`,
		`value     = "prod"`,
		`attribute = "${node.unique.id}"`,
		`host_network = "mesh"`,
		`provider = "nomad"`,
		`tags     = ["api", "public", "host=api.updeta.id"]`,
		`path     = "/healthz"`,
		`auto_revert       = true`,
		`hook    = "prestart"`,
		`"DATABASE_URL" = "***REDACTED***"`,
		`"APP_ENV" = "prod"`,
	} {
		if !strings.Contains(maskedHCL, want) {
			t.Fatalf("masked HCL missing %q:\n%s", want, maskedHCL)
		}
	}

	fullHCL := CompileHCL(m, res, true)
	if !strings.Contains(fullHCL, `"API_KEY" = "secret-$${key}"`) {
		t.Fatalf("expected HCL interpolation escaping for secret value, got:\n%s", fullHCL)
	}
	if !strings.Contains(fullHCL, `"DATABASE_URL" = "postgresql://u:p@100.1.2.3:6432/app"`) {
		t.Fatalf("expected unmasked BWS secret in full HCL, got:\n%s", fullHCL)
	}
}

func TestManifestValidationErrors(t *testing.T) {
	bad := &Manifest{Name: "Bad_Name", Image: "nginx"}
	bad.ApplyDefaults()
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected error for uppercase/underscore job name")
	}

	noImg := &Manifest{Name: "good-app"}
	noImg.ApplyDefaults()
	if err := noImg.Validate(); err == nil {
		t.Fatalf("expected error for missing image")
	}

	badDur := &Manifest{
		Name:   "good-app",
		Image:  "nginx",
		Health: HealthSpec{Interval: "not-a-duration"},
	}
	badDur.ApplyDefaults()
	if err := badDur.Validate(); err == nil {
		t.Fatalf("expected error for invalid health.interval duration")
	}
}

func TestScaffoldYAMLInheritsContext(t *testing.T) {
	ctx := &config.ContextSpec{
		Project:    "updeta",
		Datacenter: "prod-eu",
		Env:        "prod",
		Region:     "germany",
		MeshIP:     "100.110.126.112",
	}
	yml := ScaffoldYAML(InitOptions{
		Name:     "billing-api",
		Image:    "ghcr.io/updetalab/billing:v2",
		Port:     4000,
		Replicas: 2,
		Domain:   "billing.updeta.id",
	}, ctx)

	for _, want := range []string{
		"name: billing-api",
		"project: updeta",
		"datacenter: prod-eu",
		"network: mesh",
		"  env: prod",
		"  region: germany",
		"  - billing.updeta.id",
	} {
		if !strings.Contains(yml, want) {
			t.Fatalf("scaffolded YAML missing %q:\n%s", want, yml)
		}
	}
}

func TestVolumesAndNomadVarTemplateCompilation(t *testing.T) {
	m := &Manifest{
		Name:        "stateful-api",
		Image:       "ghcr.io/updetalab/api:v2",
		SecretsMode: "nomad-var",
		Volumes: []VolumeSpec{
			{Name: "uploads", Source: "halalsyst-uploads", Type: "host", Destination: "/app/uploads"},
		},
		Prestart: &PrestartSpec{Command: []string{"./migrate"}},
		EnvVars:  map[string]string{"APP_ENV": "prod"},
	}
	m.ApplyDefaults()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}

	env := EnvResolution{
		Values:     map[string]string{"APP_ENV": "prod", "DB_PASSWORD": "ultra-secret-password"},
		SecretKeys: map[string]bool{"DB_PASSWORD": true},
	}

	hcl := CompileHCL(m, env, true)
	for _, want := range []string{
		`volume "uploads"`,
		`source    = "halalsyst-uploads"`,
		`destination = "/app/uploads"`,
		`nomadVar "nomad/jobs/stateful-api"`,
		`destination = "secrets/app.env"`,
		`destination = "secrets/prestart.env"`,
		`"APP_ENV" = "prod"`,
	} {
		if !strings.Contains(hcl, want) {
			t.Fatalf("expected %q in HCL:\n%s", want, hcl)
		}
	}
	if strings.Contains(hcl, "ultra-secret-password") {
		t.Fatalf("nomad-var mode must NOT embed secret values in HCL:\n%s", hcl)
	}
}
