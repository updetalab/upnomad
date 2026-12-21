package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseSSHTarget(t *testing.T) {
	got, err := ParseSSHTarget("ubuntu@103.10.20.30:22145", 0, "")
	if err != nil {
		t.Fatalf("ParseSSHTarget: %v", err)
	}
	if got.User != "ubuntu" || got.Host != "103.10.20.30" || got.Port != 22145 {
		t.Fatalf("unexpected target: %+v", got)
	}

	override, err := ParseSSHTarget("root@10.0.0.5", 2222, "/tmp/key")
	if err != nil {
		t.Fatalf("ParseSSHTarget override: %v", err)
	}
	if override.Port != 2222 || override.KeyPath != "/tmp/key" {
		t.Fatalf("unexpected override: %+v", override)
	}
}

func TestContextStoreLifecycleAndPriority(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")
	t.Setenv("NOMAD_TOKEN", "")

	tokFile := filepath.Join(tmp, "tokens.yml")
	if err := os.WriteFile(tokFile, []byte("nomad_operator_token: tok-abc-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := LoadStore()
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	st.Contexts["nat-lab"] = &ContextSpec{
		Name:       "nat-lab",
		Datacenter: "lab",
		TokenFile:  tokFile,
	}
	st.Contexts["other"] = &ContextSpec{Name: "other", Datacenter: "dc2"}
	st.Current = "nat-lab"
	if err := SaveStore(st); err != nil {
		t.Fatalf("SaveStore: %v", err)
	}

	active, src, err := ResolveActiveContext("")
	if err != nil || active == nil || active.Name != "nat-lab" || src != "saved" {
		t.Fatalf("unexpected ResolveActiveContext(saved): active=%v src=%q err=%v", active, src, err)
	}

	tok, err := active.ResolveToken()
	if err != nil || tok != "tok-abc-123" {
		t.Fatalf("unexpected ResolveToken: %q err=%v", tok, err)
	}

	t.Setenv("UN_CONTEXT", "other")
	active, src, err = ResolveActiveContext("")
	if err != nil || active == nil || active.Name != "other" || src != "env UN_CONTEXT" {
		t.Fatalf("unexpected env override: active=%v src=%q err=%v", active, src, err)
	}

	active, src, err = ResolveActiveContext("all")
	if err != nil || active != nil || src != "flag -c" {
		t.Fatalf("expected nil context for -c all: active=%v src=%q err=%v", active, src, err)
	}
}
