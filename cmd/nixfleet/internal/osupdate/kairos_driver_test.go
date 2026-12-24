package osupdate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nixfleet/nixfleet/internal/ssh"
)

const (
	testDigest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testDigest2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	testImg1    = "ghcr.io/stigenai/k0s-kairos/base:v4.9.3@" + testDigest1
	testImg2    = "ghcr.io/stigenai/k0s-kairos/base:v4.9.4@" + testDigest2
)

func TestValidateKairosImageRef(t *testing.T) {
	norm, digest, err := ValidateKairosImageRef("oci:"+testImg1, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if norm != testImg1 || digest != testDigest1 {
		t.Fatalf("got (%q, %q), want (%q, %q)", norm, digest, testImg1, testDigest1)
	}

	norm, digest, err = ValidateKairosImageRef(testImg2, false)
	if err != nil || norm != testImg2 || digest != testDigest2 {
		t.Fatalf("plain digest ref: got (%q, %q, %v)", norm, digest, err)
	}

	for _, bad := range []string{
		"",
		"   ",
		"ghcr.io/stigenai/k0s-kairos/base:v4.9.3",
		"oci:ghcr.io/stigenai/k0s-kairos/base:latest",
		"ghcr.io/stigenai/k0s-kairos/base@sha256:shorthex",
		"ghcr.io/stigenai/k0s-kairos/base@sha256:1234 extra",
		"@" + testDigest1,
		":v4.9.3@" + testDigest1,
		"ghcr.io/stigenai/:v4.9.3@" + testDigest1,
		"ghcr.io/stigenai/base:@" + testDigest1,
		"oci:oci:" + testImg1,
		"OCI:" + testImg1,
		"Oci:" + testImg1,
		"--reboot@" + testDigest1,
		"ghcr.io/stigenai/k0s-kairos/base\v@" + testDigest1,
		"ghcr.io/stigenai/k0s-kairos/base\x00@" + testDigest1,
		"ghcr.io/a;rm_rf@" + testDigest1,
		"ghcr.io/$(id)@" + testDigest1,
		"ghcr.io/a`id`@" + testDigest1,
		"ghcr.io/a|b@" + testDigest1,
		"ghcr.io/a&b@" + testDigest1,
	} {
		if _, _, err := ValidateKairosImageRef(bad, false); err == nil {
			t.Errorf("expected error for unpinned/invalid ref %q", bad)
		}
		if _, _, err := ValidateKairosImageRef(bad, true); err == nil && bad != "ghcr.io/stigenai/k0s-kairos/base:v4.9.3" && bad != "oci:ghcr.io/stigenai/k0s-kairos/base:latest" {
			t.Errorf("expected error even with allowMutable=true for invalid ref %q", bad)
		}
	}

	upperRef := "oci:ghcr.io/stigenai/k0s-kairos/base@sha256:" + strings.Repeat("A", 64)
	norm, digest, err = ValidateKairosImageRef(upperRef, false)
	if err != nil || digest != "sha256:"+strings.Repeat("a", 64) || norm != strings.TrimPrefix(upperRef, "oci:") {
		t.Fatalf("uppercase hex digest failed: got (%q, %q, %v)", norm, digest, err)
	}

	portRef := "localhost:5000/k0s-kairos/base:v4.9.3@" + testDigest1
	norm, digest, err = ValidateKairosImageRef(portRef, false)
	if err != nil || norm != portRef || digest != testDigest1 {
		t.Fatalf("registry with port failed: got (%q, %q, %v)", norm, digest, err)
	}

	norm, digest, err = ValidateKairosImageRef("oci:ghcr.io/stigenai/k0s-kairos/base:v4.9.3", true)
	if err != nil || norm != "ghcr.io/stigenai/k0s-kairos/base:v4.9.3" || digest != "" {
		t.Fatalf("allowMutable failed: got (%q, %q, %v)", norm, digest, err)
	}
}

func TestKairosDriverGetState(t *testing.T) {
	ctx := context.Background()
	d := &KairosDriver{}

	t.Run("parses YAML state", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", `boot: active_boot
write_protected: false
in_ram: false
kairos:
  version: v4.9.3
  flavor: ubuntu-24.04
  image: `+testImg1+"\n", 0)

		st, err := d.GetState(ctx, client)
		if err != nil {
			t.Fatalf("GetState: %v", err)
		}
		if st.BootMode != "active_boot" || st.WriteProtected || st.InRAM || st.Kairos.Version != "v4.9.3" || st.Kairos.Flavor != "ubuntu-24.04" || st.Kairos.Image != testImg1 {
			t.Fatalf("unexpected state: %+v", st)
		}
	})

	t.Run("parses JSON state with top-level image fallback", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", `{"boot":"passive_boot","write_protected":true,"in_ram":false,"image":"`+testImg1+`","kairos":{"version":"v4.9.3","flavor":"ubuntu-24.04"}}`, 0)

		st, err := d.GetState(ctx, client)
		if err != nil {
			t.Fatalf("GetState JSON: %v", err)
		}
		if st.BootMode != "passive_boot" || !st.WriteProtected || st.Kairos.Image != testImg1 {
			t.Fatalf("unexpected JSON state: %+v", st)
		}
	})

	t.Run("fails on non-zero exit", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommand("kairos-agent state", &ssh.ExecResult{ExitCode: 1, Stderr: "not kairos"})
		if _, err := d.GetState(ctx, client); err == nil {
			t.Fatal("expected error on non-zero exit")
		}
	})
}

func TestKairosDriverCheckPendingUpdates(t *testing.T) {
	ctx := context.Background()
	d := &KairosDriver{}

	t.Run("target image mismatch returns 1 pending without apt-get", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n  flavor: ubuntu-24.04\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`"}}`, 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{TargetImage: testImg2})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 1 || len(pending.RegularUpdates) != 1 || pending.RegularUpdates[0].NewVersion != testImg2 {
			t.Fatalf("unexpected pending: %+v", pending)
		}
		if client.CommandExecuted("apt-get") {
			t.Fatalf("Kairos must never run apt-get: %v", client.ExecLog)
		}
	})

	t.Run("staged_image with mismatched boot_id promotes on active_boot and reports 0 pending", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","staged_image":"`+testImg2+`","staged_digest":"`+testDigest2+`","staged_boot_id":"boot-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-2\n", 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{TargetImage: testImg2})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 0 {
			t.Fatalf("expected 0 pending after clean active_boot reboot into staged image, got %+v", pending)
		}
	})

	t.Run("staged_image with mismatched boot_id reports pending after passive_boot fallback", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: passive_boot\nkairos:\n  version: v4.9.3\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","staged_image":"`+testImg2+`","staged_boot_id":"boot-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-2\n", 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{TargetImage: testImg2})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 1 {
			t.Fatalf("expected 1 pending after passive_boot fallback, got %+v", pending)
		}
	})

	t.Run("staged_image with mismatched boot_id and live kairos.image mismatch stays pending", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n  image: "+testImg1+"\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","staged_image":"`+testImg2+`","staged_boot_id":"boot-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-2\n", 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{TargetImage: testImg2})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 1 {
			t.Fatalf("expected 1 pending when live kairos.image still reports old image, got %+v", pending)
		}
	})

	t.Run("staged_image with matching boot_id reports 0 pending", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","staged_image":"`+testImg2+`","staged_boot_id":"boot-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-1\n", 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{TargetImage: testImg2})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 0 {
			t.Fatalf("expected 0 pending while awaiting reboot, got %+v", pending)
		}
	})

	t.Run("corrupt state.json propagates error in CheckPendingUpdates", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{corrupt_json`, 0)

		if _, err := d.CheckPendingUpdates(ctx, client, CheckOptions{TargetImage: testImg2}); err == nil {
			t.Fatal("expected error on corrupt state.json")
		}
	})

	t.Run("registry list-releases query", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{}`, 0)
		client.RegisterCommandOutput("kairos-agent upgrade list-releases", `["v4.9.4","v4.9.3"]`, 0)

		pending, err := d.CheckPendingUpdates(ctx, client, CheckOptions{Registry: "ghcr.io/stigenai/k0s-kairos"})
		if err != nil {
			t.Fatalf("CheckPendingUpdates: %v", err)
		}
		if pending.TotalCount != 1 || pending.RegularUpdates[0].NewVersion != "v4.9.4" {
			t.Fatalf("unexpected pending from registry: %+v", pending)
		}
	})
}

