package osupdate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/ssh"
)

// ErrUnsupportedOperation is returned when an OS-update operation is not
// supported by the target host's base OS driver.
var ErrUnsupportedOperation = errors.New("unsupported operation for OS base")

// CheckOptions configures per-base pending update checks.
type CheckOptions struct {
	TargetImage string
	Registry    string
}

// ApplyOptions configures per-base OS update application.
type ApplyOptions struct {
	SecurityOnly    bool
	DistUpgrade     bool
	TargetImage     string // Kairos OCI image ref
	AllowMutableTag bool   // Kairos: override @sha256: requirement
}

// Driver abstracts OS update operations across supported NixFleet OS bases.
type Driver interface {
	Base() string
	CheckPendingUpdates(ctx context.Context, client Execer, opts CheckOptions) (*PendingUpdates, error)
	ApplyUpdates(ctx context.Context, client Execer, opts ApplyOptions) (*UpdateResult, error)
	IsRebootRequired(ctx context.Context, client Execer) (bool, error)
	ScheduleReboot(ctx context.Context, client Execer, delay time.Duration) error
	CancelReboot(ctx context.Context, client Execer) error
	Cleanup(ctx context.Context, client Execer) error
	ConfigurePolicy(ctx context.Context, client Execer, config PolicyConfig) error
}

// DriverForBase returns the OS update driver for a host base.
func DriverForBase(base string) (Driver, error) {
	switch base {
	case inventory.BaseUbuntu:
		return &AptDriver{updater: NewUpdater()}, nil
	case inventory.BaseKairos:
		return &KairosDriver{}, nil
	case inventory.BaseNixOS:
		return &NixOSDriver{}, nil
	default:
		return nil, fmt.Errorf("base %q does not support OS updates", base)
	}
}

// AptDriver implements Driver for Ubuntu hosts managed via APT.
type AptDriver struct {
	updater *Updater
}

// NewAptDriver creates an AptDriver backed by a new Updater.
func NewAptDriver() *AptDriver {
	return &AptDriver{updater: NewUpdater()}
}

func (d *AptDriver) Base() string { return inventory.BaseUbuntu }

// Updater returns the underlying APT Updater.
func (d *AptDriver) Updater() *Updater { return d.updater }

func (d *AptDriver) CheckPendingUpdates(ctx context.Context, client Execer, _ CheckOptions) (*PendingUpdates, error) {
	return d.updater.CheckPendingUpdates(ctx, client)
}

func (d *AptDriver) ApplyUpdates(ctx context.Context, client Execer, opts ApplyOptions) (*UpdateResult, error) {
	if opts.SecurityOnly {
		return d.updater.ApplySecurityUpdates(ctx, client)
	}
	if opts.DistUpgrade {
		return d.updater.ApplyDistUpgrade(ctx, client)
	}
	return d.updater.ApplyAllUpdates(ctx, client)
}

func (d *AptDriver) IsRebootRequired(ctx context.Context, client Execer) (bool, error) {
	return d.updater.IsRebootRequired(ctx, client)
}

func (d *AptDriver) ScheduleReboot(ctx context.Context, client Execer, delay time.Duration) error {
	return d.updater.ScheduleReboot(ctx, client, delay)
}

func (d *AptDriver) CancelReboot(ctx context.Context, client Execer) error {
	return d.updater.CancelReboot(ctx, client)
}

func (d *AptDriver) Cleanup(ctx context.Context, client Execer) error {
	return d.updater.Cleanup(ctx, client)
}

func (d *AptDriver) ConfigurePolicy(ctx context.Context, client Execer, config PolicyConfig) error {
	return d.updater.ConfigurePolicy(ctx, client, config)
}

// NixOSDriver implements Driver for NixOS hosts (which update via Nix flakes,
// never apt-get or kairos-agent).
type NixOSDriver struct{}

func (d *NixOSDriver) Base() string { return inventory.BaseNixOS }

func (d *NixOSDriver) CheckPendingUpdates(_ context.Context, _ Execer, _ CheckOptions) (*PendingUpdates, error) {
	return &PendingUpdates{}, nil
}

func (d *NixOSDriver) ApplyUpdates(_ context.Context, _ Execer, _ ApplyOptions) (*UpdateResult, error) {
	return nil, fmt.Errorf("%w: nixos hosts are updated via 'nixfleet nix update' and 'nixfleet apply'", ErrUnsupportedOperation)
}

func (d *NixOSDriver) IsRebootRequired(ctx context.Context, client Execer) (bool, error) {
	res, err := client.Exec(ctx, "RUNNING=$(readlink /run/current-system 2>/dev/null || true); BOOTED=$(readlink /run/booted-system 2>/dev/null || true); if [ -n \"$BOOTED\" ] && [ \"$RUNNING\" != \"$BOOTED\" ]; then echo yes; else echo no; fi")
	if err != nil {
		return false, fmt.Errorf("failed to check NixOS reboot status: %w", err)
	}
	if res == nil {
		return false, nil
	}
	return strings.TrimSpace(res.Stdout) == "yes", nil
}

func (d *NixOSDriver) ScheduleReboot(ctx context.Context, client Execer, delay time.Duration) error {
	minutes := int(delay.Minutes())
	if minutes < 1 {
		minutes = 1
	}
	res, err := client.ExecSudo(ctx, ssh.RebootCommand(minutes, "NixFleet scheduled reboot"))
	if err != nil {
		return fmt.Errorf("failed to schedule reboot: %w", err)
	}
	if res == nil || res.ExitCode != 0 {
		msg := ""
		if res != nil {
			msg = strings.TrimSpace(res.Stdout + res.Stderr)
		}
		return fmt.Errorf("reboot not scheduled: %s", msg)
	}
	return nil
}

func (d *NixOSDriver) CancelReboot(ctx context.Context, client Execer) error {
	res, err := client.ExecSudo(ctx, ssh.CancelRebootCommand("NixFleet cancelled scheduled reboot"))
	if err != nil {
		return fmt.Errorf("failed to cancel reboot: %w", err)
	}
	if res != nil && res.ExitCode != 0 && !strings.Contains(res.Stderr, "No scheduled shutdown") {
		return fmt.Errorf("failed to cancel reboot: %s", res.Stderr)
	}
	return nil
}

func (d *NixOSDriver) Cleanup(_ context.Context, _ Execer) error {
	return fmt.Errorf("%w: nixos hosts do not support apt cleanup", ErrUnsupportedOperation)
}

func (d *NixOSDriver) ConfigurePolicy(_ context.Context, _ Execer, _ PolicyConfig) error {
	return fmt.Errorf("%w: nixos hosts do not use apt unattended-upgrades policy", ErrUnsupportedOperation)
}
