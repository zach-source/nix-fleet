package nix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/nixfleet/nixfleet/internal/hostlock"
	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/reboot"
	"github.com/nixfleet/nixfleet/internal/ssh"
	"github.com/nixfleet/nixfleet/internal/state"
)

// nix on a managed host, where Nix came from the multi-user installer. The
// absolute paths matter: a non-interactive SSH session does not source
// /etc/profile.d/nix.sh, and sudo resets PATH on top of that, so a bare `nix`
// or `nix-env` fails with "command not found". NixOS is the exception — Nix
// lives in the system profile there, which is already on root's PATH.
const (
	hostNixBin    = "/nix/var/nix/profiles/default/bin/nix"
	hostNixEnvBin = "/nix/var/nix/profiles/default/bin/nix-env"
)

// sshOpts builds NIX_SSHOPTS for the openssh that `nix copy` shells out to.
//
// Without this, openssh offers every key in the user's agent before any
// explicit identity. Each rejection counts against the server's MaxAuthTries
// (6 by default), so a workstation with a few unrelated keys loaded exhausts
// the budget and the copy dies with "Too many authentication failures" — even
// though the correct key was sitting right there, never offered.
//
// IdentitiesOnly confines openssh to the fleet keys, mirroring the ordering
// fix in internal/ssh. Missing key files are skipped so this degrades to the
// agent rather than breaking hosts that rely on it.
//
// A host with `ssh_key` set in the inventory gets that key and nothing else,
// matching what internal/ssh does for the control connection — otherwise the
// copy would authenticate differently from the session that activates it.
func sshOpts(host *inventory.Host) string {
	opts := []string{"-o", "IdentitiesOnly=yes"}
	keyFiles := ssh.DefaultConfig().KeyFiles
	if host != nil && host.SSHKey != "" {
		keyFiles = []string{host.SSHKey}
	}
	for _, kf := range keyFiles {
		if _, err := os.Stat(kf); err == nil {
			opts = append(opts, "-i", kf)
		}
	}
	if len(opts) == 2 {
		return "" // no key files found; leave openssh to its own devices
	}
	return strings.Join(opts, " ")
}

// Deployer handles copying closures and activating on hosts
type Deployer struct {
	// ManageNixOSProfile opts into persistent native NixOS generation selection.
	ManageNixOSProfile  bool
	MutationLockTimeout time.Duration
	evaluator           *Evaluator
	nixBin              string
}

// NewDeployer creates a new deployer
func NewDeployer(evaluator *Evaluator) *Deployer {
	return &Deployer{
		evaluator: evaluator,
		nixBin:    evaluator.nixBin,
	}
}

// CopyToHost copies a closure to a remote host
func (d *Deployer) CopyToHost(ctx context.Context, closure *HostClosure, host *inventory.Host) error {
	// Build the SSH URI
	sshURI := fmt.Sprintf("ssh://%s@%s", host.SSHUser, host.Addr)
	if host.SSHPort != 22 {
		sshURI = fmt.Sprintf("ssh://%s@%s:%d", host.SSHUser, host.Addr, host.SSHPort)
	}

	// Run nix copy
	cmd := exec.CommandContext(ctx, d.nixBin, "copy", "--to", sshURI, closure.StorePath)
	cmd.Env = append(os.Environ(), "NIX_SSHOPTS="+sshOpts(host))

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nix copy failed: %w\nstderr: %s", err, stderr.String())
	}

	return nil
}

// ActivateUbuntu activates a configuration on an Ubuntu host
func (d *Deployer) ActivateUbuntu(ctx context.Context, client *ssh.Client, closure *HostClosure) error {
	// The activation script is part of the closure
	activateScript := fmt.Sprintf("%s/activate", closure.StorePath)

	// Run the activation script with sudo
	result, err := client.ExecSudo(ctx, hostlock.Wrap(activateScript, hostlock.MutationPath, d.MutationLockTimeout))
	if err != nil {
		return fmt.Errorf("activation failed: %w", err)
	}

	if result.ExitCode != 0 {
		return fmt.Errorf("activation failed with exit code %d: %s", result.ExitCode, result.Stderr)
	}

	return nil
}

