package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nixfleet/nixfleet/internal/state"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func allCommands(cmd *cobra.Command) []*cobra.Command {
	all := []*cobra.Command{cmd}
	for _, sub := range cmd.Commands() {
		all = append(all, allCommands(sub)...)
	}
	return all
}

// A local shorthand that a global flag owns makes cobra panic on every call.
func TestCommandFlagsParse(t *testing.T) {
	t.Cleanup(func() { rootCmd() })
	for _, cmd := range allCommands(rootCmd()) {
		t.Run(cmd.CommandPath(), func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic: %v", r)
				}
			}()
			if err := cmd.ParseFlags(nil); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, name := range []string{"deploy", "decrypt"} {
		cmd, _, err := rootCmd().Find([]string{"secrets", name})
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.ParseFlags([]string{"--identity", "key.txt", "-i", "inv"}); err != nil {
			t.Fatal(err)
		}
		ids, err := cmd.Flags().GetStringSlice("identity")
		if err != nil || len(ids) != 1 || ids[0] != "key.txt" || inventoryPath != "inv" {
			t.Fatalf("%s: identity %q, inventory %q, err %v", name, ids, inventoryPath, err)
		}
	}
}

// fakeHost is a loopback SSH server that records each command it receives.
// It returns the inventory file and the record, which the next call empties.
func fakeHost(t *testing.T) (string, func() []string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, nil
	}}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	var mu sync.Mutex
	var commands []string
	serve := func(conn net.Conn) {
		defer conn.Close()
		_, channels, requests, err := ssh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(requests)
		for newChannel := range channels {
			channel, requests, err := newChannel.Accept()
			if err != nil {
				return
			}
			go func() {
				defer channel.Close()
				for req := range requests {
					if req.Type != "exec" {
						_ = req.Reply(false, nil)
						continue
					}
					command := string(req.Payload[4:])
					mu.Lock()
					commands = append(commands, command)
					mu.Unlock()
					_ = req.Reply(true, nil)
					_, _ = io.WriteString(channel, fakeReply(command))
					_, _ = channel.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, 0))
					return
				}
			}()
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	// rollback needs a nix command on PATH. No test here runs it.
	if err := os.WriteFile(filepath.Join(home, "nix"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	addr := listener.Addr().(*net.TCPAddr)
	inventory := filepath.Join(home, "inventory.yaml")
	for path, data := range map[string]string{
		filepath.Join(home, ".ssh", "id_ed25519"):  string(pem.EncodeToMemory(block)),
		filepath.Join(home, ".ssh", "known_hosts"): knownhosts.Line([]string{addr.String()}, signer.PublicKey()) + "\n",
		inventory: fmt.Sprintf("hosts:\n  h1:\n    addr: 127.0.0.1\n    base: ubuntu\n    ssh_user: root\n    ssh_port: %d\n", addr.Port),
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return inventory, func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := commands
		commands = nil
		return got
	}
}

// fakeReply answers as an Ubuntu 24.04 host that has one missing managed file.
func fakeReply(command string) string {
	switch {
	case strings.Contains(command, "do-release-upgrade -c"):
		return "New release '26.04' available.\n"
	case strings.Contains(command, "command -v do-release-upgrade"):
		return "yes\n"
	case strings.Contains(command, "$VERSION_CODENAME"):
		return "24.04|noble\n"
	case strings.HasPrefix(command, "df "):
		return "100000\n"
	case strings.Contains(command, "state.json"):
		return `{"managed_files":{"/etc/x":{"path":"/etc/x","hash":"0123456789abcdef0123"}}}`
	}
	return ""
}

// runCLI runs one command line through rootCmd() and returns what it printed.
func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()

	cmd := rootCmd()
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	runErr := cmd.Execute()
	printed, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(printed), runErr
}

