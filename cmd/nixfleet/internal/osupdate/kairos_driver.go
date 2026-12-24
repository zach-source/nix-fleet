package osupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/ssh"
	"github.com/nixfleet/nixfleet/internal/state"
	"gopkg.in/yaml.v3"
)

var (
	sha256DigestRegex     = regexp.MustCompile(`@sha256:([0-9a-fA-F]{64})$`)
	ociNameWithSlashRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(?::[0-9]+)?(?:/[a-zA-Z0-9][a-zA-Z0-9._-]*)+(?::[a-zA-Z0-9_][a-zA-Z0-9._-]*)?$`)
	ociNameSimpleRegex    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(?::[a-zA-Z0-9_][a-zA-Z0-9._-]*)?$`)
)

// KairosRuntimeState represents the parsed output of `kairos-agent state`.
type KairosRuntimeState struct {
	BootMode       string `yaml:"boot" json:"boot_mode"`
	WriteProtected bool   `yaml:"write_protected" json:"write_protected"`
	InRAM          bool   `yaml:"in_ram" json:"in_ram"`
	Kairos         struct {
		Version string `yaml:"version" json:"version"`
		Flavor  string `yaml:"flavor" json:"flavor"`
		Image   string `yaml:"image" json:"image"`
	} `yaml:"kairos" json:"kairos"`
	Image string `yaml:"image" json:"-"`
}

// KairosDriver implements Driver for Kairos immutable OS hosts.
type KairosDriver struct{}

func (k *KairosDriver) Base() string { return inventory.BaseKairos }

// ValidateKairosImageRef validates an OCI image reference for Kairos upgrades/rollbacks.
// It strips an optional leading "oci:" prefix and enforces @sha256:<64-hex> digest
// pinning unless allowMutable is true.
func ValidateKairosImageRef(ref string, allowMutable bool) (normalized string, digest string, err error) {
	for _, r := range ref {
		if unicode.IsControl(r) {
			return "", "", fmt.Errorf("kairos image reference contains control characters")
		}
	}

	trimmed := strings.TrimSpace(ref)
	normalized = strings.TrimPrefix(trimmed, "oci:")
	if normalized == "" {
		return "", "", fmt.Errorf("kairos image reference cannot be empty")
	}
	if strings.HasPrefix(strings.ToLower(normalized), "oci:") {
		return "", "", fmt.Errorf("kairos image reference %q has invalid oci: prefix", ref)
	}
	if strings.HasPrefix(normalized, "-") {
		return "", "", fmt.Errorf("kairos image reference %q cannot start with '-'", ref)
	}
	for _, r := range normalized {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "", fmt.Errorf("kairos image reference cannot contain whitespace or control characters")
		}
	}
	if strings.ContainsAny(normalized, ";|&$`()<>\\'\"!{}[]*?~#") {
		return "", "", fmt.Errorf("kairos image reference %q contains disallowed shell metacharacters", ref)
	}

	var namePart string
	if m := sha256DigestRegex.FindStringSubmatch(normalized); m != nil {
		namePart = strings.TrimSuffix(normalized, m[0])
		digest = "sha256:" + strings.ToLower(m[1])
	} else {
		if !allowMutable {
			return "", "", fmt.Errorf("kairos image reference %q must be pinned with an immutable @sha256: digest (pass --allow-mutable-tag to override)", ref)
		}
		namePart = normalized
	}

	if !isValidOCIRepoAndTag(namePart) {
		return "", "", fmt.Errorf("kairos image reference %q must include a valid repository before any tag or @sha256: digest", ref)
	}

	return normalized, digest, nil
}

func isValidOCIRepoAndTag(namePart string) bool {
	if namePart == "" || strings.Contains(namePart, "@") {
		return false
	}
	if strings.Contains(namePart, "/") {
		return ociNameWithSlashRegex.MatchString(namePart)
	}
	return ociNameSimpleRegex.MatchString(namePart)
}

