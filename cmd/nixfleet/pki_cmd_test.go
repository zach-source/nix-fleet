package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nixfleet/nixfleet/internal/pki"
)

// The exported Secret manifest embeds tls.key, so the file must never be
// group- or world-readable, including when it overwrites a looser file.
func TestWriteK8sSecretFileIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca-secret.yaml")

	if err := os.WriteFile(path, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeK8sSecretFile(path, []byte(`{"kind":"Secret"}`)); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("mode = %04o, want 0600", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"kind":"Secret"}` {
		t.Errorf("content = %q, want the new manifest", data)
	}
}

// pkiDir makes a CA in a new directory. A fake age copies the data, so the
// test does not need the real program.
func pkiDir(t *testing.T) string {
	t.Helper()
	// rootCmd() resets the global flags that a run leaves set.
	t.Cleanup(func() { rootCmd() })
	bin := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\nif [ \"$1\" = --encrypt ]; then cat > \"$last\"; else cat \"$last\"; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "age"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	if out, err := runCLI(t, "pki", "init", "--pki-dir", dir, "--recipient", "age1x"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return dir
}

func TestPKIIssueRefusesBadConfigValidity(t *testing.T) {
	issue := func(t *testing.T, validity string) (string, error) {
		t.Helper()
		dir := pkiDir(t)
		config := filepath.Join(t.TempDir(), "pki.yaml")
		yaml := "recipients: [age1x]\nhosts:\n  h1:\n    sans: [h1.example.com]\n    certificates:\n      web:\n        validity: " + validity + "\n"
		if err := os.WriteFile(config, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := runCLI(t, "pki", "issue", "h1", "--name", "web", "--config", config, "--pki-dir", dir)
		t.Log(out)
		return filepath.Join(dir, "hosts", "h1", "web.crt"), err
	}

	t.Run("bad", func(t *testing.T) {
		crt, err := issue(t, "12abcd")
		if err == nil || !strings.Contains(err.Error(), "h1") || !strings.Contains(err.Error(), "12abcd") {
			t.Errorf("error = %v, want one that names h1 and 12abcd", err)
		}
		if _, err := os.Stat(crt); !os.IsNotExist(err) {
			t.Errorf("stat %s = %v, want no certificate", crt, err)
		}
	})

	t.Run("good", func(t *testing.T) {
		crt, err := issue(t, "30d")
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(crt)
		if err != nil {
			t.Fatal(err)
		}
		info, err := pki.ParseCertInfo(data)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.NotAfter.Sub(info.NotBefore); got != 30*24*time.Hour {
			t.Errorf("lifetime = %v, want 30 days", got)
		}
		if !slices.Contains(info.SANs, "h1.example.com") {
			t.Errorf("SANs = %v, want h1.example.com", info.SANs)
		}
	})
}

// Without --allow-dns the command cannot listen, so this test cannot hang.
func TestPKIServeRefusesZeroMaxValidity(t *testing.T) {
	_, err := runCLI(t, "pki", "certmanager", "serve", "--pki-dir", pkiDir(t), "--max-validity", "0d")
	if err == nil || !strings.Contains(err.Error(), "invalid --max-validity") {
		t.Errorf("error = %v, want invalid --max-validity", err)
	}
}
