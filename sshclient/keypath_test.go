package sshclient

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/holdemlab/sshdeck-core/internal/testenv"
)

// keyNames lists the candidates of NewKeyPathIn in order.
func keyNames() []string {
	names := []string{"id_ed25519", "sshdeck_ed25519"}
	for i := 2; i <= 99; i++ {
		names = append(names, fmt.Sprintf("sshdeck_ed25519_%d", i))
	}
	return names
}

func TestNewKeyPathInFallbacks(t *testing.T) {
	dir := t.TempDir()
	// every step: the first free candidate, then occupy it
	for _, name := range keyNames() {
		want := filepath.Join(dir, name)
		if got := NewKeyPathIn(dir); got != want {
			t.Fatalf("NewKeyPathIn = %q, want %q", got, want)
		}
		if _, err := os.Stat(want); !os.IsNotExist(err) {
			t.Fatalf("NewKeyPathIn created %s", want)
		}
		if err := os.WriteFile(want, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := NewKeyPathIn(dir), filepath.Join(dir, "sshdeck_ed25519_new"); got != want {
		t.Errorf("all taken: %q, want %q", got, want)
	}
}

func TestNewKeyPathInCreatesNothingAndKeepsTilde(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if got, want := NewKeyPathIn(dir), filepath.Join(dir, "id_ed25519"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory was created (%v)", err)
	}
	if got, want := NewKeyPathIn("~/keys"), filepath.Join("~/keys", "id_ed25519"); got != want {
		t.Errorf("~ must not be expanded: %q, want %q", got, want)
	}
}

func TestNewKeyPathUsesDotSSH(t *testing.T) {
	want := filepath.Join(testenv.Home(), ".ssh", "id_ed25519")
	if got := NewKeyPath(); got != want {
		t.Errorf("NewKeyPath = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Dir(want)); !os.IsNotExist(err) {
		t.Errorf("NewKeyPath created ~/.ssh (%v)", err)
	}
}

// GenerateKey: private 0600, public 0644, never overwrites either half.
func TestGenerateKeyModesAndNoOverwrite(t *testing.T) {
	path := NewKeyPathIn(filepath.Join(t.TempDir(), "keys"))
	if _, err := GenerateKey(path, "pass"); err != nil {
		t.Fatal(err)
	}
	for p, mode := range map[string]os.FileMode{path: 0o600, path + ".pub": 0o644} {
		st, err := os.Stat(p)
		// the umask may only remove bits
		if err != nil || st.Mode().Perm()&^mode != 0 || st.Mode().Perm()&0o600 != 0o600 {
			t.Errorf("%s: %v %v, want %v", p, st, err, mode)
		}
	}
	before, _ := os.ReadFile(path)
	if _, err := GenerateKey(path, ""); err == nil {
		t.Error("overwrote the private key")
	}
	os.Remove(path)
	pub, _ := os.ReadFile(path + ".pub")
	if _, err := GenerateKey(path, ""); err == nil {
		t.Error("overwrote the public key")
	}
	after, _ := os.ReadFile(path + ".pub")
	if len(before) == 0 || string(pub) != string(after) {
		t.Error("key files changed")
	}
}
