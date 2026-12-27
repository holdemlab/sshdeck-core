// Package repocheck_test holds static checks of the repository: provenance of
// the moved files, go.mod and import rules.
package repocheck_test

import (
	"os"
	"testing"

	"github.com/holdemlab/sshdeck-core/internal/testenv"
)

func TestMain(m *testing.M) { os.Exit(testenv.Main(m)) }