// ActivateNixOS activates a configuration on a NixOS host
func (d *Deployer) ActivateNixOS(ctx context.Context, client *ssh.Client, closure *HostClosure, action string) error {
	return d.activateNixOS(ctx, client, closure, action)
}

func (d *Deployer) activateNixOS(ctx context.Context, client state.Execer, closure *HostClosure, action string) error {
	if action == "" {
		action = "switch"
	}

	// Run switch-to-configuration
	switchCmd := fmt.Sprintf("%s/bin/switch-to-configuration %s", closure.StorePath, action)
	if d.ManageNixOSProfile && (action == "switch" || action == "boot") {
		switchCmd = fmt.Sprintf("nix-env --profile /nix/var/nix/profiles/system --set %s && %s", closure.StorePath, switchCmd)
	}

	result, err := client.ExecSudo(ctx, hostlock.Wrap(switchCmd, hostlock.MutationPath, d.MutationLockTimeout))
	if err != nil {
		return fmt.Errorf("switch-to-configuration failed: %w", err)
	}

	if result.ExitCode != 0 {
		return fmt.Errorf("switch-to-configuration failed with exit code %d: %s", result.ExitCode, result.Stderr)
	}

	return nil
}

// ActivateDarwin activates a configuration on a macOS/nix-darwin host
func (d *Deployer) ActivateDarwin(ctx context.Context, client *ssh.Client, closure *HostClosure, action string) error {
	if action == "" {
		action = "switch"
	}

	// nix-darwin uses the same switch-to-configuration pattern as NixOS
	// The activate script is at $closure/activate
	var activateCmd string
	switch action {
	case "switch":
		// Full activation - activate now and set as boot default
		activateCmd = fmt.Sprintf("%s/activate", closure.StorePath)
	case "check":
		// Just check if configuration is valid (dry-run)
		activateCmd = fmt.Sprintf("%s/activate-user --check 2>/dev/null || %s/activate --dry-run 2>/dev/null || echo 'check not supported'", closure.StorePath, closure.StorePath)
	default:
		activateCmd = fmt.Sprintf("%s/activate", closure.StorePath)
	}

	result, err := client.ExecSudo(ctx, hostlock.Wrap(activateCmd, hostlock.MutationPath, d.MutationLockTimeout))
	if err != nil {
		return fmt.Errorf("darwin activation failed: %w", err)
	}

	if result.ExitCode != 0 {
		return fmt.Errorf("darwin activation failed with exit code %d: %s", result.ExitCode, result.Stderr)
	}

	return nil
}

// GetCurrentGeneration gets the current generation on a host
func (d *Deployer) GetCurrentGeneration(ctx context.Context, client *ssh.Client, base string) (int, string, error) {
	var profilePath, storePathCmd string
	switch inventory.NormalizeBase(base) {
	case "nixos":
		profilePath = "/nix/var/nix/profiles/system"
		storePathCmd = "readlink /run/current-system"
	case "ubuntu":
		profilePath = "/nix/var/nix/profiles/nixfleet/system"
		storePathCmd = "readlink -f /nix/var/nix/profiles/nixfleet/system"
	case "darwin":
		profilePath = "/nix/var/nix/profiles/system"
		storePathCmd = "readlink /run/current-system"
	default:
		return 0, "", fmt.Errorf("unknown base: %s", base)
	}

	// Get the store path
	result, err := client.Exec(ctx, storePathCmd)
	if err != nil {
		return 0, "", err
	}
	if result.ExitCode != 0 {
		return 0, "", fmt.Errorf("failed to get current store path: %s", result.Stderr)
	}
	storePath := strings.TrimSpace(result.Stdout)

	// Get generation number by reading the symlink target name
	result, err = client.Exec(ctx, fmt.Sprintf("readlink %s", profilePath))
	if err != nil {
		return 0, storePath, nil
	}
	if result.ExitCode != 0 {
		return 0, storePath, nil
	}

	// Parse generation from link name like "system-42-link"
	linkName := strings.TrimSpace(result.Stdout)
	gen := parseGeneration(linkName)

	return gen, storePath, nil
}

