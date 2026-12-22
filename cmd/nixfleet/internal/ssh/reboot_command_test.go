package ssh

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runs the real command text with a stub guard and a stub shutdown.
func TestRebootCommandObeysTheControlPlaneGuard(t *testing.T) {
	for _, tc := range []struct {
		name, guard string // guard is the stub's body; empty means not installed
		reboots     bool
	}{
		{"host without a guard", "", true},
		{"lock granted", "exit 0", true},
		{"lock refused", "echo REFUSED; exit 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, body string) string {
				p := filepath.Join(dir, name)
				if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				return p
			}
			write("shutdown", "echo SHUTDOWN \"$@\"")
			guard := filepath.Join(dir, "guard")
			if tc.guard != "" {
				write("guard", tc.guard)
			}
			script := strings.ReplaceAll(RebootCommand(1, "it's time"), ControlPlaneGuard, guard)
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if got := strings.Contains(string(out), "SHUTDOWN -r +1 it's time"); got != tc.reboots {
				t.Errorf("reboot = %v, want %v; output: %s", got, tc.reboots, out)
			}
			if (err == nil) != tc.reboots {
				t.Errorf("exit error = %v, want success = %v", err, tc.reboots)
			}
		})
	}
}
