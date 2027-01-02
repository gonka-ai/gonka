package observability

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoOrphanReasonsAndWheres(t *testing.T) {
	repoRoot := findRepoRootForOrphanScan(t)
	devshardDir := filepath.Join(repoRoot, "devshard")

	declared := collectReasonAndWhereDecls(t, devshardDir)
	if len(declared) == 0 {
		t.Fatalf("no Reason*/Where* declarations found — walk root may be wrong")
	}

	used := collectIdentifierReferences(t, devshardDir, declared)

	var orphans []string
	for name, count := range used {
		if count < 2 {
			orphans = append(orphans, name)
		}
	}
	if len(orphans) > 0 {
		t.Fatalf("unused observability constants (declare or remove): %v", orphans)
	}
}

func findRepoRootForOrphanScan(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "devshard")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("could not locate devshard module root")
	return ""
}

func collectReasonAndWhereDecls(t *testing.T, root string) map[string]struct{} {
	t.Helper()
	out := make(map[string]struct{})
	fset := token.NewFileSet()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return nil
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || vs.Type == nil {
					continue
				}
				typeName, _ := vs.Type.(*ast.Ident)
				if typeName == nil {
					continue
				}
				if typeName.Name != "Reason" && typeName.Name != "Where" {
					continue
				}
				for _, name := range vs.Names {
					if !strings.HasPrefix(name.Name, "Reason") && !strings.HasPrefix(name.Name, "Where") {
						continue
					}
					out[name.Name] = struct{}{}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return out
}

func collectIdentifierReferences(t *testing.T, root string, names map[string]struct{}) map[string]int {
	t.Helper()
	counts := make(map[string]int, len(names))
	for n := range names {
		counts[n] = 0
	}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		if strings.Contains(path, "/vendor/") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		text := string(data)
		for name := range names {
			counts[name] += countWordOccurrences(text, name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return counts
}

func countWordOccurrences(text, word string) int {
	var n int
	for i := 0; ; {
		j := strings.Index(text[i:], word)
		if j < 0 {
			break
		}
		start := i + j
		end := start + len(word)
		leftOK := start == 0 || !isIdentByte(text[start-1])
		rightOK := end == len(text) || !isIdentByte(text[end])
		if leftOK && rightOK {
			n++
		}
		i = end
	}
	return n
}

func isIdentByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}