func TestDryRunSendsNoHostWrite(t *testing.T) {
	// rootCmd() resets the global flags that a run leaves set.
	t.Cleanup(func() { rootCmd() })
	inventory, record := fakeHost(t)
	run := func(t *testing.T, args ...string) (string, []string) {
		t.Helper()
		record()
		out, err := runCLI(t, append([]string{"-i", inventory, "-f", t.TempDir()}, args...)...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return out, record()
	}
	sent := func(commands []string, part string) bool {
		return slices.ContainsFunc(commands, func(c string) bool { return strings.Contains(c, part) })
	}

	t.Run("rollback", func(t *testing.T) {
		for _, tt := range []struct {
			args []string
			want string
		}{
			{nil, "previous generation"},
			{[]string{"--to", "3"}, "generation 3"},
		} {
			out, commands := run(t, append([]string{"rollback", "--dry-run"}, tt.args...)...)
			if len(commands) != 0 {
				t.Fatalf("%q sent %q", tt.args, commands)
			}
			if !strings.Contains(out, "h1") || !strings.Contains(out, tt.want) {
				t.Fatalf("%q: output has no host or %q:\n%s", tt.args, tt.want, out)
			}
		}
		if _, commands := run(t, "rollback"); !sent(commands, "--rollback") {
			t.Fatalf("no --rollback without --dry-run: %q", commands)
		}
	})

	t.Run("release-upgrade", func(t *testing.T) {
		upgrade := []string{"os-update", "release-upgrade", "--yes", "--poll", "1ms"}
		hooks := []string{"--pre-hook", "true", "--stop-units", "a.service", "--post-hook", "true"}
		_, check := run(t, append(upgrade, "--check")...)
		for _, extra := range [][]string{nil, hooks} {
			_, commands := run(t, append(append(upgrade, "--dry-run"), extra...)...)
			if !slices.Equal(commands, check) || sent(commands, "sudo") {
				t.Fatalf("%q sent %q, --check sent %q", extra, commands, check)
			}
		}
		if _, commands := run(t, upgrade...); !sent(commands, "sudo") {
			t.Fatalf("no write without --dry-run: %q", commands)
		}
	})

	t.Run("drift-check", func(t *testing.T) {
		for _, extra := range [][]string{nil, {"--save-state=true"}} {
			out, commands := run(t, append([]string{"drift", "check", "--dry-run"}, extra...)...)
			if !strings.Contains(out, "DRIFT DETECTED") {
				t.Fatalf("no drift report:\n%s", out)
			}
			for _, c := range commands {
				if !strings.Contains(c, "then cat ") && !strings.Contains(c, "sha256sum") && !strings.Contains(c, "stat ") {
					t.Fatalf("%q sent %q", extra, c)
				}
			}
		}
		_, dry := run(t, "drift", "check", "--dry-run")
		if _, commands := run(t, "drift", "check"); len(commands) <= len(dry) {
			t.Fatalf("no state write without --dry-run: %q", commands)
		}
	})

	t.Run("kairos-os-update-dry-run", func(t *testing.T) {
		kairosInv := filepath.Join(t.TempDir(), "kairos.yaml")
		data := "hosts:\n  k1:\n    addr: 127.0.0.1\n    base: kairos\n    ssh_user: root\n    os_updates:\n      kairos_image: ghcr.io/stigenai/k0s-kairos/base:v4.9.3@sha256:1111111111111111111111111111111111111111111111111111111111111111\n"
		if err := os.WriteFile(kairosInv, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		record()
		out, err := runCLI(t, "-i", kairosInv, "-f", t.TempDir(), "os-update", "apply", "--dry-run")
		if err != nil {
			t.Fatalf("kairos os-update apply --dry-run: %v\n%s", err, out)
		}
		if cmds := record(); len(cmds) != 0 {
			t.Fatalf("kairos os-update apply --dry-run sent commands: %v", cmds)
		}
		if !strings.Contains(out, "k1") || !strings.Contains(out, "stage-only") {
			t.Fatalf("unexpected apply dry-run output:\n%s", out)
		}

		out, err = runCLI(t, "-i", kairosInv, "-f", t.TempDir(), "os-update", "rollback", "--dry-run", "--to", "ghcr.io/stigenai/k0s-kairos/base:v4.9.2@sha256:0000000000000000000000000000000000000000000000000000000000000000")
		if err != nil {
			t.Fatalf("kairos os-update rollback --dry-run: %v\n%s", err, out)
		}
		if cmds := record(); len(cmds) != 0 {
			t.Fatalf("kairos os-update rollback --dry-run sent commands: %v", cmds)
		}
		if !strings.Contains(out, "k1") || !strings.Contains(out, "roll back") {
			t.Fatalf("unexpected rollback dry-run output:\n%s", out)
		}
	})
}

// The commands that cannot preview. A new command must be here or in dryRunCommands.
var dryRunRefused = []string{
	"cache configure", "cache keygen",
	"juicefs bootstrap", "juicefs csi-secret", "juicefs dump", "juicefs format",
	"juicefs keygen", "juicefs prepare-host", "juicefs secrets",
	"k0s certmanager", "k0s init", "k0s rekey", "k0s token",
	"os-update check", "os-update hold", "os-update unhold",
	"pki certmanager serve", "pki deploy", "pki init", "pki init-intermediate",
	"pki issue", "pki renew", "pki revoke", "pki trust", "pki uninstall-timer",
	"run", "secrets deploy", "secrets edit", "secrets encrypt", "secrets keygen",
	"server", "spire join", "spire leave", "synology get",
}

var requiredFlags = map[string][]string{
	"nixfleet k0s certmanager":             {"--host", "h1"},
	"nixfleet k0s kubeconfig":              {"--host", "h1"},
	"nixfleet k0s token":                   {"--host", "h1"},
	"nixfleet pull-mode install":           {"--repo", "r"},
	"nixfleet pull-mode webhook-signature": {"--secret-file", "f"},
}

// stubCommand runs one command line with the RunE of the command replaced.
// It reports if the RunE started, and the value of --dry-run that it saw.
func stubCommand(t *testing.T, path string, args []string) (started, sawDryRun bool, err error) {
	t.Helper()
	root := rootCmd()
	for _, cmd := range allCommands(root) {
		if cmd.CommandPath() != path {
			continue
		}
		cmd.Args = cobra.ArbitraryArgs
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			started = true
			sawDryRun, _ = cmd.Flags().GetBool("dry-run")
			return nil
		}
	}
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	err = root.Execute()
	return started, sawDryRun, err
}

func TestDryRunGuard(t *testing.T) {
	t.Cleanup(func() { rootCmd() })
	found := map[string]bool{}
	for _, cmd := range allCommands(rootCmd()) {
		path := cmd.CommandPath()
		if cmd.HasParent() && (cmd.PersistentPreRun != nil || cmd.PersistentPreRunE != nil) {
			t.Errorf("%s: a PersistentPreRun below the root skips the --dry-run guard", path)
		}
		if !cmd.Runnable() {
			continue
		}
		found[path] = true
		refused := slices.Contains(dryRunRefused, strings.TrimPrefix(path, "nixfleet "))
		if refused == dryRunCommands[path] {
			t.Errorf("%s: must be in exactly one of dryRunCommands and dryRunRefused", path)
			continue
		}
		words := append(strings.Fields(path)[1:], requiredFlags[path]...)
		for _, row := range []struct {
			args []string
			dry  bool
		}{
			{append([]string{"--dry-run"}, words...), true},
			{append(slices.Clone(words), "--dry-run"), true},
			{words, false},
			{append(slices.Clone(words), "--dry-run=false"), false},
		} {
			started, sawDryRun, err := stubCommand(t, path, row.args)
			if row.dry && refused {
				if started || err == nil || !strings.Contains(err.Error(), "does not support --dry-run") {
					t.Errorf("%q: started=%v err=%v, want a refusal", row.args, started, err)
				}
			} else if !started || err != nil || sawDryRun != row.dry {
				t.Errorf("%q: started=%v dry-run=%v err=%v", row.args, started, sawDryRun, err)
			}
		}
	}
	for path := range dryRunCommands {
		if !found[path] {
			t.Errorf("dryRunCommands has %q, which is not a command", path)
		}
	}
	for _, name := range dryRunRefused {
		if !found["nixfleet "+name] {
			t.Errorf("dryRunRefused has %q, which is not a command", name)
		}
	}
}

func TestDryRunRefusesOutputFile(t *testing.T) {
	t.Cleanup(func() { rootCmd() })
	file := filepath.Join(t.TempDir(), "out")
	out, err := runCLI(t, "--dry-run", "pki", "certmanager", "issuer", "-o", file)
	if err == nil || !strings.Contains(err.Error(), "does not support --dry-run") {
		t.Fatalf("err %v\n%s", err, out)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("made the output file: %v", err)
	}
	for _, path := range []string{"secrets decrypt", "pki certmanager export", "k0s kubeconfig"} {
		args := append(strings.Fields(path), requiredFlags["nixfleet "+path]...)
		started, _, err := stubCommand(t, "nixfleet "+path, append(args, "--dry-run", "--output", file))
		if started || err == nil {
			t.Errorf("%s: started=%v err=%v, want a refusal", path, started, err)
		}
	}
	if out, err := runCLI(t, "pki", "certmanager", "issuer", "--dry-run"); err != nil || !strings.Contains(out, "ClusterIssuer") {
		t.Fatalf("err %v\n%s", err, out)
	}
}

func TestResolveKairosRollbackTarget(t *testing.T) {
	const digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const imgWithDigest = "ghcr.io/stigenai/k0s-kairos/base:v4.9.3@" + digest1

	t.Run("uses already digest-pinned previous_image", func(t *testing.T) {
		got, err := resolveKairosRollbackTarget(&state.KairosState{PreviousImage: imgWithDigest}, false)
		if err != nil || got != imgWithDigest {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, imgWithDigest)
		}
	})

	t.Run("synthesizes digest-pinned ref from previous_image and previous_digest", func(t *testing.T) {
		got, err := resolveKairosRollbackTarget(&state.KairosState{
			PreviousImage:  "ghcr.io/stigenai/k0s-kairos/base:v4.9.3",
			PreviousDigest: digest1,
		}, false)
		want := "ghcr.io/stigenai/k0s-kairos/base@" + digest1
		if err != nil || got != want {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, want)
		}
	})

	t.Run("preserves registry port when stripping tag", func(t *testing.T) {
		got, err := resolveKairosRollbackTarget(&state.KairosState{
			PreviousImage:  "localhost:5000/k0s-kairos/base:v4.9.3",
			PreviousDigest: digest1,
		}, false)
		want := "localhost:5000/k0s-kairos/base@" + digest1
		if err != nil || got != want {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, want)
		}
	})

	t.Run("fails safely with guidance when no digest is available", func(t *testing.T) {
		_, err := resolveKairosRollbackTarget(&state.KairosState{
			PreviousImage: "ghcr.io/stigenai/k0s-kairos/base:v4.9.3",
		}, false)
		if err == nil || !strings.Contains(err.Error(), "--to") {
			t.Fatalf("expected guidance error, got %v", err)
		}
	})

	t.Run("allows mutable previous_image when allowMutable is true", func(t *testing.T) {
		got, err := resolveKairosRollbackTarget(&state.KairosState{
			PreviousImage: "ghcr.io/stigenai/k0s-kairos/base:v4.9.3",
		}, true)
		if err != nil || got != "ghcr.io/stigenai/k0s-kairos/base:v4.9.3" {
			t.Fatalf("got (%q, %v)", got, err)
		}
	})
}

