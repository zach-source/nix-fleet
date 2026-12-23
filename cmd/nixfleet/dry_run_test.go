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
}