// GetState runs `kairos-agent state` and parses the YAML/JSON response.
func (k *KairosDriver) GetState(ctx context.Context, client Execer) (*KairosRuntimeState, error) {
	res, err := client.Exec(ctx, "kairos-agent state")
	if err != nil {
		return nil, fmt.Errorf("running kairos-agent state: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("kairos-agent state returned nil result")
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("kairos-agent state failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	var st KairosRuntimeState
	if err := yaml.Unmarshal([]byte(res.Stdout), &st); err != nil {
		return nil, fmt.Errorf("parsing kairos-agent state: %w", err)
	}
	if st.Kairos.Image == "" && st.Image != "" {
		st.Kairos.Image = st.Image
	}
	return &st, nil
}

func (k *KairosDriver) readHostState(ctx context.Context, client Execer) (*state.HostState, error) {
	return state.NewManager().ReadState(ctx, client)
}

func (k *KairosDriver) readBootID(ctx context.Context, client Execer) string {
	res, err := client.Exec(ctx, "cat /proc/sys/kernel/random/boot_id 2>/dev/null || true")
	if err != nil || res == nil {
		return ""
	}
	return strings.TrimSpace(res.Stdout)
}

// ReconcileKairosState promotes a staged Kairos image to BootedImage once the
// host has rebooted (boot_id changed) cleanly into active_boot.
//
// Kairos v4.9.x `kairos-agent state` reports `boot: active_boot` and
// `kairos.version` without an OCI image reference. Without promoting
// `staged_image` after a clean `active_boot` reboot, `state.json` would keep
// stale `booted_image`/`staged_image` values, causing `os-update check` to
// report the already-booted image as pending and `os-update rollback` to lack
// the previous digest.
//
// If the host booted into `passive_boot` or `recovery_boot` (A/B fallback), or
// if live `kairos-agent state` explicitly reports a different `kairos.image`,
// promotion is skipped so the upgrade remains pending.
func ReconcileKairosState(st *KairosRuntimeState, hs *state.HostState, bootID string) bool {
	if hs == nil || hs.Kairos == nil || hs.Kairos.StagedImage == "" {
		return false
	}
	if hs.Kairos.StagedBootID == "" || bootID == "" || bootID == hs.Kairos.StagedBootID {
		return false
	}
	if st == nil || st.BootMode != "active_boot" {
		return false
	}
	if st.Kairos.Image != "" && st.Kairos.Image != hs.Kairos.StagedImage {
		return false
	}

	hs.Kairos.BootedImage = hs.Kairos.StagedImage
	if hs.Kairos.StagedDigest != "" {
		hs.Kairos.BootedDigest = hs.Kairos.StagedDigest
	} else if m := sha256DigestRegex.FindStringSubmatch(hs.Kairos.StagedImage); m != nil {
		hs.Kairos.BootedDigest = "sha256:" + strings.ToLower(m[1])
	}
	hs.Kairos.StagedImage = ""
	hs.Kairos.StagedDigest = ""
	hs.Kairos.StagedBootID = ""
	hs.Kairos.StagedAt = time.Time{}
	hs.Kairos.BootMode = st.BootMode
	if st.Kairos.Version != "" {
		hs.Kairos.Version = st.Kairos.Version
	}
	hs.RebootRequired = false
	return true
}

// ReconcileHostState queries live Kairos runtime state and boot_id, promoting
// any staged image in hs that has now booted cleanly into active_boot.
func (k *KairosDriver) ReconcileHostState(ctx context.Context, client Execer, hs *state.HostState) bool {
	if hs == nil || hs.Kairos == nil || hs.Kairos.StagedImage == "" || hs.Kairos.StagedBootID == "" {
		return false
	}
	st, err := k.GetState(ctx, client)
	if err != nil || st == nil {
		return false
	}
	bootID := k.readBootID(ctx, client)
	return ReconcileKairosState(st, hs, bootID)
}

func (k *KairosDriver) CheckPendingUpdates(ctx context.Context, client Execer, opts CheckOptions) (*PendingUpdates, error) {
	st, err := k.GetState(ctx, client)
	if err != nil {
		return nil, err
	}

	pending := &PendingUpdates{}
	hs, err := k.readHostState(ctx, client)
	if err != nil {
		return nil, err
	}

	var bootID string
	if hs != nil && hs.Kairos != nil && hs.Kairos.StagedImage != "" && hs.Kairos.StagedBootID != "" {
		bootID = k.readBootID(ctx, client)
		ReconcileKairosState(st, hs, bootID)
	}

	current := st.Kairos.Image
	if current == "" && hs != nil && hs.Kairos != nil && hs.Kairos.BootedImage != "" {
		current = hs.Kairos.BootedImage
	}
	if current == "" {
		current = st.Kairos.Version
	}

	if opts.TargetImage != "" {
		target := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(opts.TargetImage), "oci:"))
		if target != "" && target != current {
			alreadyStaged := false
			if hs != nil && hs.Kairos != nil && hs.Kairos.StagedImage == target {
				if hs.Kairos.StagedBootID == "" {
					alreadyStaged = true
				} else {
					if bootID == "" {
						bootID = k.readBootID(ctx, client)
					}
					alreadyStaged = bootID != "" && hs.Kairos.StagedBootID == bootID
				}
			}
			if !alreadyStaged {
				pending.RegularUpdates = append(pending.RegularUpdates, PendingPackage{
					Name:           "kairos-os",
					CurrentVersion: current,
					NewVersion:     target,
				})
				pending.TotalCount = 1
			}
		}
		return pending, nil
	}

	if opts.Registry != "" {
		cmd := "kairos-agent upgrade list-releases --output json --registry " + ssh.ShellQuote(opts.Registry)
		res, err := client.Exec(ctx, cmd)
		if err != nil {
			return nil, fmt.Errorf("listing kairos releases: %w", err)
		}
		if res == nil || res.ExitCode != 0 {
			msg := ""
			if res != nil {
				msg = strings.TrimSpace(res.Stderr)
			}
			return nil, fmt.Errorf("kairos-agent upgrade list-releases failed: %s", msg)
		}

		releases := parseKairosReleaseList(res.Stdout)
		for _, rel := range releases {
			if rel != "" && rel != st.Kairos.Version && rel != current {
				pending.RegularUpdates = append(pending.RegularUpdates, PendingPackage{
					Name:           "kairos-os",
					CurrentVersion: current,
					NewVersion:     rel,
				})
				pending.TotalCount++
				break
			}
		}
	}

	return pending, nil
}

func parseKairosReleaseList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var strList []string
	if err := json.Unmarshal([]byte(trimmed), &strList); err == nil {
		return strList
	}
	var objList []struct {
		Version string `json:"version"`
		Tag     string `json:"tag"`
		Image   string `json:"image"`
	}
	if err := json.Unmarshal([]byte(trimmed), &objList); err == nil {
		out := make([]string, 0, len(objList))
		for _, item := range objList {
			switch {
			case item.Image != "":
				out = append(out, item.Image)
			case item.Version != "":
				out = append(out, item.Version)
			case item.Tag != "":
				out = append(out, item.Tag)
			}
		}
		return out
	}
	return nil
}

