package cli

import (
	"os"
	"testing"
)

// The tests set the env they need. A config source from the shell would change
// which file the config commands read.
func TestMain(m *testing.M) {
	os.Unsetenv("DEEPLO_CONFIG_REPO_URL") //nolint:errcheck
	os.Exit(m.Run())
}
