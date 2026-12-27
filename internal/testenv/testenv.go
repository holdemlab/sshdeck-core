// Package testenv isolates a test binary from the user's environment. It is
// imported by tests only.
package testenv

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

var home string

// Home returns the sandbox HOME while Main is running, else "".
func Home() string { return home }

// Main runs m isolated from the user's environment and returns the exit code.
// Use: func TestMain(m *testing.M) { os.Exit(testenv.Main(m)) }
//
// HOME and the XDG directories point into a temporary sandbox, there is no
// ssh-agent and the locale is C. A file left in the sandbox fails the run.
func Main(m *testing.M) int {
	sandbox, err := os.MkdirTemp("", "sshdeck-core-env-*")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(sandbox)

	dirs := map[string]string{"HOME": "home", "XDG_CONFIG_HOME": "xdg-config", "XDG_STATE_HOME": "xdg-state"}
	allowed := map[string]bool{sandbox: true}
	for name, dir := range dirs {
		path := filepath.Join(sandbox, dir)
		if err := os.Mkdir(path, 0o700); err != nil {
			return fail(err)
		}
		if err := os.Setenv(name, path); err != nil {
			return fail(err)
		}
		allowed[path] = true
	}
	for _, name := range []string{"SSH_AUTH_SOCK", "SSH_AGENT_PID"} {
		if err := os.Unsetenv(name); err != nil {
			return fail(err)
		}
	}
	for name, value := range map[string]string{"LC_ALL": "C", "LC_MESSAGES": "", "LANG": "C"} {
		if err := os.Setenv(name, value); err != nil {
			return fail(err)
		}
	}

	home = filepath.Join(sandbox, "home")
	defer func() { home = "" }()
	code := m.Run()

	err = filepath.WalkDir(sandbox, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !allowed[path] || !d.IsDir() {
			fmt.Fprintf(os.Stderr, "testenv: a test wrote into the sandbox: %s\n", path)
			code = 1
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	return code
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "testenv:", err)
	return 1
}