func (k *KairosDriver) ApplyUpdates(ctx context.Context, client Execer, opts ApplyOptions) (*UpdateResult, error) {
	if opts.SecurityOnly {
		return nil, fmt.Errorf("%w: kairos applies atomic OS images; --security-only is not supported", ErrUnsupportedOperation)
	}
	return k.StageUpgrade(ctx, client, opts.TargetImage, opts.AllowMutableTag)
}

// resolveCurrentImage determines the currently-booted image and digest,
// preferring live `kairos-agent state` over cached state.json `booted_image`
// and promoting a staged image once a clean `active_boot` reboot completes.
func (k *KairosDriver) resolveCurrentImage(ctx context.Context, client Execer, hs *state.HostState, bootID string) (img, digest string) {
	var liveImage, liveVersion string
	var st *KairosRuntimeState
	if got, err := k.GetState(ctx, client); err == nil && got != nil {
		st = got
		liveImage = st.Kairos.Image
		liveVersion = st.Kairos.Version
	}

	ReconcileKairosState(st, hs, bootID)

	switch {
	case liveImage != "":
		img = liveImage
	case hs != nil && hs.Kairos != nil && hs.Kairos.BootedImage != "":
		img = hs.Kairos.BootedImage
	default:
		img = liveVersion
	}

	if m := sha256DigestRegex.FindStringSubmatch(img); m != nil {
		digest = "sha256:" + strings.ToLower(m[1])
	} else if hs != nil && hs.Kairos != nil && hs.Kairos.BootedDigest != "" && (liveImage == "" || hs.Kairos.BootedImage == liveImage) {
		digest = hs.Kairos.BootedDigest
	}
	return img, digest
}

