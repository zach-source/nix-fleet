package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNixUpdateDryRun(t *testing.T) {
	dir := t.TempDir()
	log, lock, inv := filepath.Join(dir, "nix.log"), filepath.Join(dir, "flake.lock"), filepath.Join(dir, "hosts.yaml")
	// The fake nix uses shell builtins only. The build fails, so no row uses SSH.
	script := `#!/bin/sh
echo "$*" >> "$NIX_TEST_LOG"
case "$*" in
"flake update"*) echo new > flake.lock; echo 'Updated input';;
build*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inv, []byte("hosts:\n  web:\n    base: ubuntu\n    addr: 127.0.0.1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("NIX_TEST_LOG", log)
	// rootCmd() resets the global flags that a run leaves set.
	t.Cleanup(func() { rootCmd() })

	const deploy = "Would deploy to 1 host(s) if an input changes:\n  - web (127.0.0.1)\n"
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr string
		out     []string
		nix     []string // nil: no nix process starts
	}{
		{"dry run", []string{"--dry-run"}, "", []string{"Would update flake inputs: nixpkgs\n"}, nil},
		{"dry run does not read the inventory", []string{"--dry-run", "-i", "/nonexistent"}, "", nil, nil},
		{"dry run names the inputs", []string{"--dry-run", "--input", "a", "--input", "b"}, "", []string{"Would update flake inputs: a, b\n"}, nil},
		{"dry run wins over apply", []string{"--apply", "--dry-run"}, "", []string{"Would update flake inputs: nixpkgs\n", deploy}, nil},
		{"dry run wins over skip-verify", []string{"--apply", "--skip-verify", "--dry-run"}, "", []string{deploy}, nil},
		{"dry run of an unknown host", []string{"--apply", "--dry-run", "-H", "nope"}, "not found in inventory", nil, nil},
		{"update", nil, "", nil, []string{"flake update nixpkgs", "eval "}},
		{"apply", []string{"--apply"}, "failed to deploy", nil, []string{"flake update nixpkgs", "eval ", "build "}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(lock, []byte("old\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(log); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd := rootCmd()
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append([]string{"-f", dir, "-i", inv, "nix", "update"}, tt.args...))
			err := cmd.Execute()
			if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			for _, want := range tt.out {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("output has no %q:\n%s", want, out.String())
				}
			}
			if tt.args != nil && !strings.Contains(strings.Join(tt.args, " "), "--apply") && strings.Contains(out.String(), "Would deploy") {
				t.Fatalf("output has a deploy line without --apply:\n%s", out.String())
			}
			ran, _ := os.ReadFile(log)
			calls := strings.Split(strings.TrimSuffix(string(ran), "\n"), "\n")
			if len(ran) == 0 {
				calls = nil
			}
			if len(calls) != len(tt.nix) {
				t.Fatalf("nix calls = %q, want %q", calls, tt.nix)
			}
			for i, want := range tt.nix {
				if !strings.HasPrefix(calls[i], want) {
					t.Fatalf("nix call %d = %q, want %q", i, calls[i], want)
				}
			}
			got, err := os.ReadFile(lock)
			if err != nil {
				t.Fatal(err)
			}
			want := "old\n"
			if tt.nix != nil {
				want = "new\n"
			}
			if string(got) != want {
				t.Fatalf("flake.lock = %q, want %q", got, want)
			}
		})
	}
}
