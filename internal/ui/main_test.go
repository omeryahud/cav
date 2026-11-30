package ui

import (
	"os"
	"testing"
)

// TestMain keeps every test away from the user's real sessions, the real
// claude and the real tmux server: a test that forgets a stub then finds
// nothing, and starts nothing.
func TestMain(m *testing.M) {
	os.Setenv("HOME", "/nonexistent/cav-test-home")
	os.Unsetenv("XDG_CONFIG_HOME") // cav's own files follow HOME then
	os.Setenv("CLAUDE_BIN", "/nonexistent/cav-test-claude")
	os.Unsetenv("TMUX")
	os.Setenv("TMUX_TMPDIR", "/nonexistent/cav-test-tmux")
	os.Exit(m.Run())
}
