// Command testselect finds affected Go tests for the twenty race runs (7.7).
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	base := os.Args[1]
	packages := map[string]map[string]bool{}
	for _, name := range os.Args[2:] {
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		name = filepath.Clean(name)
		if _, err := os.Stat(name); os.IsNotExist(err) {
			continue
		}
		dir := filepath.Dir(name)
		if packages[dir] == nil {
			packages[dir] = map[string]bool{}
		}
		packages[dir][name] = true
	}
	for dir, files := range packages {
		names := selectTests(base, dir, files)
		if len(names) == 0 {
			names = []string{"Test.*"}
		}
		for _, name := range names {
			fmt.Println("./"+dir, name)
		}
	}
}

// Use identifiers as a conservative call graph. Equal names share all users.
func selectTests(base, dir string, files map[string]bool) []string {
	paths, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil
	}
	affected := map[string]bool{}
	users := map[string][]string{}
	tests := map[string]bool{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, data, parser.SkipObjectResolution)
		if err != nil {
			return nil
		}
		old := map[string]string{}
		if files[path] {
			for _, imp := range file.Imports {
				if imp.Name != nil && (imp.Name.Name == "." || imp.Name.Name == "_") {
					return nil
				}
			}
			prior, err := exec.Command("git", "show", base+":"+filepath.ToSlash(path)).Output()
			if err == nil {
				prev, err := parser.ParseFile(fset, path, prior, parser.SkipObjectResolution)
				if err != nil || prev.Name.Name != file.Name.Name {
					return nil
				}
				for _, d := range prev.Decls {
					for _, n := range namesOf(d) {
						old[n] = source(fset, prior, d)
					}
				}
			}
		}
		for _, d := range file.Decls {
			names := namesOf(d)
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Name.Name != "TestMain" {
				tests[fn.Name.Name] = true
			}
			for _, name := range names {
				if files[path] && old[name] != source(fset, data, d) {
					if name == "init" || name == "TestMain" || name == "_" {
						return nil
					}
					affected[name] = true
				}
				delete(old, name)
			}
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv != nil {
				// Interface dispatch can hide the method name. Include all users of the receiver.
				recv := fn.Recv.List[0].Type
				if ptr, ok := recv.(*ast.StarExpr); ok {
					recv = ptr.X
				}
				id, ok := recv.(*ast.Ident)
				if !ok {
					return nil
				}
				users[names[0]] = append(users[names[0]], id.Name)
			}
			ast.Inspect(d, func(node ast.Node) bool {
				if id, ok := node.(*ast.Ident); ok {
					users[id.Name] = append(users[id.Name], names...)
				}
				return true
			})
		}
		if len(old) > 0 {
			return nil
		}
	}
	var queue []string
	for n := range affected {
		queue = append(queue, n)
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, user := range users[n] {
			if !affected[user] {
				affected[user] = true
				queue = append(queue, user)
			}
		}
	}
	if affected["TestMain"] || affected["init"] {
		return nil
	}
	var result []string
	for name := range tests {
		if affected[name] {
			result = append(result, name)
		}
	}
	return result
}

func source(set *token.FileSet, data []byte, d ast.Decl) string {
	return string(data[set.PositionFor(d.Pos(), false).Offset:set.PositionFor(d.End(), false).Offset])
}

func namesOf(d ast.Decl) []string {
	var names []string
	switch decl := d.(type) {
	case *ast.FuncDecl:
		if decl.Recv != nil {
			recv := decl.Recv.List[0].Type
			if ptr, ok := recv.(*ast.StarExpr); ok {
				recv = ptr.X
			}
			if id, ok := recv.(*ast.Ident); ok {
				return []string{id.Name + "." + decl.Name.Name}
			}
		}
		return []string{decl.Name.Name}
	case *ast.GenDecl:
		for _, spec := range decl.Specs {
			switch v := spec.(type) {
			case *ast.ValueSpec:
				for _, id := range v.Names {
					names = append(names, id.Name)
				}
			case *ast.TypeSpec:
				names = append(names, v.Name.Name)
			}
		}
	}
	return names
}
