package management

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The proxy sends no model request of its own (AGENTS.md, ADR 0002), and login
// verification sends one. The method stays in the tree so upstream's tests keep
// compiling, and this guard keeps it unreachable: it counts every reference to
// the verify entry points and every write of the verify-after-login flag in the
// module's non-test code, and fails when the counts leave the allowed census.

// verifyGuardAllowed is the allowed census. Key: slash path from the module
// root, enclosing function, symbol. Edit it only with a design change that
// keeps verification refused at both entry points.
var verifyGuardAllowed = map[string]int{
	"internal/api/handlers/management/auth_files_v8.go|VerifyAuthFileV8|VerifyInference":                                 1,
	"internal/api/handlers/management/auth_files_provider_oauth.go|commitAndCompleteBuiltinOAuthSession|VerifyInference": 1,
	"internal/api/handlers/management/auth_files_provider_oauth.go|GetAuthStatus|VerifyInference":                        1,
	"internal/api/handlers/management/auth_files_v8.go|StartOAuthV8|VerifyAfterLogin":                                    1,
}

// scanVerifyCensus parses the non-test .go files under root and counts, with
// multiplicity, selector references to VerifyInference and VerifyAuthFileV8
// (calls, method values, method expressions) and writes of VerifyAfterLogin
// (assignments and composite-literal keys).
func scanVerifyCensus(root string) (map[string]int, error) {
	census := make(map[string]int)
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, errParse := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if errParse != nil {
			return fmt.Errorf("parse %s: %w", path, errParse)
		}
		rel, errRel := filepath.Rel(root, path)
		if errRel != nil {
			return errRel
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			count := func(symbol string) { census[rel+"|"+fn.Name.Name+"|"+symbol]++ }
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.SelectorExpr:
					if node.Sel.Name == "VerifyInference" || node.Sel.Name == "VerifyAuthFileV8" {
						count(node.Sel.Name)
					}
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "VerifyAfterLogin" {
							count("VerifyAfterLogin")
						}
					}
				case *ast.KeyValueExpr:
					if key, ok := node.Key.(*ast.Ident); ok && key.Name == "VerifyAfterLogin" {
						count("VerifyAfterLogin")
					}
				}
				return true
			})
		}
		return nil
	})
	return census, err
}

// diffVerifyCensus lists each key whose count differs from the allowed census.
func diffVerifyCensus(got, allowed map[string]int) []string {
	keys := make(map[string]struct{})
	for k := range got {
		keys[k] = struct{}{}
	}
	for k := range allowed {
		keys[k] = struct{}{}
	}
	var diffs []string
	for k := range keys {
		if got[k] != allowed[k] {
			parts := strings.SplitN(k, "|", 3)
			diffs = append(diffs, fmt.Sprintf("file %s, function %s, symbol %s: found %d, allowed %d", parts[0], parts[1], parts[2], got[k], allowed[k]))
		}
	}
	sort.Strings(diffs)
	return diffs
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

func TestVerifyGuardModuleCensusMatchesAllowed(t *testing.T) {
	got, err := scanVerifyCensus(moduleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if diffs := diffVerifyCensus(got, verifyGuardAllowed); len(diffs) > 0 {
		t.Fatalf("login verification is reachable from a new place. Remove the reference, or edit verifyGuardAllowed in verify_guard_test.go with a design change:\n%s", strings.Join(diffs, "\n"))
	}
}

func TestVerifyGuardCatchesPlantedReferences(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/api/handlers/management/auth_files_v8.go", `package management
func (h *Handler) VerifyAuthFileV8() { h.authManager.VerifyInference() }
func (h *Handler) StartOAuthV8() {
	_ = oauthRecoveryTarget{VerifyAfterLogin: true}
}
`)
	write("internal/api/handlers/management/auth_files_provider_oauth.go", `package management
func (h *Handler) commitAndCompleteBuiltinOAuthSession() { h.authManager.VerifyInference() }
func (h *Handler) GetAuthStatus() { h.authManager.VerifyInference() }
`)

	clean, err := scanVerifyCensus(root)
	if err != nil {
		t.Fatal(err)
	}
	if diffs := diffVerifyCensus(clean, verifyGuardAllowed); len(diffs) != 0 {
		t.Fatalf("allowed sites alone differ from the allowed census: %v", diffs)
	}

	write("internal/api/server_management_v8.go", `package api
func (s *Server) registerManagementV8Routes() { v8.POST("/x", s.mgmt.VerifyAuthFileV8) }
`)
	write("internal/api/handlers/management/auth_files_provider_oauth.go", `package management
func (h *Handler) commitAndCompleteBuiltinOAuthSession() { h.authManager.VerifyInference(); h.authManager.VerifyInference() }
func (h *Handler) GetAuthStatus() { h.authManager.VerifyInference() }
`)
	planted, err := scanVerifyCensus(root)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(diffVerifyCensus(planted, verifyGuardAllowed), "\n")
	for _, want := range []string{
		"file internal/api/server_management_v8.go, function registerManagementV8Routes, symbol VerifyAuthFileV8",
		"file internal/api/handlers/management/auth_files_provider_oauth.go, function commitAndCompleteBuiltinOAuthSession, symbol VerifyInference: found 2, allowed 1",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("planted difference missing %q in:\n%s", want, joined)
		}
	}
}
