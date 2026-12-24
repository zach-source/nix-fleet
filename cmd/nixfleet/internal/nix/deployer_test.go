package nix

import (
	"context"
	"testing"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/ssh"
)

func TestCheckRebootNeeded(t *testing.T) {
	d := &Deployer{}
	ctx := context.Background()

	t.Run("kairos pending vs post-reboot vs clean", func(t *testing.T) {
		pending := ssh.NewMockClient()
		pending.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{
  "state_version": 1,
  "kairos": {
    "staged_image": "ghcr.io/stigenai/k0s-kairos/base:v4.9.3@sha256:1111111111111111111111111111111111111111111111111111111111111111",
    "staged_boot_id": "boot-1"
  }
}`, 0)
		pending.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-1\n", 0)

		needed, err := d.checkRebootNeeded(ctx, pending, inventory.BaseKairos)
		if err != nil {
			t.Fatalf("kairos pending error: %v", err)
		}
		if !needed {
			t.Fatal("expected reboot needed=true when staged_boot_id matches current boot_id")
		}
		if pending.CommandExecuted("/var/run/reboot-required") {
			t.Fatal("Kairos must not check /var/run/reboot-required")
		}

		rebooted := ssh.NewMockClient()
		rebooted.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{
  "state_version": 1,
  "kairos": {
    "staged_image": "ghcr.io/stigenai/k0s-kairos/base:v4.9.3@sha256:1111111111111111111111111111111111111111111111111111111111111111",
    "staged_boot_id": "boot-1"
  }
}`, 0)
		rebooted.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-2\n", 0)

		needed, err = d.checkRebootNeeded(ctx, rebooted, inventory.BaseKairos)
		if err != nil {
			t.Fatalf("kairos post-reboot error: %v", err)
		}
		if needed {
			t.Fatal("expected reboot needed=false after reboot")
		}

		clean := ssh.NewMockClient()
		clean.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{}`, 0)
		needed, err = d.checkRebootNeeded(ctx, clean, inventory.BaseKairos)
		if err != nil || needed {
			t.Fatalf("kairos clean: needed=%v err=%v", needed, err)
		}
	})

	t.Run("dgx ubuntu nixos darwin and unknown", func(t *testing.T) {
		dgx := ssh.NewMockClient()
		dgx.RegisterCommandOutput("test -f /var/run/reboot-required && echo yes || echo no", "yes\n", 0)
		needed, err := d.checkRebootNeeded(ctx, dgx, inventory.BaseDGX)
		if err != nil || !needed {
			t.Fatalf("dgx: needed=%v err=%v", needed, err)
		}

		ubu := ssh.NewMockClient()
		ubu.RegisterCommandOutput("test -f /var/run/reboot-required && echo yes || echo no", "no\n", 0)
		needed, err = d.checkRebootNeeded(ctx, ubu, inventory.BaseUbuntu)
		if err != nil || needed {
			t.Fatalf("ubuntu: needed=%v err=%v", needed, err)
		}

		nixos := ssh.NewMockClient()
		nixos.RegisterCommandOutput("\n\t\t\trunning=$(readlink /run/current-system/kernel)", "yes\n", 0)
		needed, err = d.checkRebootNeeded(ctx, nixos, inventory.BaseNixOS)
		if err != nil || !needed {
			t.Fatalf("nixos: needed=%v err=%v", needed, err)
		}

		darwin := ssh.NewMockClient()
		darwin.RegisterCommandOutput("\n\t\t\tif softwareupdate -l", "no\n", 0)
		needed, err = d.checkRebootNeeded(ctx, darwin, inventory.BaseDarwin)
		if err != nil || needed {
			t.Fatalf("darwin: needed=%v err=%v", needed, err)
		}

		if _, err := d.checkRebootNeeded(ctx, ssh.NewMockClient(), "plan9"); err == nil {
			t.Fatal("expected error for unknown base")
		}
	})
}

func TestParseGeneration(t *testing.T) {
	if got := parseGeneration("system-42-link"); got != 42 {
		t.Errorf("parseGeneration(system-42-link) = %d, want 42", got)
	}
	if got := parseGeneration("system-7"); got != 7 {
		t.Errorf("parseGeneration(system-7) = %d, want 7", got)
	}
	if got := parseGeneration("invalid"); got != 0 {
		t.Errorf("parseGeneration(invalid) = %d, want 0", got)
	}
}
