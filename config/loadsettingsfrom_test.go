package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// customDefaults differs from DefaultSettings in every field checked below.
func customDefaults(dir string) Settings {
	s := DefaultSettings()
	s.Language = "en"
	s.Term = "vt100"
	s.KnownHosts = filepath.Join(dir, "known_hosts")
	s.UseAgent = false
	s.Identities = []string{filepath.Join(dir, "id_a"), filepath.Join(dir, "id_b")}
	s.ConnectTimeout = Duration(7 * time.Second)
	s.Keepalive = Duration(11 * time.Second)
	s.RememberPasswords = false
	s.LocalShell = false
	return s
}

func TestLoadSettingsFromMissingWithoutCreate(t *testing.T) {
	dir := t.TempDir()
	def := customDefaults(dir)
	path := filepath.Join(dir, "sub", "config.yaml")
	got, err := LoadSettingsFrom(path, false, def)
	if err != nil || !reflect.DeepEqual(got, def) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, def)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Errorf("create=false created %s (%v)", filepath.Dir(path), err)
	}
}

func TestLoadSettingsFromCreatesTemplate(t *testing.T) {
	dir := t.TempDir()
	def := customDefaults(dir)
	path := filepath.Join(dir, "sub", "config.yaml")
	got, err := LoadSettingsFrom(path, true, def)
	if err != nil || !reflect.DeepEqual(got, def) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, def)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != def.Render() {
		t.Fatalf("template differs from defaults.Render() (%v):\n%s", err, data)
	}
	for p, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: mode %v, %v; want %v", p, st.Mode().Perm(), err, mode)
		}
	}
	// the written file reads back as the same settings
	again, err := LoadSettingsFrom(path, false, def)
	if err != nil || !reflect.DeepEqual(again, def) {
		t.Errorf("round trip: %+v, %v", again, err)
	}
}

// Saved settings come back over custom defaults.
func TestLoadSettingsFromRoundTrip(t *testing.T) {
	dir := t.TempDir()
	def := customDefaults(dir)
	want := customDefaults(dir)
	want.Term = "screen"
	want.UseAgent = true
	want.Identities = []string{filepath.Join(dir, "other")}
	want.Keepalive = 0
	path := filepath.Join(dir, "config.yaml")
	if err := SaveSettings(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSettingsFrom(path, false, def)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v\nwant %+v", got, err, want)
	}
}

func TestLoadSettingsFromFileOverridesAbsentKeeps(t *testing.T) {
	dir := t.TempDir()
	def := customDefaults(dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("term: screen\nuse_agent: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSettingsFrom(path, true, def)
	if err != nil {
		t.Fatal(err)
	}
	want := def
	want.Term, want.UseAgent = "screen", true
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if data, _ := os.ReadFile(path); string(data) != "term: screen\nuse_agent: true\n" {
		t.Errorf("an existing file was rewritten:\n%s", data)
	}
}

func TestLoadSettingsFromInvalidFile(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct{ body, prefix string }{
		"syntax":     {"term: [", "parse "},
		"validation": {"prefix: x\n", ""},
	} {
		path := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadSettingsFrom(path, false, customDefaults(dir))
		if err == nil || !strings.HasPrefix(err.Error(), c.prefix+path+": ") {
			t.Errorf("%s: err = %v, want prefix %q", name, err, c.prefix+path+": ")
		}
	}
}

func TestLoadSettingsIsLoadSettingsFromDefaults(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"missing": "", "partial": "term: screen\n", "bad": "prefix: x\n"} {
		path := filepath.Join(dir, name+".yaml")
		if body != "" {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		a, errA := LoadSettings(path, false)
		b, errB := LoadSettingsFrom(path, false, DefaultSettings())
		if !reflect.DeepEqual(a, b) || (errA == nil) != (errB == nil) {
			t.Errorf("%s: LoadSettings = %+v, %v; LoadSettingsFrom = %+v, %v", name, a, errA, b, errB)
		}
	}
}

// Identities of the result must not share memory with the argument.
func TestLoadSettingsFromDoesNotAliasIdentities(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	for _, body := range []string{"term: screen\n", "identities: [x]\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		def := customDefaults(dir)
		orig := append([]string(nil), def.Identities...)
		got, err := LoadSettingsFrom(path, false, def)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(def.Identities, orig) {
			t.Fatalf("%q: the argument was modified: %q", body, def.Identities)
		}
		for i := range got.Identities {
			got.Identities[i] = "changed"
		}
		if !reflect.DeepEqual(def.Identities, orig) {
			t.Errorf("%q: result aliases the argument: %q", body, def.Identities)
		}
	}
}
