package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
)

func runCLIForTest(args ...string) (string, string, error) {
	cmd := NewRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestCLIUnknownSubcommandAndMissingArgsDifferentiation(t *testing.T) {
	t.Run("group help without args succeeds", func(t *testing.T) {
		out, _, err := runCLIForTest("vm")
		if err != nil {
			t.Fatalf("expected nil error for `un vm`, got %v", err)
		}
		if !strings.Contains(out, "Available Commands:") || !strings.Contains(out, "register") {
			t.Fatalf("expected `un vm` help output, got:\n%s", out)
		}
	})

	t.Run("accidental extra arg or double prefix on parent command fails clearly", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "./bin/un", "vm", "register")
		if err == nil {
			t.Fatalf("expected error for unknown subcommand")
		}
		msg := err.Error()
		if !strings.Contains(msg, "unknown command \"./bin/un\" for `un vm`") || !strings.Contains(msg, "available subcommands:") {
			t.Fatalf("unexpected error message: %s", msg)
		}
	})

	t.Run("typo on parent command suggests matching subcommand", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "regster")
		if err == nil {
			t.Fatalf("expected error for typo subcommand")
		}
		if !strings.Contains(err.Error(), `did you mean "register"`) {
			t.Fatalf("expected typo suggestion, got: %v", err)
		}
	})

	t.Run("context parent rejects unknown subcommand", func(t *testing.T) {
		_, _, err := runCLIForTest("context", "bogus")
		if err == nil || !strings.Contains(err.Error(), "unknown command \"bogus\" for `un context`") {
			t.Fatalf("expected unknown command error on context, got: %v", err)
		}
	})

	t.Run("vm register with 0 args reports both missing placeholders", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "register")
		if err == nil {
			t.Fatalf("expected missing args error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "<name>, <user@host[:port]>") {
			t.Fatalf("expected both missing placeholders, got: %s", msg)
		}
	})

	t.Run("vm register with 1 arg identifies missing SSH target and shows provided name and flags", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "register", "dd")
		if err == nil {
			t.Fatalf("expected missing target error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "missing required argument(s) <user@host[:port]>") ||
			!strings.Contains(msg, `<name>="dd"`) ||
			!strings.Contains(msg, "flags  :") ||
			!strings.Contains(msg, "--role") {
			t.Fatalf("expected specific missing arg message with flags, got: %s", msg)
		}
		if strings.Contains(msg, "example: un vm register worker01 ubuntu@203.0.113.11:20250 -i ~/.ssh/id_ed25519 --copy-id") {
			t.Fatalf("base example should not require --copy-id, got: %s", msg)
		}
	})

	t.Run("vm register with too many args reports extra arg", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "register", "dd", "ubuntu@1.2.3.4", "extra")
		if err == nil || !strings.Contains(err.Error(), `unexpected extra argument(s) "extra"`) {
			t.Fatalf("expected extra arg error, got: %v", err)
		}
	})

	t.Run("zero-arg leaf command rejects stray positional arg", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "ls", "stray")
		if err == nil || !strings.Contains(err.Error(), `unexpected argument(s) "stray"`) {
			t.Fatalf("expected unexpected arg error on `un vm ls`, got: %v", err)
		}
	})
}

func TestCheckVMCollision(t *testing.T) {
	st := &config.VMStore{
		VMs: map[string]*config.VMSpec{
			"dua": {
				Name:    "dua",
				Role:    "stock",
				Context: "lab",
				SSH:     config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
				MeshIP:  "100.107.61.39",
			},
		},
	}

	if err := checkVMCollision(st, "dua", config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250}, "", false); err == nil ||
		!strings.Contains(err.Error(), `VM alias "dua" is already registered`) {
		t.Fatalf("expected duplicate alias error, got: %v", err)
	}

	if err := checkVMCollision(st, "tiga", config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250}, "", false); err == nil ||
		!strings.Contains(err.Error(), `already registered under alias "dua"`) {
		t.Fatalf("expected duplicate SSH endpoint error, got: %v", err)
	}

	if err := checkVMCollision(st, "tiga", config.SSHTarget{User: "ubuntu", Host: "10.0.0.5", Port: 22}, "100.107.61.39", false); err == nil ||
		!strings.Contains(err.Error(), `mesh IP 100.107.61.39 is already registered under alias "dua"`) {
		t.Fatalf("expected duplicate mesh IP error, got: %v", err)
	}

	if err := checkVMCollision(st, "dua", config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250}, "100.107.61.39", true); err != nil {
		t.Fatalf("expected --force to bypass collision check, got: %v", err)
	}
}
