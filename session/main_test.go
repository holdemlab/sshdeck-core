package session_test

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holdemlab/sshdeck-core/internal/testenv"
)

const guardEnv = "SSHDECK_CORE_GUARD_HELPER"

func TestMain(m *testing.M) { os.Exit(testenv.Main(m)) }

func TestSandboxedEnvironment(t *testing.T) {
	home := testenv.Home()
	if home == "" || os.Getenv("HOME") != home {
		t.Fatalf("HOME = %q, testenv.Home() = %q", os.Getenv("HOME"), home)
	}
	if u, err := user.Current(); err == nil && u.HomeDir == home {
		t.Fatalf("HOME is the account's home %q", home)
	}
	sandbox := filepath.Dir(home)
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if d := os.Getenv(v); filepath.Dir(d) != sandbox || d == home {
			t.Errorf("%s = %q, want a directory of the sandbox %q", v, d, sandbox)
		}
	}
	for _, v := range []string{"SSH_AUTH_SOCK", "SSH_AGENT_PID"} {
		if val, ok := os.LookupEnv(v); ok {
			t.Errorf("%s is set to %q", v, val)
		}
	}
	if os.Getenv("LC_ALL") != "C" || os.Getenv("LANG") != "C" || os.Getenv("LC_MESSAGES") != "" {
		t.Errorf("locale not pinned: LC_ALL=%q LANG=%q", os.Getenv("LC_ALL"), os.Getenv("LANG"))
	}
}

// TestGuardHelper only does something in the subprocess of TestSandboxGuard.
func TestGuardHelper(t *testing.T) {
	switch os.Getenv(guardEnv) {
	case "dirty":
		if err := os.WriteFile(filepath.Join(testenv.Home(), "leaked-by-a-test"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	case "clean":
	default:
		t.Skip("helper for TestSandboxGuard")
	}
}

// A test binary that writes into the sandbox HOME fails even though its tests
// pass.
func TestSandboxGuard(t *testing.T) {
	t.Parallel()
	for mode, wantFail := range map[string]bool{"clean": false, "dirty": true} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestGuardHelper$", "-test.count=1")
		cmd.Env = append(os.Environ(), guardEnv+"="+mode)
		out, err := cmd.CombinedOutput()
		if !wantFail {
			if err != nil {
				t.Errorf("clean run: %v\n%s", err, out)
			}
			continue
		}
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 1 || !strings.Contains(string(out), "leaked-by-a-test") {
			t.Errorf("dirty run: err = %v, output:\n%s", err, out)
		}
	}
}
