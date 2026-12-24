package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nixfleet/nixfleet/internal/inventory"
	"github.com/nixfleet/nixfleet/internal/ssh"
	"github.com/nixfleet/nixfleet/internal/state"
)

func TestCheckHostUpdatesDispatch(t *testing.T) {
	ctx := context.Background()
	srv := &Server{
		stateMgr: state.NewManager(),
	}
	sched := NewScheduler(srv)

	t.Run("ubuntu runs apt and updates state", func(t *testing.T) {
		client := ssh.NewMockClient()
		client.RegisterCommandOutput("sudo apt-get update", "", 0)
		client.RegisterCommandOutput("apt list --upgradable", "openssl/noble-security 3.0.13-1 amd64 [upgradable from: 3.0.13-0]\nnginx/noble-updates 1.24.0-2 amd64 [upgradable from: 1.24.0-1]\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"base":"ubuntu"}`, 0)

		host := &inventory.Host{Name: "web1", Base: inventory.BaseUbuntu, Addr: "10.0.0.1"}
		pending, security, err := sched.checkHostUpdates(ctx, host, client)
		if err != nil {
			t.Fatalf("checkHostUpdates: %v", err)
		}
		if pending != 2 || security != 1 {
			t.Fatalf("got (%d, %d), want (2, 1)", pending, security)
		}
		if !client.CommandExecuted("sudo apt-get update") || !client.CommandExecuted("apt list --upgradable") {
			t.Fatalf("expected apt commands, got %v", client.ExecLog)
		}
		if client.CommandExecuted("kairos-agent") {
			t.Fatalf("ubuntu must not run kairos-agent: %v", client.ExecLog)
		}
	})

	t.Run("kairos runs kairos-agent state and never apt-get", func(t *testing.T) {
		const img1 = "ghcr.io/stigenai/k0s-kairos/base:v4.9.3@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		const img2 = "ghcr.io/stigenai/k0s-kairos/base:v4.9.4@sha256:2222222222222222222222222222222222222222222222222222222222222222"

		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.3\n  flavor: ubuntu-24.04\n  image: "+img1+"\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"base":"kairos","kairos":{"booted_image":"`+img1+`"}}`, 0)

		host := &inventory.Host{
			Name: "k1",
			Base: inventory.BaseKairos,
			Addr: "10.0.0.9",
			OSUpdate: inventory.OSUpdateConfig{
				KairosImage: img2,
			},
		}
		pending, security, err := sched.checkHostUpdates(ctx, host, client)
		if err != nil {
			t.Fatalf("checkHostUpdates: %v", err)
		}
		if pending != 1 || security != 0 {
			t.Fatalf("got (%d, %d), want (1, 0)", pending, security)
		}
		if client.CommandExecuted("apt-get") || client.CommandExecuted("apt list") {
			t.Fatalf("kairos must never run apt: %v", client.ExecLog)
		}
		if !client.CommandExecuted("kairos-agent state") {
			t.Fatalf("expected kairos-agent state, got %v", client.ExecLog)
		}
	})

	t.Run("kairos clears stale staged fields after reboot completes", func(t *testing.T) {
		const digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		const digest2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		const img1 = "ghcr.io/stigenai/k0s-kairos/base:v4.9.3@" + digest1
		const img2 = "ghcr.io/stigenai/k0s-kairos/base:v4.9.4@" + digest2

		client := ssh.NewMockClient()
		client.RegisterCommandOutput("kairos-agent state", "boot: active_boot\nkairos:\n  version: v4.9.4\n  flavor: ubuntu-24.04\n  image: "+img2+"\n", 0)
		client.RegisterCommandOutput("sudo if [ -e /var/lib/nixfleet/state.json ]", `{"state_version":1,"base":"kairos","reboot_required":true,"kairos":{"booted_image":"`+img1+`","booted_digest":"`+digest1+`","staged_image":"`+img2+`","staged_digest":"`+digest2+`","staged_boot_id":"boot-1","staged_at":"2026-12-24T00:00:00Z"}}`, 0)
		client.RegisterCommandOutput("cat /proc/sys/kernel/random/boot_id", "boot-2\n", 0)

		host := &inventory.Host{
			Name: "k1",
			Base: inventory.BaseKairos,
			Addr: "10.0.0.9",
			OSUpdate: inventory.OSUpdateConfig{
				KairosImage: img2,
			},
		}
		pending, _, err := sched.checkHostUpdates(ctx, host, client)
		if err != nil {
			t.Fatalf("checkHostUpdates: %v", err)
		}
		if pending != 0 {
			t.Fatalf("expected 0 pending after booting img2, got %d", pending)
		}
		var writeCmd string
		for _, cmd := range client.ExecLog {
			if strings.Contains(cmd, "NIXFLEET_STATE") {
				writeCmd = cmd
			}
		}
		if writeCmd == "" {
			t.Fatalf("expected WriteState command in ExecLog: %v", client.ExecLog)
		}
		const startMarker = "<< 'NIXFLEET_STATE'\n"
		const endMarker = "\nNIXFLEET_STATE"
		startIdx := strings.Index(writeCmd, startMarker)
		endIdx := strings.Index(writeCmd, endMarker)
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatalf("could not extract state JSON from writeCmd:\n%s", writeCmd)
		}
		payload := writeCmd[startIdx+len(startMarker) : endIdx]
		var written state.HostState
		if err := json.Unmarshal([]byte(payload), &written); err != nil {
			t.Fatalf("unmarshal written state: %v\npayload:\n%s", err, payload)
		}
		if written.RebootRequired {
			t.Fatalf("expected RebootRequired=false, got true")
		}
		if written.Kairos == nil {
			t.Fatal("expected Kairos state to be present")
		}
		if written.Kairos.StagedImage != "" || written.Kairos.StagedDigest != "" || written.Kairos.StagedBootID != "" || !written.Kairos.StagedAt.IsZero() {
			t.Fatalf("expected staged fields to be cleared, got %+v", written.Kairos)
		}
		if written.Kairos.BootedImage != img2 || written.Kairos.BootedDigest != digest2 {
			t.Fatalf("expected booted_image=%q booted_digest=%q, got %+v", img2, digest2, written.Kairos)
		}
	})

	t.Run("nixos skips with zero SSH commands", func(t *testing.T) {
		client := ssh.NewMockClient()
		host := &inventory.Host{Name: "nix1", Base: inventory.BaseNixOS, Addr: "10.0.0.2"}
		pending, security, err := sched.checkHostUpdates(ctx, host, client)
		if err != nil {
			t.Fatalf("checkHostUpdates: %v", err)
		}
		if pending != 0 || security != 0 {
			t.Fatalf("got (%d, %d), want (0, 0)", pending, security)
		}
		if len(client.ExecLog) != 0 {
			t.Fatalf("nixos must execute zero SSH commands, got %v", client.ExecLog)
		}
	})

	t.Run("dgx returns unsupported error with zero SSH commands", func(t *testing.T) {
		client := ssh.NewMockClient()
		host := &inventory.Host{Name: "dgx1", Base: inventory.BaseDGX, Addr: "10.0.0.3"}
		if _, _, err := sched.checkHostUpdates(ctx, host, client); err == nil {
			t.Fatal("expected error for dgx")
		}
		if len(client.ExecLog) != 0 {
			t.Fatalf("dgx must execute zero SSH commands, got %v", client.ExecLog)
		}
	})
}

type recordingPool struct {
	dialed []string
}

func (p *recordingPool) GetWithUser(_ context.Context, host string, _ int, _ string) (*ssh.Client, error) {
	p.dialed = append(p.dialed, host)
	return nil, errors.New("offline")
}

func (p *recordingPool) Close() error { return nil }

func TestRunUpdateCheckHostFiltering(t *testing.T) {
	inv := inventory.NewInventory()
	inv.Hosts["ubu"] = &inventory.Host{Name: "ubu", Base: inventory.BaseUbuntu, Addr: "10.0.0.1"}
	inv.Hosts["k1"] = &inventory.Host{Name: "k1", Base: inventory.BaseKairos, Addr: "10.0.0.2"}
	inv.Hosts["nix"] = &inventory.Host{Name: "nix", Base: inventory.BaseNixOS, Addr: "10.0.0.3"}
	inv.Hosts["dgx"] = &inventory.Host{Name: "dgx", Base: inventory.BaseDGX, Addr: "10.0.0.4"}
	inv.Hosts["mac"] = &inventory.Host{Name: "mac", Base: inventory.BaseDarwin, Addr: "10.0.0.5"}
	inv.Hosts["nas"] = &inventory.Host{Name: "nas", Base: inventory.BaseSynology, Addr: "10.0.0.6"}
	inv.Hosts["sw"] = &inventory.Host{Name: "sw", Base: inventory.BaseNetwork, Addr: "10.0.0.7"}

	pool := &recordingPool{}
	srv := &Server{
		inventory: inv,
		pool:      pool,
		stateMgr:  state.NewManager(),
	}
	sched := NewScheduler(srv)
	sched.runUpdateCheck(context.Background())

	got := map[string]bool{}
	for _, addr := range pool.dialed {
		got[addr] = true
	}
	if !got["10.0.0.1"] || !got["10.0.0.2"] || len(got) != 2 {
		t.Fatalf("expected only ubuntu (10.0.0.1) and kairos (10.0.0.2) to be dialed, got %v", pool.dialed)
	}
}
