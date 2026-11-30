package claude

import (
	"os"
	"testing"
)

// TestMain keeps every test away from the user's real sessions and from the
// real claude: a test that forgets a stub then finds nothing, and starts nothing.
func TestMain(m *testing.M) {
	os.Setenv("HOME", "/nonexistent/cav-test-home")
	os.Unsetenv("XDG_CONFIG_HOME")
	os.Setenv("CLAUDE_BIN", "/nonexistent/cav-test-claude")
	os.Exit(m.Run())
}