func TestKairosDriverStageUpgrade(t *testing.T) {
	ctx := context.Background()
	d := &KairosDriver{}

	t.Run("stages digest-pinned image without reboot flag", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n  image: "+testImg1+"\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","booted_digest":"`+testDigest1+`"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-uuid-1\n", 0)
		client.RegisterCommandOutput("sudo kairos-agent upgrade --source", "upgrade staged\n", 0)

		res, err := d.ApplyUpdates(ctx, client, ApplyOptions{TargetImage: "oci:" + testImg2})
		if err != nil {
			t.Fatalf("ApplyUpdates: %v", err)
		}
		if !res.Success || !res.RebootRequired {
			t.Fatalf("expected Success=true RebootRequired=true, got %+v", res)
		}
		if res.PreviousImage != testImg1 || res.PreviousDigest != testDigest1 || res.StagedImage != testImg2 || res.StagedDigest != testDigest2 || res.BootID != "boot-uuid-1" {
			t.Fatalf("unexpected Kairos result metadata: %+v", res)
		}
		wantCmd := "sudo kairos-agent upgrade --source 'oci:" + testImg2 + "'"
		if !client.CommandExecuted(wantCmd) {
			t.Fatalf("expected %q in ExecLog, got %v", wantCmd, client.ExecLog)
		}
		for _, cmd := range client.ExecLog {
			if strings.Contains(cmd, "--reboot") {
				t.Fatalf("kairos-agent upgrade must NEVER pass --reboot, got %q", cmd)
			}
		}
	})

	t.Run("prefers live kairos-agent state over stale state.json booted_image", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.4\n  image: "+testImg2+"\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","booted_digest":"`+testDigest1+`"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-uuid-2\n", 0)
		client.RegisterCommandOutput("sudo kairos-agent upgrade --source", "upgrade staged\n", 0)

		const testDigest3 = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		const testImg3 = "ghcr.io/stigenai/k0s-kairos/base:v4.9.5@" + testDigest3
		res, err := d.ApplyUpdates(ctx, client, ApplyOptions{TargetImage: testImg3})
		if err != nil {
			t.Fatalf("ApplyUpdates: %v", err)
		}
		if res.PreviousImage != testImg2 || res.PreviousDigest != testDigest2 {
			t.Fatalf("expected live image %q (%q) to win over stale state.json, got %q (%q)", testImg2, testDigest2, res.PreviousImage, res.PreviousDigest)
		}
	})

	t.Run("promotes staged_image after clean active_boot reboot when kairos.image is empty", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"v4.9.3","staged_image":"`+testImg2+`","staged_digest":"`+testDigest2+`","staged_boot_id":"boot-uuid-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-uuid-2\n", 0)
		client.RegisterCommandOutput("sudo kairos-agent upgrade --source", "upgrade staged\n", 0)

		const testDigest3 = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		const testImg3 = "ghcr.io/stigenai/k0s-kairos/base:v4.9.5@" + testDigest3
		res, err := d.ApplyUpdates(ctx, client, ApplyOptions{TargetImage: testImg3})
		if err != nil {
			t.Fatalf("ApplyUpdates: %v", err)
		}
		if res.PreviousImage != testImg2 || res.PreviousDigest != testDigest2 {
			t.Fatalf("expected promoted staged image %q (%q) as PreviousImage, got %q (%q)", testImg2, testDigest2, res.PreviousImage, res.PreviousDigest)
		}
	})

	t.Run("rejects mutable tag and security-only", func(t *testing.T) {
		client := ssh.NewMockClient()
		if _, err := d.ApplyUpdates(ctx, client, ApplyOptions{SecurityOnly: true, TargetImage: testImg2}); !errors.Is(err, ErrUnsupportedOperation) {
			t.Errorf("expected ErrUnsupportedOperation for SecurityOnly, got %v", err)
		}
		if _, err := d.ApplyUpdates(ctx, client, ApplyOptions{TargetImage: "ghcr.io/stigenai/k0s-kairos/base:v4.9.4"}); err == nil {
			t.Error("expected error for mutable tag without AllowMutableTag")
		}
		if len(client.ExecLog) != 0 {
			t.Fatalf("expected zero commands on rejected ApplyUpdates, got %v", client.ExecLog)
		}
	})
}

