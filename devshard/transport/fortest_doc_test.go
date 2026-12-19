package transport

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestForTestSymbolsStayOutOfTheDefaultBuild(t *testing.T) {
	ctx := build.Default
	tags := make([]string, 0, len(ctx.BuildTags))
	for _, tag := range ctx.BuildTags {
		if tag != "devshard_test" {
			tags = append(tags, tag)
		}
	}
	ctx.BuildTags = tags

	pkg, err := ctx.ImportDir(".", 0)
	require.NoError(t, err)
	require.NotEmpty(t, pkg.GoFiles)

	fset := token.NewFileSet()
	for _, name := range pkg.GoFiles {
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}
			if strings.Contains(fn.Name.Name, "ForTest") {
				t.Errorf("%s: exported %s is in the default build", name, fn.Name.Name)
			}
		}
	}
}
