package tui_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Spec section 10.5: components contain no concrete colors; a color set
// directly in component code is a bug. Only theme.go, where the built-in
// themes give the roles their colors, may hold a color.

var hexColorRe = regexp.MustCompile(`#[0-9a-fA-F]{6}\b`)

// colorTypes are the lipgloss colors that take a concrete value.
var colorTypes = []string{"Color", "ANSIColor", "AdaptiveColor", "CompleteColor", "CompleteAdaptiveColor"}

// literalColors returns the lines of the file path that set a literal
// color: a lipgloss color made from a literal, or a "#rrggbb" string.
func literalColors(t *testing.T, path string) []int {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var lines []int
	add := func(n ast.Node) {
		if l := fset.Position(n.Pos()).Line; !slices.Contains(lines, l) {
			lines = append(lines, l)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BasicLit:
			if n.Kind == token.STRING && hexColorRe.MatchString(n.Value) {
				add(n)
			}
		case *ast.CallExpr:
			if isLipglossColor(n.Fun) && len(n.Args) == 1 {
				if _, ok := n.Args[0].(*ast.BasicLit); ok {
					add(n)
				}
			}
		case *ast.CompositeLit:
			if isLipglossColor(n.Type) {
				add(n)
			}
		}
		return true
	})
	slices.Sort(lines)
	return lines
}

// isLipglossColor reports whether e is lipgloss.<a color type>.
func isLipglossColor(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "lipgloss" && slices.Contains(colorTypes, sel.Sel.Name)
}

func TestTheLintFindsALiteralColorInAComponent(t *testing.T) {
	t.Parallel()
	got := literalColors(t, filepath.Join("testdata", "literal_color.go.txt"))
	if want := []int{5, 6, 7, 8, 9}; !slices.Equal(got, want) {
		t.Errorf("lines with a literal color = %v, want %v", got, want)
	}
}

func TestNoComponentUsesALiteralColor(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f == "theme.go" || strings.HasSuffix(f, "_test.go") {
			continue
		}
		if lines := literalColors(t, f); len(lines) > 0 {
			t.Errorf("%s sets a literal color on lines %v: refer to a color role instead (spec section 10.5)", f, lines)
		}
	}
}
