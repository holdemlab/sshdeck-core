package repocheck_test

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	root   = "../.."
	module = "github.com/holdemlab/sshdeck-core"
	// split so that this file does not contain the old module path
	oldModule = "github.com/holdemlab/" + "sshdeck/"
)

func read(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The moved files are upstream 9c48b58 with only the import path rewritten.
func TestProvenance(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(string(read(t, "testdata/provenance/verbatim.sha256"))), "\n")
	if len(lines) != 26 {
		t.Fatalf("manifest has %d entries, want 26", len(lines))
	}
	for _, line := range lines {
		want, path, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("bad manifest line %q", line)
		}
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s differs from upstream", path)
		}
	}
}

// The versions are not pinned here: dependency updates change them.
func TestGoMod(t *testing.T) {
	var direct []string
	var goDirective, moduleLine string
	block := ""
	for _, line := range strings.Split(string(read(t, "go.mod")), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "//") {
			continue
		}
		verb := f[0]
		if block != "" {
			if verb == ")" {
				block = ""
				continue
			}
			verb, f = block, append([]string{block}, f...)
		} else if len(f) == 2 && f[1] == "(" {
			block = verb
			continue
		}
		switch verb {
		case "module":
			moduleLine = f[1]
		case "go":
			goDirective = f[1]
		case "require":
			if !strings.Contains(line, "// indirect") {
				direct = append(direct, f[1])
			}
		default:
			t.Errorf("unexpected go.mod directive %q", line)
		}
	}
	slices.Sort(direct)
	want := []string{"github.com/creack/pty", "golang.org/x/crypto", "gopkg.in/yaml.v3"}
	if moduleLine != module || goDirective != "1.26.0" || !slices.Equal(direct, want) {
		t.Errorf("module %q, go %q, direct requirements %q", moduleLine, goDirective, direct)
	}
	for _, f := range []string{"go.work", "vendor"} {
		if _, err := os.Stat(filepath.Join(root, f)); err == nil {
			t.Errorf("%s must not exist", f)
		}
	}
}

// goFiles parses every Go file of the module; keys are slash paths.
func goFiles(t *testing.T, fset *token.FileSet) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func imports(f *ast.File) map[string]string {
	out := map[string]string{} // import path → local name
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		name := p[strings.LastIndex(p, "/")+1:]
		if im.Name != nil {
			name = im.Name.Name
		}
		out[p] = name
	}
	return out
}

// No UI dependency, nothing of the old module.
func TestImportDenyList(t *testing.T) {
	for path, f := range goFiles(t, token.NewFileSet()) {
		for p := range imports(f) {
			for _, deny := range []string{"github.com/wailsapp/", "charm.land/", "github.com/charmbracelet/", oldModule} {
				if strings.HasPrefix(p, deny) {
					t.Errorf("%s imports %s", path, p)
				}
			}
		}
		if strings.Contains(string(read(t, path)), oldModule) {
			t.Errorf("%s mentions %s", path, oldModule)
		}
	}
	if strings.Contains(string(read(t, "go.mod")), oldModule) {
		t.Error("go.mod mentions the old module")
	}
}

func TestTestCodeStaysInTests(t *testing.T) {
	for path, f := range goFiles(t, token.NewFileSet()) {
		if strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "sshtest/") || strings.HasPrefix(path, "internal/testenv/") {
			continue
		}
		for p := range imports(f) {
			if p == "testing" || p == module+"/sshtest" || p == module+"/internal/testenv" {
				t.Errorf("%s imports %s", path, p)
			}
		}
	}
}

// What the session package may import, call and say.
func TestSessionPackageRules(t *testing.T) {
	forbidden := map[string][]string{
		module + "/i18n":      {"Set"},
		module + "/config":    {"Dir", "DefaultPath", "SettingsPath", "StatePath", "ExpandHome"},
		module + "/sshclient": {"NewKeyPath"},
		"os":                  {"UserHomeDir", "UserConfigDir"},
	}
	allowed := []string{"golang.org/x/crypto/ssh", module + "/config", module + "/i18n",
		module + "/sshclient", module + "/tunnel", module + "/localshell"}
	messages := []string{"remote exited with status %d", "connection lost", "the shell exited with status %d", "local: %s"}

	fset := token.NewFileSet()
	checked := 0
	for path, f := range goFiles(t, fset) {
		if !strings.HasPrefix(path, "session/") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		checked++
		imps := imports(f)
		byName := map[string]string{}
		for p, name := range imps {
			byName[name] = p
			first, _, _ := strings.Cut(p, "/")
			if strings.Contains(first, ".") && !slices.Contains(allowed, p) {
				t.Errorf("%s imports %s", path, p)
			}
			if name == "." {
				t.Errorf("%s: dot import of %s", path, p)
			}
		}
		translated := map[*ast.SelectorExpr]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				x, ok := sel.X.(*ast.Ident)
				if !ok || byName[x.Name] != module+"/i18n" || sel.Sel.Name != "T" {
					return true
				}
				translated[sel] = true
				msg := ""
				if lit, ok := n.Args[0].(*ast.BasicLit); ok {
					msg, _ = strconv.Unquote(lit.Value)
				}
				if !slices.Contains(messages, msg) {
					t.Errorf("%s: i18n.T message is not one of the four allowed", fset.Position(n.Pos()))
				}
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok {
					if slices.Contains(forbidden[byName[x.Name]], n.Sel.Name) {
						t.Errorf("%s: %s.%s is forbidden", fset.Position(n.Pos()), x.Name, n.Sel.Name)
					}
					// T passed around as a value would escape the message check
					if byName[x.Name] == module+"/i18n" && n.Sel.Name == "T" && !translated[n] {
						t.Errorf("%s: i18n.T used other than as a call", fset.Position(n.Pos()))
					}
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					if s, err := strconv.Unquote(n.Value); err == nil && strings.HasPrefix(s, "~") {
						t.Errorf("%s: path literal %q", fset.Position(n.Pos()), s)
					}
				}
			}
			return true
		})
	}
	if checked == 0 {
		t.Error("no Go files in session/")
	}
}

func TestRepositoryFiles(t *testing.T) {
	for file, wants := range map[string][]string{
		"README.md":  {"scripts/test.sh"},
		".gitignore": {"/.test-logs/"},
		"LICENSE":    {"MIT"},
	} {
		data := string(read(t, file))
		for _, w := range wants {
			if !strings.Contains(data, w) {
				t.Errorf("%s does not mention %q", file, w)
			}
		}
	}
}