// StageUpgrade validates the target image reference, records current booted
// state, and runs stage-only `kairos-agent upgrade --source oci:...` without
// passing any reboot flag.
func (k *KairosDriver) StageUpgrade(ctx context.Context, client Execer, targetRef string, allowMutable bool) (*UpdateResult, error) {
	normalized, digest, err := ValidateKairosImageRef(targetRef, allowMutable)
	if err != nil {
		return nil, err
	}

	hs, err := k.readHostState(ctx, client)
	if err != nil {
		return nil, err
	}
	bootID := k.readBootID(ctx, client)
	prevImg, prevDigest := k.resolveCurrentImage(ctx, client, hs, bootID)
	res := &UpdateResult{
		StartTime: time.Now(),
	}

	cmd := "kairos-agent upgrade --source " + ssh.ShellQuote("oci:"+normalized)
	execResult, err := client.ExecSudo(ctx, cmd)
	res.EndTime = time.Now()
	if err != nil {
		res.Stderr = err.Error()
		return res, fmt.Errorf("kairos upgrade failed: %w", err)
	}
	if execResult == nil {
		return res, fmt.Errorf("kairos upgrade returned nil result")
	}

	res.Stdout = execResult.Stdout
	res.Stderr = execResult.Stderr
	res.Success = execResult.ExitCode == 0
	if !res.Success {
		return res, nil
	}

	res.RebootRequired = true
	res.PreviousImage = prevImg
	res.PreviousDigest = prevDigest
	res.StagedImage = normalized
	res.StagedDigest = digest
	res.BootID = bootID
	res.PackagesUpdated = []PackageUpdate{
		{
			Name:       "kairos-os",
			OldVersion: prevImg,
			NewVersion: normalized,
			Action:     "stage",
		},
	}

	return res, nil
}

// Rollback performs a permanent Kairos A/B rollback by staging the previous
// digest via `kairos-agent upgrade --source oci:<previous>` (never one-shot
// `bootentry --select fallback`).
func (k *KairosDriver) Rollback(ctx context.Context, client Execer, previousRef string, allowMutable bool) (*UpdateResult, error) {
	if strings.TrimSpace(previousRef) == "" {
		return nil, fmt.Errorf("previous Kairos image digest is required for permanent rollback")
	}

	normalized, digest, err := ValidateKairosImageRef(previousRef, allowMutable)
	if err != nil {
		return nil, err
	}

	hs, err := k.readHostState(ctx, client)
	if err != nil {
		return nil, err
	}
	bootID := k.readBootID(ctx, client)
	curImg, curDigest := k.resolveCurrentImage(ctx, client, hs, bootID)
	res := &UpdateResult{
		StartTime: time.Now(),
	}

	cmd := "kairos-agent upgrade --source " + ssh.ShellQuote("oci:"+normalized)
	execResult, err := client.ExecSudo(ctx, cmd)
	res.EndTime = time.Now()
	if err != nil {
		res.Stderr = err.Error()
		return res, fmt.Errorf("kairos rollback failed: %w", err)
	}
	if execResult == nil {
		return res, fmt.Errorf("kairos rollback returned nil result")
	}

	res.Stdout = execResult.Stdout
	res.Stderr = execResult.Stderr
	res.Success = execResult.ExitCode == 0
	if !res.Success {
		return res, nil
	}

	res.RebootRequired = true
	res.PreviousImage = curImg
	res.PreviousDigest = curDigest
	res.StagedImage = normalized
	res.StagedDigest = digest
	res.BootID = bootID
	res.PackagesUpdated = []PackageUpdate{
		{
			Name:       "kairos-os",
			OldVersion: curImg,
			NewVersion: normalized,
			Action:     "rollback",
		},
	}

	return res, nil
}

