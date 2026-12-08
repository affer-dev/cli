package index

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
)

func extractGo(relPath string, src []byte) FileEntry {
	entry := FileEntry{
		Path:     relPath,
		Language: "go",
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, relPath, src, parser.ParseComments)
	if err != nil && f == nil {
		entry.Role = "Go source (parse incomplete)"
		return entry
	}
	if f.Name != nil {
		entry.Package = f.Name.Name
	}

	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		if p, uerr := strconv.Unquote(imp.Path.Value); uerr == nil && p != "" {
			entry.Imports = append(entry.Imports, p)
		}
	}

	var typeCount, funcCount int
	definedNames := map[string]bool{}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			funcCount++
			name := d.Name.Name
			kind := "func"
			display := name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				recv := formatRecvType(d.Recv.List[0].Type)
				if recv != "" {
					display = recv + "." + name
				}
			}
			if !ast.IsExported(name) && len(entry.Symbols) >= 8 {
				continue
			}
			definedNames[name] = true
			entry.Symbols = append(entry.Symbols, Symbol{
				Name: display,
				Kind: kind,
				Line: fset.Position(d.Pos()).Line,
			})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name == nil {
						continue
					}
					typeCount++
					definedNames[s.Name.Name] = true
					if ast.IsExported(s.Name.Name) || len(entry.Symbols) < 8 {
						entry.Symbols = append(entry.Symbols, Symbol{
							Name: s.Name.Name,
							Kind: "type",
							Line: fset.Position(s.Pos()).Line,
						})
					}
				case *ast.ValueSpec:
					if d.Tok != token.CONST {
						continue
					}
					for _, id := range s.Names {
						if id != nil && ast.IsExported(id.Name) {
							definedNames[id.Name] = true
							entry.Symbols = append(entry.Symbols, Symbol{
								Name: id.Name,
								Kind: "const",
								Line: fset.Position(id.Pos()).Line,
							})
						}
					}
				}
			}
		}
	}

	refSet := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if node.Sel != nil && len(node.Sel.Name) >= 3 && !definedNames[node.Sel.Name] {
				refSet[node.Sel.Name] = true
			}
		case *ast.Ident:
			if len(node.Name) >= 3 && ast.IsExported(node.Name) && !definedNames[node.Name] {
				refSet[node.Name] = true
			}
		}
		return true
	})
	entry.Refs = sortedSetKeys(refSet)

	entry.Role = firstDocLine(f.Doc)
	if entry.Role == "" {
		pkg := entry.Package
		if pkg == "" {
			pkg = "go"
		}
		switch {
		case strings.HasSuffix(relPath, "_test.go"):
			entry.Role = fmt.Sprintf("Go tests for package %s", pkg)
		case typeCount > 0 && funcCount > 0:
			entry.Role = fmt.Sprintf("package %s (%d types, %d funcs)", pkg, typeCount, funcCount)
		case typeCount > 0:
			entry.Role = fmt.Sprintf("package %s types (%d)", pkg, typeCount)
		case funcCount > 0:
			entry.Role = fmt.Sprintf("package %s functions (%d)", pkg, funcCount)
		default:
			entry.Role = fmt.Sprintf("package %s definitions", pkg)
		}
	}
	return entry
}

func formatRecvType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return formatRecvType(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return formatRecvType(t.X)
	case *ast.IndexListExpr:
		return formatRecvType(t.X)
	default:
		return ""
	}
}

func firstDocLine(cg *ast.CommentGroup) string {
	if cg == nil {
		return ""
	}
	txt := strings.TrimSpace(cg.Text())
	if txt == "" {
		return ""
	}
	line, _, _ := strings.Cut(txt, "\n")
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "go:build") || strings.HasPrefix(line, "+build") {
		return ""
	}
	if len(line) > 84 {
		line = strings.TrimSpace(line[:81]) + "..."
	}
	return line
}
