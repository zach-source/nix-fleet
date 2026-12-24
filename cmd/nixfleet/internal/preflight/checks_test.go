package preflight

import (
	"context"
	"strings"
	"testing"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/ssh"
)

func TestStoreVerificationRejectsRemoteFailure(t *testing.T) {
	client := ssh.NewMockClient()
	client.RegisterCommandOutput("sudo nix-store --verify --check-contents", "verification interrupted", 7)
	client.RegisterCommandOutput("nix --version", "nix fixture", 0)
	got := NewChecker().checkNixStore(context.Background(), client)
	if got.Passed {
		t.Fatal("failed store verification passed preflight")
	}
}

func registerBasePreflightPass(client *ssh.MockClient) {
	client.RegisterCommandOutput("echo 'nixfleet-preflight-ok'", "nixfleet-preflight-ok\n", 0)
	client.RegisterCommandOutput("sudo -n true", "", 0)
	client.RegisterCommandOutput("df -k /nix ", "10485760\n", 0) // 10GB
	client.RegisterCommandOutput("df -k /var ", "2097152\n", 0)  // 2GB
	client.RegisterCommandOutput("systemctl is-active nix-daemon", "active\n", 0)
	client.RegisterCommandOutput("nix --version", "nix (Nix) 2.24.0\n", 0)
}

func registerKairosPass(client *ssh.MockClient) {
	registerBasePreflightPass(client)
	client.RegisterCommandOutput("df -k /var/lib/nixfleet ", "13189012\n", 0) // ~12.6GB persistent
	client.RegisterCommandOutput("sudo command -v kairos-agent", "/usr/bin/kairos-agent\n", 0)
	client.RegisterCommandOutput("sudo kairos-agent state", "boot: active_boot\nin_ram: false\nwrite_protected: false\nkairos:\n  version: v4.9.3\n  flavor: ubuntu-24.04\n", 0)
	client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "ok:/nix ext4 rw,relatime\nok:/var/lib/nixfleet ext4 rw,relatime\n", 0)
}

func findCheck(res *PreflightResults, name string) (CheckResult, bool) {
	for _, c := range res.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return CheckResult{}, false
}

func TestKairosPreflightAllPass(t *testing.T) {
	client := ssh.NewMockClient()
	registerKairosPass(client)

	res, err := NewChecker().runAll(context.Background(), client, "kairos-1", inventory.BaseKairos)
	if err != nil {
		t.Fatalf("runAll: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected all Kairos preflight checks to pass, got %+v", res.Checks)
	}
	for _, name := range []string{"nix_daemon", "kairos_agent", "kairos_persistent_mounts"} {
		if c, ok := findCheck(res, name); !ok || !c.Passed {
			t.Errorf("expected check %s to pass, got ok=%v check=%+v", name, ok, c)
		}
	}
}

func TestKairosPreflightFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("in_ram true rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo kairos-agent state", "boot: livecd_boot\nin_ram: true\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when in_ram is true")
		}
		c, _ := findCheck(res, "kairos_agent")
		if c.Passed || !strings.Contains(c.Message, "RAM") {
			t.Fatalf("unexpected kairos_agent result: %+v", c)
		}
	})

	t.Run("missing kairos-agent rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo command -v kairos-agent", "", 1)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when kairos-agent is missing")
		}
		c, _ := findCheck(res, "kairos_agent")
		if c.Passed {
			t.Fatalf("expected kairos_agent failure, got %+v", c)
		}
	})

	t.Run("/nix not_mounted rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "not_mounted:/nix\nok:/var/lib/nixfleet ext4 rw,relatime\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when /nix is not mounted")
		}
		c, _ := findCheck(res, "kairos_persistent_mounts")
		if c.Passed || !strings.Contains(c.Details, "/nix") {
			t.Fatalf("unexpected mounts check: %+v", c)
		}
	})

	t.Run("/var/lib/nixfleet tmpfs rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "ok:/nix ext4 rw\nok:/var/lib/nixfleet tmpfs rw,nosuid\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when /var/lib/nixfleet is tmpfs")
		}
		c, _ := findCheck(res, "kairos_persistent_mounts")
		if c.Passed || !strings.Contains(c.Details, "tmpfs") {
			t.Fatalf("unexpected mounts check: %+v", c)
		}
	})

	t.Run("read-only mount rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "ok:/nix ext4 ro,relatime\nok:/var/lib/nixfleet ext4 rw\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when /nix is read-only")
		}
		c, _ := findCheck(res, "kairos_persistent_mounts")
		if c.Passed || !strings.Contains(c.Details, "read-only") {
			t.Fatalf("unexpected mounts check: %+v", c)
		}
	})

	t.Run("stacked ephemeral overmount rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "ok:/nix ext4 rw,relatime\nok:/nix tmpfs rw\nok:/var/lib/nixfleet ext4 rw,relatime\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when /nix has a stacked tmpfs overmount")
		}
		c, _ := findCheck(res, "kairos_persistent_mounts")
		if c.Passed || !strings.Contains(c.Details, "tmpfs") {
			t.Fatalf("unexpected mounts check: %+v", c)
		}
		if !client.CommandExecuted("while IFS= read -r line") {
			t.Fatalf("expected per-line findmnt tagging loop, got %v", client.ExecLog)
		}
	})

	t.Run("stacked read-only overmount rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "ok:/nix ext4 rw,relatime\nok:/nix ext4 ro\nok:/var/lib/nixfleet ext4 rw,relatime\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when /nix has a stacked read-only overmount")
		}
		c, _ := findCheck(res, "kairos_persistent_mounts")
		if c.Passed || !strings.Contains(c.Details, "read-only") {
			t.Fatalf("unexpected mounts check: %+v", c)
		}
	})

	t.Run("untagged or unexpected findmnt line rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("sudo for p in /nix /var/lib/nixfleet;", "ok:/nix ext4 rw,relatime\n/nix tmpfs rw\nok:/var/lib/nixfleet ext4 rw,relatime\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure on untagged findmnt line")
		}
		c, _ := findCheck(res, "kairos_persistent_mounts")
		if c.Passed || !strings.Contains(c.Details, "unexpected findmnt output") {
			t.Fatalf("unexpected mounts check: %+v", c)
		}
	})

	t.Run("nix-daemon inactive rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("systemctl is-active nix-daemon", "inactive\n", 3)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when nix-daemon is inactive")
		}
		c, _ := findCheck(res, "nix_daemon")
		if c.Passed {
			t.Fatalf("expected nix_daemon failure, got %+v", c)
		}
	})

	t.Run("small /var RAM overlay ignored when /var/lib/nixfleet has space", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		// Simulate 4 GiB Kairos host where /var overlay is 977 MiB (< 1 GiB)
		// while persistent /var/lib/nixfleet has 12.6 GiB.
		client.RegisterCommandOutput("df -k /var ", "999340\n", 0)
		client.RegisterCommandOutput("df -k /var/lib/nixfleet ", "13189012\n", 0)

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if !res.Passed {
			t.Fatalf("expected Kairos preflight to pass using /var/lib/nixfleet, got %+v", res.Checks)
		}
		if !client.CommandExecuted("df -k /var/lib/nixfleet") {
			t.Fatalf("expected df -k /var/lib/nixfleet check, got %v", client.ExecLog)
		}
		if !client.CommandExecuted("/nix/var/nix/profiles/default/bin/nix --version") {
			t.Fatalf("expected fallback nix path in checkNixDaemon, got %v", client.ExecLog)
		}
	})

	t.Run("low /var/lib/nixfleet disk space rejected", func(t *testing.T) {
		client := ssh.NewMockClient()
		registerKairosPass(client)
		client.RegisterCommandOutput("df -k /var/lib/nixfleet ", "524288\n", 0) // 512 MiB

		res, err := NewChecker().runAll(ctx, client, "kairos-1", inventory.BaseKairos)
		if err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if res.Passed {
			t.Fatal("expected failure when /var/lib/nixfleet has < 1GB")
		}
		c, _ := findCheck(res, "disk_space_var")
		if c.Passed || !strings.Contains(c.Message, "/var/lib/nixfleet") {
			t.Fatalf("unexpected disk_space_var result: %+v", c)
		}
	})
}

func TestDGXPreflightRunsNixDaemonViaNormalizeBase(t *testing.T) {
	client := ssh.NewMockClient()
	registerBasePreflightPass(client)

	res, err := NewChecker().runAll(context.Background(), client, "dgx-1", inventory.BaseDGX)
	if err != nil {
		t.Fatalf("runAll: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected DGX preflight pass, got %+v", res.Checks)
	}
	if c, ok := findCheck(res, "nix_daemon"); !ok || !c.Passed {
		t.Fatalf("expected nix_daemon check on DGX, got ok=%v check=%+v", ok, c)
	}
	if _, ok := findCheck(res, "kairos_agent"); ok {
		t.Fatal("DGX must not run kairos_agent check")
	}
}