// parseGeneration extracts generation number from profile link name
func parseGeneration(linkName string) int {
	// Handle names like "system-42-link" or "system-42"
	parts := strings.Split(linkName, "-")
	if len(parts) >= 2 {
		var gen int
		fmt.Sscanf(parts[1], "%d", &gen)
		return gen
	}
	return 0
}

// ParseRollbackTarget reads a rollback target from the user. It accepts
// "previous", which gives 0, or a whole number above 0.
func ParseRollbackTarget(target string) (int, error) {
	if target == "previous" {
		return 0, nil
	}
	n, err := strconv.Atoi(target)
	if err != nil || n < 1 {
		return 0, errors.New("use \"previous\" or a whole number above 0")
	}
	return n, nil
}

// Rollback rolls back to a previous generation
func (d *Deployer) Rollback(ctx context.Context, client *ssh.Client, base string, generation int) error {
	switch inventory.NormalizeBase(base) {
	case "nixos":
		return d.rollbackNixOS(ctx, client, generation)
	case "ubuntu":
		return d.rollbackUbuntu(ctx, client, generation)
	case "darwin":
		return d.rollbackDarwin(ctx, client, generation)
	default:
		return fmt.Errorf("unknown base: %s", base)
	}
}

// RefreshStateAfterRollback rewrites the host's state file to describe the
// generation it was just rolled back to.
//
// Callers must invoke this after a successful Rollback. It is separate from
// Rollback so a state-write failure cannot be mistaken for a rollback failure —
// the rollback has already happened by then.
//
// Without it, `plan` reads a state file describing the generation that was
// rolled *away* from and reports the host UP TO DATE while it runs something
// else. Activation writes that file too, in its own schema, so it cannot be
// left to do the job.
func (d *Deployer) RefreshStateAfterRollback(ctx context.Context, client *ssh.Client, base string) error {
	gen, storePath, err := d.GetCurrentGeneration(ctx, client, base)
	if err != nil {
		return fmt.Errorf("reading current generation: %w", err)
	}
	if storePath == "" {
		return fmt.Errorf("host reported no current store path")
	}

	// The hash has to come from the host: rollback builds nothing locally, and
	// the target closure may not be in the local store at all.
	result, err := client.Exec(ctx, fmt.Sprintf(
		"%s --extra-experimental-features nix-command path-info --json %s", hostNixBin, storePath))
	if err != nil {
		return fmt.Errorf("querying path-info: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("querying path-info: %s", strings.TrimSpace(result.Stderr))
	}

	hash := parseNarHash([]byte(result.Stdout), storePath)
	if hash == "" {
		return fmt.Errorf("no narHash for %s", storePath)
	}

	manager := state.NewManager()
	manager.MutationLockTimeout = d.MutationLockTimeout
	return manager.UpdateAfterApply(ctx, client, base, storePath, hash, gen, 0)
}

func (d *Deployer) rollbackNixOS(ctx context.Context, client state.Execer, generation int) error {
	var cmd string
	if generation == 0 {
		// Rollback to previous
		cmd = "/run/current-system/bin/switch-to-configuration boot && " +
			"nix-env --profile /nix/var/nix/profiles/system --rollback && " +
			"/nix/var/nix/profiles/system/bin/switch-to-configuration switch"
	} else {
		// Rollback to specific generation
		cmd = fmt.Sprintf("/nix/var/nix/profiles/system-%d-link/bin/switch-to-configuration switch", generation)
	}

	if d.ManageNixOSProfile {
		selection := "--rollback"
		if generation != 0 {
			selection = fmt.Sprintf("--switch-generation %d", generation)
		}
		cmd = "nix-env --profile /nix/var/nix/profiles/system " + selection + " && /nix/var/nix/profiles/system/bin/switch-to-configuration switch"
	}

	result, err := client.ExecSudo(ctx, hostlock.Wrap(cmd, hostlock.MutationPath, d.MutationLockTimeout))
	if err != nil {
		return err
	}

	if result.ExitCode != 0 {
		return fmt.Errorf("rollback failed: %s", result.Stderr)
	}

	return nil
}

func (d *Deployer) rollbackUbuntu(ctx context.Context, client *ssh.Client, generation int) error {
	var cmd string
	if generation == 0 {
		// Rollback to previous
		cmd = hostNixEnvBin + " --profile /nix/var/nix/profiles/nixfleet/system --rollback && " +
			"/nix/var/nix/profiles/nixfleet/system/activate"
	} else {
		// Rollback to specific generation
		cmd = fmt.Sprintf("/nix/var/nix/profiles/nixfleet/system-%d-link/activate", generation)
	}

	result, err := client.ExecSudo(ctx, hostlock.Wrap(cmd, hostlock.MutationPath, d.MutationLockTimeout))
	if err != nil {
		return err
	}

	if result.ExitCode != 0 {
		return fmt.Errorf("rollback failed: %s", result.Stderr)
	}

	return nil
}

func (d *Deployer) rollbackDarwin(ctx context.Context, client *ssh.Client, generation int) error {
	var cmd string
	if generation == 0 {
		// Rollback to previous generation
		// nix-darwin stores profiles in /nix/var/nix/profiles/system
		cmd = hostNixEnvBin + " --profile /nix/var/nix/profiles/system --rollback && " +
			"/nix/var/nix/profiles/system/activate"
	} else {
		// Rollback to specific generation
		cmd = fmt.Sprintf("/nix/var/nix/profiles/system-%d-link/activate", generation)
	}

	result, err := client.ExecSudo(ctx, hostlock.Wrap(cmd, hostlock.MutationPath, d.MutationLockTimeout))
	if err != nil {
		return err
	}

	if result.ExitCode != 0 {
		return fmt.Errorf("darwin rollback failed: %s", result.Stderr)
	}

	return nil
}

// CheckRebootNeeded checks if a host needs to be rebooted
func (d *Deployer) CheckRebootNeeded(ctx context.Context, client *ssh.Client, base string) (bool, error) {
	return d.checkRebootNeeded(ctx, client, base)
}

func (d *Deployer) checkRebootNeeded(ctx context.Context, client state.Execer, base string) (bool, error) {
	if base == inventory.BaseKairos {
		status, err := reboot.CheckKairosReboot(ctx, client)
		if err != nil {
			return false, err
		}
		return status.Required, nil
	}

	switch inventory.NormalizeBase(base) {
	case inventory.BaseUbuntu:
		result, err := client.Exec(ctx, "test -f /var/run/reboot-required && echo yes || echo no")
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(result.Stdout) == "yes", nil

	case inventory.BaseNixOS:
		// Compare running kernel to booted kernel
		result, err := client.Exec(ctx, `
			running=$(readlink /run/current-system/kernel)
			booted=$(readlink /run/booted-system/kernel 2>/dev/null || echo "")
			if [ "$running" != "$booted" ] && [ -n "$booted" ]; then
				echo yes
			else
				echo no
			fi
		`)
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(result.Stdout) == "yes", nil

	case inventory.BaseDarwin:
		// macOS rarely requires reboots for nix-darwin changes
		// Check if a software update is pending that requires restart
		result, err := client.Exec(ctx, `
			if softwareupdate -l 2>/dev/null | grep -q "restart"; then
				echo yes
			else
				echo no
			fi
		`)
		if err != nil {
			// If softwareupdate fails, assume no reboot needed
			return false, nil
		}
		return strings.TrimSpace(result.Stdout) == "yes", nil

	default:
		return false, fmt.Errorf("unknown base: %s", base)
	}
}

// RebootHost reboots a remote host and waits for it to come back
func (d *Deployer) RebootHost(ctx context.Context, client *ssh.Client) error {
	// Schedule reboot in 1 second to allow SSH to close cleanly
	result, err := client.ExecSudo(ctx, ssh.RebootCommand(0, "NixFleet reboot"))
	if err == nil && result.ExitCode != 0 {
		return fmt.Errorf("reboot not scheduled: %s", strings.TrimSpace(result.Stdout+result.Stderr))
	}
	return err
}
