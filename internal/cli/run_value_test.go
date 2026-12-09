package cli

import (
	"slices"
	"testing"
)

func TestTakeRunValueStopsAtTheCommand(t *testing.T) {
	for _, tc := range []struct {
		args, rest []string
		value      string
	}{
		{[]string{"--claude-account", "auto", "--workdir", "/w", "--tty", "zsh", "-i"}, []string{"--workdir", "/w", "--tty", "zsh", "-i"}, "auto"},
		{[]string{"--tty", "--claude-account=abc", "--", "node", "--claude-account", "x"}, []string{"--tty", "--", "node", "--claude-account", "x"}, "abc"},
		{[]string{"ls", "--claude-account", "auto"}, []string{"ls", "--claude-account", "auto"}, ""},
	} {
		value, rest, err := TakeRunValue(tc.args, "--claude-account")
		if err != nil || value != tc.value || !slices.Equal(rest, tc.rest) {
			t.Fatalf("%q: %q %q %v", tc.args, value, rest, err)
		}
	}
	for _, bad := range [][]string{{"--claude-account"}, {"--claude-account="}, {"--claude-account", "a", "--claude-account", "b", "ls"}} {
		if _, _, err := TakeRunValue(bad, "--claude-account"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