func TestKairosDriverRollback(t *testing.T) {
	ctx := context.Background()
	d := &KairosDriver{}
	client := ssh.NewMockClient()
	client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.4\n  image: "+testImg2+"\n", 0)
	// Stale state.json still holds testImg1 as booted_image; Rollback must record live testImg2 as PreviousImage.
	client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg1+`","booted_digest":"`+testDigest1+`"}}`, 0)
	client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-uuid-2\n", 0)
	client.RegisterCommandOutput("sudo kairos-agent upgrade --source", "rollback staged\n", 0)

	res, err := d.Rollback(ctx, client, testImg1, false)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !res.Success || !res.RebootRequired || res.StagedImage != testImg1 || res.StagedDigest != testDigest1 {
		t.Fatalf("unexpected rollback result: %+v", res)
	}
	if res.PreviousImage != testImg2 || res.PreviousDigest != testDigest2 {
		t.Fatalf("expected live booted image %q (%q) as PreviousImage, got %q (%q)", testImg2, testDigest2, res.PreviousImage, res.PreviousDigest)
	}
	if !client.CommandExecuted("sudo kairos-agent upgrade --source 'oci:" + testImg1 + "'") {
		t.Fatalf("expected previous-digest upgrade command, got %v", client.ExecLog)
	}
	if client.CommandExecuted("bootentry") {
		t.Fatalf("permanent rollback must never use bootentry --select fallback: %v", client.ExecLog)
	}

	if _, err := d.Rollback(ctx, client, "", false); err == nil {
		t.Fatal("expected error when previous digest ref is empty")
	}

	// Falls back to state.json booted_image when kairos-agent state omits kairos.image.
	fallbackClient := ssh.NewMockClient()
	fallbackClient.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.4\n", 0)
	fallbackClient.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"booted_image":"`+testImg2+`","booted_digest":"`+testDigest2+`"}}`, 0)
	fallbackClient.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-uuid-2\n", 0)
	fallbackClient.RegisterCommandOutput("sudo kairos-agent upgrade --source", "rollback staged\n", 0)
	res, err = d.Rollback(ctx, fallbackClient, testImg1, false)
	if err != nil || res.PreviousImage != testImg2 || res.PreviousDigest != testDigest2 {
		t.Fatalf("fallback to booted_image failed: res=%+v err=%v", res, err)
	}
}

func TestKairosDriverIsRebootRequired(t *testing.T) {
	ctx := context.Background()
	d := &KairosDriver{}

	t.Run("staged_image with matching boot_id returns true via sudo state.json", func(t *testing.T) {
		client := ssh.NewMockClient()
		// Unprivileged Exec would fail (0600); ExecSudo must succeed.
		client.RegisterCommand("if [ -e /var/lib/nixfleet/state.json ]", &ssh.ExecResult{ExitCode: 1, Stderr: "Permission denied"})
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"staged_image":"`+testImg2+`","staged_boot_id":"boot-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-1\n", 0)

		req, err := d.IsRebootRequired(ctx, client)
		if err != nil || !req {
			t.Fatalf("got (%v, %v), want (true, nil)", req, err)
		}
		if client.CommandExecuted("/var/run/reboot-required") {
			t.Fatal("must never check /var/run/reboot-required")
		}
	})

	t.Run("staged_image with different boot_id returns false", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"kairos":{"staged_image":"`+testImg2+`","staged_boot_id":"boot-1"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-2\n", 0)

		req, err := d.IsRebootRequired(ctx, client)
		if err != nil || req {
			t.Fatalf("got (%v, %v), want (false, nil)", req, err)
		}
	})

	t.Run("no staged_image returns false", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1}`, 0)

		req, err := d.IsRebootRequired(ctx, client)
		if err != nil || req {
			t.Fatalf("got (%v, %v), want (false, nil)", req, err)
		}
		if client.CommandExecuted("/var/run/reboot-required") {
			t.Fatal("must never check /var/run/reboot-required")
		}
	})

	t.Run("corrupt state.json returns parse error", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{corrupt_json`, 0)

		req, err := d.IsRebootRequired(ctx, client)
		if err == nil || req {
			t.Fatalf("expected parse error, got (%v, %v)", req, err)
		}
	})

	t.Run("unreadable state.json returns read error", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommand("sudo if [ -e /var/lib/nixfleet/state.json ]", &ssh.ExecResult{ExitCode: 1, Stderr: "read failed"})

		req, err := d.IsRebootRequired(ctx, client)
		if err == nil || req {
			t.Fatalf("expected read error, got (%v, %v)", req, err)
		}
	})

	t.Run("fallback to kairos-staged.json", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{}`, 0)
		client.RegisterCommandOutput("if [ -f /var/lib/nixfleet/kairos-staged.json ]", `{"staged_image":"`+testImg2+`","staged_boot_id":"boot-1"}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-1\n", 0)

		req, err := d.IsRebootRequired(ctx, client)
		if err != nil || !req {
			t.Fatalf("got (%v, %v), want (true, nil)", req, err)
		}
	})
}

func TestKairosDriverSafeNonAptOps(t *testing.T) {
	ctx := context.Background()
	d := &KairosDriver{}
	client := ssh.NewMockClient()

	if err := d.Cleanup(ctx, client); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if err := d.ConfigurePolicy(ctx, client, DefaultPolicyConfig(PolicySecurityDaily)); !errors.Is(err, ErrUnsupportedOperation) {
		t.Fatalf("ConfigurePolicy(security-daily) = %v, want ErrUnsupportedOperation", err)
	}
	if err := d.ConfigurePolicy(ctx, client, DefaultPolicyConfig(PolicyManual)); err != nil {
		t.Fatalf("ConfigurePolicy(manual) = %v, want nil", err)
	}
	if err := d.ScheduleReboot(ctx, client, 5*time.Minute); err != nil {
		t.Fatalf("ScheduleReboot: %v", err)
	}
	if err := d.CancelReboot(ctx, client); err != nil {
		t.Fatalf("CancelReboot: %v", err)
	}

	if client.CommandExecuted("apt-get") || client.CommandExecuted("/etc/apt/") {
		t.Fatalf("KairosDriver executed APT operation: %v", client.ExecLog)
	}
}