func TestKairosOSUpdateExitErrorsAndRollbackSynthesis(t *testing.T) {
	t.Cleanup(func() { rootCmd() })
	const digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, nil
	}}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	var mu sync.Mutex
	var stateJSON string
	var commands []string

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, channels, requests, err := ssh.NewServerConn(c, config)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(requests)
				for newChannel := range channels {
					ch, reqs, err := newChannel.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range reqs {
							if req.Type != "exec" {
								_ = req.Reply(false, nil)
								continue
							}
							cmd := string(req.Payload[4:])
							mu.Lock()
							commands = append(commands, cmd)
							st := stateJSON
							mu.Unlock()
							_ = req.Reply(true, nil)
							switch {
							case strings.Contains(cmd, "kairos-agent state"):
								_, _ = io.WriteString(ch, "boot: active_boot\nkairos:\n  version: v4.9.4\n  image: ghcr.io/stigenai/k0s-kairos/base:v4.9.4@sha256:2222222222222222222222222222222222222222222222222222222222222222\n")
							case strings.Contains(cmd, "cat /proc/sys/kernel/random/boot_id"):
								_, _ = io.WriteString(ch, "boot-2\n")
							case strings.Contains(cmd, "if [ -e /var/lib/nixfleet/state.json ]"):
								_, _ = io.WriteString(ch, st)
							}
							_, _ = ch.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, 0))
							return
						}
					}()
				}
			}(conn)
		}
	}()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	invPath := filepath.Join(home, "inventory.yaml")
	for path, data := range map[string]string{
		filepath.Join(home, ".ssh", "id_ed25519"):  string(pem.EncodeToMemory(block)),
		filepath.Join(home, ".ssh", "known_hosts"): knownhosts.Line([]string{addr.String()}, signer.PublicKey()) + "\n",
		invPath: fmt.Sprintf("hosts:\n  k1:\n    addr: 127.0.0.1\n    base: kairos\n    ssh_user: root\n    ssh_port: %d\n", addr.Port),
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("os-update apply returns non-zero error on failure", func(t *testing.T) {
		out, err := runCLI(t, "-i", invPath, "-f", t.TempDir(), "os-update", "apply", "--image", "ghcr.io/stigenai/k0s-kairos/base:latest")
		if err == nil || !strings.Contains(err.Error(), "1 host(s) failed") {
			t.Fatalf("expected non-zero failure error, got err=%v\n%s", err, out)
		}
	})

	t.Run("os-update rollback returns non-zero error on failure", func(t *testing.T) {
		out, err := runCLI(t, "-i", invPath, "-f", t.TempDir(), "os-update", "rollback", "--yes", "--to", "ghcr.io/stigenai/k0s-kairos/base:latest")
		if err == nil || !strings.Contains(err.Error(), "1 host(s) failed") {
			t.Fatalf("expected non-zero failure error, got err=%v\n%s", err, out)
		}
	})

	t.Run("os-update rollback synthesizes digest-pinned ref from previous_image + previous_digest", func(t *testing.T) {
		mu.Lock()
		stateJSON = fmt.Sprintf(`{"state_version":1,"base":"kairos","kairos":{"previous_image":"ghcr.io/stigenai/k0s-kairos/base:v4.9.3","previous_digest":"%s"}}`, digest1)
		commands = nil
		mu.Unlock()

		out, err := runCLI(t, "-i", invPath, "-f", t.TempDir(), "os-update", "rollback", "--yes")
		if err != nil {
			t.Fatalf("expected synthesized rollback to succeed, got err=%v\n%s", err, out)
		}
		mu.Lock()
		recorded := slices.Clone(commands)
		mu.Unlock()
		wantImg := "oci:ghcr.io/stigenai/k0s-kairos/base@" + digest1
		if !slices.ContainsFunc(recorded, func(c string) bool {
			return strings.Contains(c, "kairos-agent upgrade --source") && strings.Contains(c, wantImg)
		}) {
			t.Fatalf("expected kairos-agent upgrade with %q in commands, got %v", wantImg, recorded)
		}
	})

	t.Run("os-update rollback fails cleanly when previous_image lacks digest and previous_digest is empty", func(t *testing.T) {
		mu.Lock()
		stateJSON = `{"state_version":1,"base":"kairos","kairos":{"previous_image":"ghcr.io/stigenai/k0s-kairos/base:v4.9.3"}}`
		commands = nil
		mu.Unlock()

		out, err := runCLI(t, "-i", invPath, "-f", t.TempDir(), "os-update", "rollback", "--yes")
		if err == nil || !strings.Contains(err.Error(), "1 host(s) failed") {
			t.Fatalf("expected non-zero failure error, got err=%v\n%s", err, out)
		}
		mu.Lock()
		recorded := slices.Clone(commands)
		mu.Unlock()
		if slices.ContainsFunc(recorded, func(c string) bool { return strings.Contains(c, "kairos-agent upgrade") }) {
			t.Fatalf("must not invoke kairos-agent upgrade without digest: %v", recorded)
		}
	})
}
