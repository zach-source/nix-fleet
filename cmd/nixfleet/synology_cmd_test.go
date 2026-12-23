package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nixfleet/nixfleet/internal/synology"
)

func TestSynologyConnectTLSConfig(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":true,"data":{"sid":"test-session"}}`)
	}))
	defer srv.Close()
	host, portText, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	// The CLI evaluates only this fixture; no Nix or fleet endpoint is invoked.
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$DSM_TEST_CONFIG\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("SYNOLOGY_PASSWORD", "test-password")
	previousFlake := flakePath
	flakePath = dir
	t.Cleanup(func() { flakePath = previousFlake })
	for _, tt := range []struct {
		name    string
		verify  bool
		ca      string
		wantErr bool
	}{
		{"legacy", false, "", false},
		{"untrusted", true, "", true},
		{"trusted CA", true, caFile, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := synology.Config{Enable: true, Host: host, Port: port, HTTPS: true, VerifyTLS: tt.verify, CAFile: tt.ca}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("DSM_TEST_CONFIG", string(raw))
			cl, _, err := synologyConnect(context.Background(), synologyCmd(), "fixture")
			if (err != nil) != tt.wantErr {
				t.Fatalf("connect error = %v, want error %v", err, tt.wantErr)
			}
			if cl != nil {
				cl.Logout(context.Background())
			}
		})
	}
}

func TestSynologyReconcileDryRun(t *testing.T) {
	var writes []string
	var luns string
	nfs := `[]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := `{}`
		switch call := r.FormValue("api") + " " + r.FormValue("method"); call {
		case "SYNO.API.Auth login":
			data = `{"sid":"test-session"}`
		case "SYNO.API.Auth logout":
		case "SYNO.Core.ISCSI.LUN list":
			data = `{"luns":` + luns + `}`
		case "SYNO.Core.Share list":
			data = `{"shares":[{"name":"data"}]}`
		case "SYNO.Core.FileServ.NFS.SharePrivilege load":
			data = `{"rule":` + nfs + `}`
		default:
			writes = append(writes, call)
		}
		_, _ = io.WriteString(w, `{"success":true,"data":`+data+`}`)
	}))
	defer srv.Close()
	host, portText, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portText)

	dir := t.TempDir()
	// The CLI evaluates only this fixture and calls no Nix or fleet endpoint.
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$DSM_TEST_CONFIG\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("SYNOLOGY_PASSWORD", "test-password")
	// rootCmd() resets the global flags that a run leaves set.
	t.Cleanup(func() { rootCmd() })

	full := synology.Config{
		Enable: true, Host: host, Port: port,
		ISCSILUNs:  []synology.LUN{{Name: "new", Size: "1G"}, {Name: "grow", Size: "2G"}},
		NFSExports: []synology.NFSExport{{Name: "data", Rules: []synology.NFSRule{{Client: "127.0.0.1"}}}},
		Settings:   []synology.Setting{{API: "SYNO.Test.Setting", Method: "set"}},
	}
	extraOnly := synology.Config{Enable: true, Host: host, Port: port}
	const (
		fullLUNs  = `[{"name":"grow","uuid":"u1","size":1073741824},{"name":"extra","uuid":"u2","size":1}]`
		extraLUNs = `[{"name":"extra","uuid":"u2","size":1}]`
		hint      = "run again with --apply and without --dry-run"
	)
	for _, tt := range []struct {
		name   string
		cfg    synology.Config
		luns   string
		args   []string
		hint   bool
		writes []string
	}{
		{"no flag", full, fullLUNs, nil, true, nil},
		{"dry run", full, fullLUNs, []string{"--dry-run"}, true, nil},
		{"dry run wins over apply", full, fullLUNs, []string{"--apply", "--dry-run"}, true, nil},
		{"dry run wins over every flag", full, fullLUNs, []string{"--apply", "--prune", "--allow-resize", "--dry-run"}, true, nil},
		{"dry run wins over prune alone", extraOnly, extraLUNs, []string{"--apply", "--prune", "--dry-run"}, true, nil},
		{"no change", extraOnly, `[]`, []string{"--dry-run"}, false, nil},
		{"undeclared LUN without prune", extraOnly, extraLUNs, []string{"--dry-run"}, false, nil},
		{"apply", full, fullLUNs, []string{"--apply"}, false, []string{
			"SYNO.Core.ISCSI.LUN create", "SYNO.Core.FileServ.NFS.SharePrivilege save", "SYNO.Test.Setting set",
		}},
		{"apply every flag", full, fullLUNs, []string{"--apply", "--prune", "--allow-resize"}, false, []string{
			"SYNO.Core.ISCSI.LUN create", "SYNO.Core.ISCSI.LUN set", "SYNO.Core.FileServ.NFS.SharePrivilege save",
			"SYNO.Test.Setting set", "SYNO.Core.ISCSI.LUN safe_delete",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("DSM_TEST_CONFIG", string(raw))
			writes, luns = nil, tt.luns
			var out bytes.Buffer
			cmd := rootCmd()
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append([]string{"-f", dir, "synology", "reconcile", "nas"}, tt.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(writes, tt.writes) {
				t.Fatalf("writes = %q, want %q", writes, tt.writes)
			}
			if got := strings.Contains(out.String(), hint); got != tt.hint {
				t.Fatalf("hint = %v, want %v:\n%s", got, tt.hint, out.String())
			}
		})
	}
}