// IsRebootRequired checks Kairos staged upgrade state in /var/lib/nixfleet/state.json
// (and fallback /var/lib/nixfleet/kairos-staged.json) against /proc/sys/kernel/random/boot_id.
// It never checks /var/run/reboot-required.
func (k *KairosDriver) IsRebootRequired(ctx context.Context, client Execer) (bool, error) {
	hs, err := k.readHostState(ctx, client)
	if err != nil {
		return false, err
	}
	bootID := k.readBootID(ctx, client)

	if hs != nil && hs.Kairos != nil && (hs.Kairos.StagedImage != "" || hs.Kairos.StagedDigest != "") {
		if hs.Kairos.StagedBootID != "" && bootID != "" {
			return hs.Kairos.StagedBootID == bootID, nil
		}
		if hs.Kairos.BootedImage != "" && hs.Kairos.StagedImage != "" {
			return hs.Kairos.StagedImage != hs.Kairos.BootedImage, nil
		}
		if hs.Kairos.BootedDigest != "" && hs.Kairos.StagedDigest != "" {
			return hs.Kairos.StagedDigest != hs.Kairos.BootedDigest, nil
		}
		return true, nil
	}

	stagedRes, err := client.Exec(ctx, "if [ -f /var/lib/nixfleet/kairos-staged.json ]; then cat /var/lib/nixfleet/kairos-staged.json; fi")
	if err == nil && stagedRes != nil && stagedRes.ExitCode == 0 && strings.TrimSpace(stagedRes.Stdout) != "" {
		var staged struct {
			StagedImage  string `json:"staged_image"`
			StagedDigest string `json:"staged_digest"`
			StagedBootID string `json:"staged_boot_id"`
		}
		if jerr := json.Unmarshal([]byte(stagedRes.Stdout), &staged); jerr == nil && (staged.StagedImage != "" || staged.StagedDigest != "") {
			if staged.StagedBootID != "" && bootID != "" {
				return staged.StagedBootID == bootID, nil
			}
			return true, nil
		}
	}

	return false, nil
}

func (k *KairosDriver) ScheduleReboot(ctx context.Context, client Execer, delay time.Duration) error {
	minutes := int(delay.Minutes())
	if minutes < 1 {
		minutes = 1
	}
	res, err := client.ExecSudo(ctx, ssh.RebootCommand(minutes, "NixFleet scheduled reboot after Kairos OS upgrade"))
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

func (k *KairosDriver) CancelReboot(ctx context.Context, client Execer) error {
	res, err := client.ExecSudo(ctx, ssh.CancelRebootCommand("NixFleet cancelled scheduled reboot"))
	if err != nil {
		return fmt.Errorf("failed to cancel reboot: %w", err)
	}
	if res != nil && res.ExitCode != 0 && !strings.Contains(res.Stderr, "No scheduled shutdown") {
		return fmt.Errorf("failed to cancel reboot: %s", res.Stderr)
	}
	return nil
}

func (k *KairosDriver) Cleanup(_ context.Context, _ Execer) error {
	return nil
}

func (k *KairosDriver) ConfigurePolicy(_ context.Context, _ Execer, config PolicyConfig) error {
	if config.Policy != PolicyManual {
		return fmt.Errorf("%w: kairos does not use apt unattended-upgrades policy %q", ErrUnsupportedOperation, config.Policy)
	}
	return nil
}

// CheckReleaseInfo gathers read-only Kairos version/disk/reboot state without
// touching do-release-upgrade.
func (k *KairosDriver) CheckReleaseInfo(ctx context.Context, client Execer) (*ReleaseInfo, error) {
	st, err := k.GetState(ctx, client)
	if err != nil {
		return nil, err
	}
	info := &ReleaseInfo{
		CurrentVersion: st.Kairos.Version,
		Codename:       st.Kairos.Flavor,
		ToolAvailable:  true,
	}
	if osRel, err := client.Exec(ctx, ". /etc/os-release && echo \"$VERSION_ID|$VERSION_CODENAME\""); err == nil && osRel != nil && osRel.ExitCode == 0 {
		parts := strings.SplitN(strings.TrimSpace(osRel.Stdout), "|", 2)
		if len(parts) == 2 && parts[0] != "" {
			if info.CurrentVersion == "" {
				info.CurrentVersion = parts[0]
			}
			if info.Codename == "" {
				info.Codename = parts[1]
			}
		}
	}
	if df, err := client.Exec(ctx, "df -Pm / | awk 'NR==2{print $4}'"); err == nil && df != nil {
		info.FreeRootMB, _ = strconv.ParseInt(strings.TrimSpace(df.Stdout), 10, 64)
	}
	info.RebootRequired, _ = k.IsRebootRequired(ctx, client)
	return info, nil
}
