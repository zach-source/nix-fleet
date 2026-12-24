package osupdate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/ssh"
)

func TestDriverForBase(t *testing.T) {
	if d, err := DriverForBase(inventory.BaseUbuntu); err != nil || d.Base() != inventory.BaseUbuntu {
		t.Fatalf("ubuntu: d=%v err=%v", d, err)
	} else if _, ok := d.(*AptDriver); !ok {
		t.Fatalf("expected *AptDriver, got %T", d)
	}

	if d, err := DriverForBase(inventory.BaseKairos); err != nil || d.Base() != inventory.BaseKairos {
		t.Fatalf("kairos: d=%v err=%v", d, err)
	} else if _, ok := d.(*KairosDriver); !ok {
		t.Fatalf("expected *KairosDriver, got %T", d)
	}

	if d, err := DriverForBase(inventory.BaseNixOS); err != nil || d.Base() != inventory.BaseNixOS {
		t.Fatalf("nixos: d=%v err=%v", d, err)
	} else if _, ok := d.(*NixOSDriver); !ok {
		t.Fatalf("expected *NixOSDriver, got %T", d)
	}

	for _, base := range []string{inventory.BaseDGX, inventory.BaseDarwin, inventory.BaseSynology, inventory.BaseNetwork, "unknown"} {
		if d, err := DriverForBase(base); err == nil || d != nil {
			t.Errorf("expected error for base %q, got d=%v err=%v", base, d, err)
		}
	}
}

func TestNixOSDriverSafety(t *testing.T) {
	ctx := context.Background()
	d := &NixOSDriver{}

	client := ssh.NewMockClient()
	pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{})
	if err != nil {
		t.Fatalf("CheckPendingUpdates: %v", err)
	}
	if pending.TotalCount != 0 || len(client.ExecLog) != 0 {
		t.Fatalf("expected 0 pending and zero SSH commands, got count=%d log=%v", pending.TotalCount, client.ExecLog)
	}

	if _, err := d.ApplyUpdates(ctx, client, ApplyOptions{}); !errors.Is(err, ErrUnsupportedOperation) {
		t.Errorf("ApplyUpdates err = %v, want ErrUnsupportedOperation", err)
	}
	if err := d.ConfigurePolicy(ctx, client, DefaultPolicyConfig(PolicySecurityDaily)); !errors.Is(err, ErrUnsupportedOperation) {
		t.Errorf("ConfigurePolicy err = %v, want ErrUnsupportedOperation", err)
	}
	if err := d.Cleanup(ctx, client); !errors.Is(err, ErrUnsupportedOperation) {
		t.Errorf("Cleanup err = %v, want ErrUnsupportedOperation", err)
	}
	if len(client.ExecLog) != 0 {
		t.Fatalf("NixOSDriver must not run commands on unsupported operations, got %v", client.ExecLog)
	}

	client.RegisterCommandOutput("RUNNING=$(readlink /run/current-system", "yes\n", 0)
	reboot, err := d.IsRebootRequired(ctx, client)
	if err != nil || !reboot {
		t.Fatalf("IsRebootRequired: reboot=%v err=%v", reboot, err)
	}
	if client.CommandExecuted("/var/run/reboot-required") || client.CommandExecuted("apt-get") || client.CommandExecuted("kairos-agent") {
		t.Fatalf("NixOSDriver executed forbidden command: %v", client.ExecLog)
	}
}

