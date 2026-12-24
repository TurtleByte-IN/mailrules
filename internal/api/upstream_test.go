package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The daemon answers 502 and 504 nowhere, nor does its API description name them: Cloudflare
// probably replaces the body of both, and the person never reads what failed (statusUpstream).
func TestNoAnswerCloudflareReplaces(t *testing.T) {
	files := 0
	for _, dir := range []string{"../../cmd", "../../ext", "../../internal"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			files++
			set := token.NewFileSet()
			f, err := parser.ParseFile(set, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if n.Sel.Name == "StatusBadGateway" || n.Sel.Name == "StatusGatewayTimeout" {
						t.Errorf("%s: %s; answer statusUpstream instead", set.Position(n.Pos()), n.Sel.Name)
					}
				case *ast.BasicLit:
					if n.Value == "502" || n.Value == "504" {
						t.Errorf("%s: %s; answer statusUpstream instead", set.Position(n.Pos()), n.Value)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 50 {
		t.Errorf("only %d files looked at", files)
	}
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if found := regexp.MustCompile(`'50[24]':.*`).FindAllString(string(spec), -1); found != nil {
		t.Errorf("api/openapi.yaml names %q", found)
	}
}
