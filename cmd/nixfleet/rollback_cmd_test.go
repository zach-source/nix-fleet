package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestRollbackTarget(t *testing.T) {
	// rootCmd() resets the global flags that a run leaves set.
	t.Cleanup(func() { rootCmd() })
	inventory, record := fakeHost(t)
	run := func(args ...string) (string, []string, error) {
		record()
		out, err := runCLI(t, append([]string{"-i", inventory, "-f", t.TempDir(), "rollback"}, args...)...)
		return out, record(), err
	}

	for _, value := range []string{"abc", "12abc", "0", "-1", "", " ", " 3", "3 ", "1.5", "0x10", "1e3", "Previous", "99999999999999999999"} {
		for _, extra := range [][]string{nil, {"--dry-run"}} {
			out, commands, err := run(append([]string{"--to", value}, extra...)...)
			want := fmt.Sprintf("invalid --to %q: use \"previous\" or a whole number above 0", value)
			if err == nil || err.Error() != want {
				t.Errorf("--to %q %q: err %v, want %s", value, extra, err, want)
			}
			// The command prints "Rolling back" before it connects to a host.
			if len(commands) != 0 || strings.Contains(out, "Rolling back") || strings.Contains(out, "Would roll back") {
				t.Errorf("--to %q %q: started, sent %q", value, extra, commands)
			}
		}
	}

	// The check comes before all other work, so a bad inventory does not hide it.
	if _, err := runCLI(t, "-i", t.TempDir()+"/none", "rollback", "--to", "abc"); err == nil || !strings.Contains(err.Error(), "invalid --to") {
		t.Errorf("no inventory: err %v, want invalid --to", err)
	}

	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "--rollback"},
		{[]string{"--to", "previous"}, "--rollback"},
		{[]string{"--to", "1"}, "nixfleet/system-1-link/activate"},
		{[]string{"--to", "3"}, "nixfleet/system-3-link/activate"},
	} {
		_, commands, err := run(tt.args...)
		if err != nil || !slices.ContainsFunc(commands, func(c string) bool { return strings.Contains(c, tt.want) }) {
			t.Errorf("%q: err %v, no %q in %q", tt.args, err, tt.want, commands)
		}
	}
}