func TestAptDriverWithMockClient(t *testing.T) {
	ctx := context.Background()
	d := NewAptDriver()

	t.Run("CheckPendingUpdates and IsRebootRequired", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo apt-get update", "", 0)
		client.RegisterCommandOutput("apt list --upgradable", "openssl/noble-security 3.0.13-1 amd64 [upgradable from: 3.0.13-0]\nnginx/noble-updates 1.24.0-2 amd64 [upgradable from: 1.24.0-1]\n", 0)
		client.RegisterCommandOutput("test -f /var/run/reboot-required", "yes\n", 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 2 || len(pending.SecurityUpdates) != 1 || len(pending.RegularUpdates) != 1 {
			t.Fatalf("unexpected pending updates: %+v", pending)
		}
		if reboot, err := d.IsRebootRequired(ctx, client); err != nil || !reboot {
			t.Fatalf("IsRebootRequired: reboot=%v err=%v", reboot, err)
		}
	})

	t.Run("ApplyUpdates variants", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo unattended-upgrade -v", "Packages that will be upgraded: openssl\n", 0)
		client.RegisterCommandOutput("test -f /var/run/reboot-required", "no\n", 0)
		res, err := d.ApplyUpdates(ctx, client, ApplyOptions{SecurityOnly: true})
		if err != nil || !res.Success || len(res.PackagesUpdated) != 1 {
			t.Fatalf("SecurityOnly: res=%+v err=%v", res, err)
		}

		client = ssh.NewMockClient()
		client.RegisterCommandOutput("sudo apt-get update", "", 0)
		client.RegisterCommandOutput("apt list --upgradable", "nginx/noble-updates 1.24.0-2 amd64 [upgradable from: 1.24.0-1]\n", 0)
		client.RegisterCommandOutput("sudo DEBIAN_FRONTEND=noninteractive apt-get upgrade", "", 0)
		client.RegisterCommandOutput("test -f /var/run/reboot-required", "yes\n", 0)
		res, err = d.ApplyUpdates(ctx, client, ApplyOptions{})
		if err != nil || !res.Success || !res.RebootRequired || len(res.PackagesUpdated) != 1 {
			t.Fatalf("AllUpdates: res=%+v err=%v", res, err)
		}

		client = ssh.NewMockClient()
		client.RegisterCommandOutput("sudo DEBIAN_FRONTEND=noninteractive apt-get dist-upgrade", "The following packages will be upgraded:\n  linux-image-generic\n1 upgraded, 0 newly installed.\n", 0)
		client.RegisterCommandOutput("test -f /var/run/reboot-required", "yes\n", 0)
		res, err = d.ApplyUpdates(ctx, client, ApplyOptions{DistUpgrade: true})
		if err != nil || !res.Success || len(res.PackagesUpdated) != 1 {
			t.Fatalf("DistUpgrade: res=%+v err=%v", res, err)
		}
	})

	t.Run("Holds Policy Cleanup Reboot", func(t *testing.T) {
		client := ssh.NewMockClient()
		if err := d.Updater().HoldPackages(ctx, client, []string{"linux-image-generic"}); err != nil {
			t.Fatalf("HoldPackages: %v", err)
		}
		if !client.CommandExecuted("sudo apt-mark hold linux-image-generic") {
			t.Fatalf("missing apt-mark hold in %v", client.ExecLog)
		}
		if err := d.Updater().UnholdPackages(ctx, client, []string{"linux-image-generic"}); err != nil {
			t.Fatalf("UnholdPackages: %v", err)
		}
		if !client.CommandExecuted("sudo apt-mark unhold linux-image-generic") {
			t.Fatalf("missing apt-mark unhold in %v", client.ExecLog)
		}

		if err := d.ConfigurePolicy(ctx, client, DefaultPolicyConfig(PolicySecurityDaily)); err != nil {
			t.Fatalf("ConfigurePolicy: %v", err)
		}
		if !client.CommandExecuted("/etc/apt/apt.conf.d/50unattended-upgrades-nixfleet") {
			t.Fatalf("expected apt config write, got %v", client.ExecLog)
		}

		if err := d.Cleanup(ctx, client); err != nil {
			t.Fatalf("Cleanup: %v", err)
		}
		if !client.CommandExecuted("sudo apt-get autoremove -y") || !client.CommandExecuted("sudo apt-get clean") {
			t.Fatalf("expected apt cleanup commands, got %v", client.ExecLog)
		}

		if err := d.ScheduleReboot(ctx, client, 5*time.Minute); err != nil {
			t.Fatalf("ScheduleReboot: %v", err)
		}
		if !client.CommandExecuted("shutdown -r +5") {
			t.Fatalf("expected shutdown -r +5, got %v", client.ExecLog)
		}
		if err := d.CancelReboot(ctx, client); err != nil {
			t.Fatalf("CancelReboot: %v", err)
		}
		if !strings.Contains(strings.Join(client.ExecLog, "\n"), "shutdown -c") {
			t.Fatalf("expected shutdown -c, got %v", client.ExecLog)
		}
	})
}
