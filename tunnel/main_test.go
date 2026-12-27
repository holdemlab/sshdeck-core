package tunnel_test

import (
	"os"
	"testing"

	"github.com/holdemlab/sshdeck-core/internal/testenv"
)

// The package's tests run in a sandbox HOME without an ssh-agent; a write into
// it fails the run.
func TestMain(m *testing.M) { os.Exit(testenv.Main(m)) }
