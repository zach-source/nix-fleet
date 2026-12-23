package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nixfleet/nixfleet/internal/network"
)

func TestNetworkReconcile(t *testing.T) {
	flags := networkReconcileCmd().Flags()
	if f := flags.Lookup("apply"); f == nil || f.DefValue != "false" {
		t.Fatalf("--apply must exist with default false, got %+v", f)
	}
	if flags.Lookup("prune") != nil {
		t.Fatal("--prune must not exist")
	}

	var requests []string
	pvid := "1"
	failWrite := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPatch && failWrite {
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		if r.Method == http.MethodPatch {
			body := map[string]string{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			pvid = body["pvid"]
			return
		}
		tables := map[string]string{
			"/rest/interface":             `[{"name":"ether1","type":"ether"},{"name":"sfp1","type":"ether"}]`,
			"/rest/interface/ethernet":    `[]`,
			"/rest/interface/bridge":      `[{"name":"bridge","vlan-filtering":"true"}]`,
			"/rest/interface/bridge/port": `[{".id":"*1","interface":"sfp1","pvid":"` + pvid + `"}]`,
			"/rest/interface/bridge/vlan": `[{"vlan-ids":"8","tagged":""}]`,
			"/rest/interface/bonding":     `[]`,
		}
		_, _ = io.WriteString(w, tables[r.URL.Path])
	}))
	defer srv.Close()
	host, portText, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portText)

	dir := t.TempDir()
	// The CLI evaluates only this fixture; no Nix or fleet endpoint is invoked.
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$NET_TEST_CONFIG\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("NETWORK_PASSWORD", "test-password")
	previousFlake := flakePath
	flakePath = dir
	t.Cleanup(func() { flakePath = previousFlake })

	run := func(t *testing.T, edit func(*network.Config), args ...string) (string, error) {
		t.Helper()
		cfg := network.Config{
			Enable: true, Vendor: "routeros", Host: host, Port: port, ManagementPort: "ether1",
			VLANs: []network.VLAN{{ID: 8}},
			Ports: []network.PortSpec{{Name: "sfp1", PVID: 8}},
		}
		if edit != nil {
			edit(&cfg)
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("NET_TEST_CONFIG", string(raw))
		requests = nil
		var out bytes.Buffer
		cmd := networkCmd()
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"reconcile", "sw"}, args...))
		err = cmd.Execute()
		return out.String(), err
	}
	has := func(t *testing.T, out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Fatalf("output has no %q:\n%s", w, out)
			}
		}
	}
	noWrite := func(t *testing.T) {
		t.Helper()
		for _, r := range requests {
			if !strings.HasPrefix(r, "GET ") {
				t.Fatalf("wrote: %q", requests)
			}
		}
	}

	t.Run("no host", func(t *testing.T) {
		cmd := networkCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"reconcile"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "specify a host") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("two hosts", func(t *testing.T) {
		if _, err := run(t, nil, "sw2", "--apply"); err == nil || len(requests) != 0 {
			t.Fatalf("err %v, requests %q", err, requests)
		}
	})
	t.Run("a config error is an error", func(t *testing.T) {
		_, err := run(t, func(c *network.Config) { c.Host = "" }, "--apply")
		if err == nil || len(requests) != 0 {
			t.Fatalf("err %v, requests %q", err, requests)
		}
	})
	t.Run("no password", func(t *testing.T) {
		t.Setenv("NETWORK_PASSWORD", "")
		_, err := run(t, nil, "--apply")
		if err == nil || !strings.Contains(err.Error(), "password") || len(requests) != 0 {
			t.Fatalf("err %v, requests %q", err, requests)
		}
	})
	t.Run("notes are in the output", func(t *testing.T) {
		out, err := run(t, func(c *network.Config) { c.Ports[0].Host = "hs-2" })
		if err != nil {
			t.Fatal(err)
		}
		has(t, out, "Notes (1)", "port sfp1: link down")
	})
	t.Run("unifi", func(t *testing.T) {
		_, err := run(t, func(c *network.Config) { c.Vendor, c.Device = "unifi", "aa:bb:cc:00:00:01" }, "--apply")
		if err == nil || !strings.Contains(err.Error(), "nixfleet-bng") || len(requests) != 0 {
			t.Fatalf("err %v, requests %q", err, requests)
		}
	})
	t.Run("a plan error is an error", func(t *testing.T) {
		out, err := run(t, func(c *network.Config) { c.ManagementPort = "" })
		if err == nil || !strings.Contains(err.Error(), "managementPort is empty") {
			t.Fatalf("err %v, output:\n%s", err, out)
		}
	})
	t.Run("refused dry run", func(t *testing.T) {
		out, err := run(t, func(c *network.Config) { c.Ports = append(c.Ports, network.PortSpec{Name: "sfp9"}) })
		if err == nil {
			t.Fatal("want an error")
		}
		has(t, out, "port sfp1: pvid 1 -> 8", "Refused (1)", "port sfp9: not found", "port ether1: not declared")
		if strings.Contains(out, "--apply") {
			t.Fatalf("a refused plan offers --apply:\n%s", out)
		}
		noWrite(t)
	})
	t.Run("refused apply", func(t *testing.T) {
		_, err := run(t, func(c *network.Config) { c.Ports = append(c.Ports, network.PortSpec{Name: "sfp9"}) }, "--apply")
		if err == nil {
			t.Fatal("want an error")
		}
		noWrite(t)
	})
	t.Run("dry run", func(t *testing.T) {
		out, err := run(t, nil)
		if err != nil {
			t.Fatal(err)
		}
		has(t, out, `Reconcile plan for "sw"`, "Changes (1)", "port sfp1: pvid 1 -> 8", "Kept", "--apply")
		if strings.Contains(out, "(0)") || strings.Contains(out, "No changes.") {
			t.Fatalf("output has an empty section:\n%s", out)
		}
		noWrite(t)
	})
	t.Run("a failed write is an error", func(t *testing.T) {
		failWrite = true
		defer func() { failWrite = false }()
		out, err := run(t, nil, "--apply")
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") || strings.Contains(out, "applied:") {
			t.Fatalf("err %v, output:\n%s", err, out)
		}
	})
	t.Run("apply", func(t *testing.T) {
		out, err := run(t, nil, "--apply")
		if err != nil {
			t.Fatal(err)
		}
		has(t, out, "applied: port sfp1: pvid 1 -> 8")
		if pvid != "8" {
			t.Fatalf("pvid %q", pvid)
		}
	})
	t.Run("--dry-run wins over --apply", func(t *testing.T) {
		dryRun, pvid = true, "1"
		defer func() { dryRun, pvid = false, "8" }()
		out, err := run(t, nil, "--apply")
		if err != nil {
			t.Fatal(err)
		}
		has(t, out, "Changes (1)", "dry run")
		noWrite(t)
	})
	t.Run("no change", func(t *testing.T) {
		out, err := run(t, nil)
		if err != nil {
			t.Fatal(err)
		}
		has(t, out, "No changes.")
		if strings.Contains(out, "--apply") {
			t.Fatalf("an empty plan offers --apply:\n%s", out)
		}
	})
}
