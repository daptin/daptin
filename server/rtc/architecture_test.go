package rtc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRTCTransportUsesResourceAuthorityAndOnePionAPI(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	constructors := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".go" || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imported := range file.Imports {
			path, err := strconv.Unquote(imported.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if path == "database/sql" && entry.Name() != "config.go" || path == "github.com/daptin/daptin/server/statementbuilder" || path == "github.com/doug-martin/goqu/v9" {
				t.Errorf("%s bypasses resource persistence", entry.Name())
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch selector.Sel.Name {
			case "Getenv", "LookupEnv":
				t.Errorf("%s bypasses backend RTC configuration", entry.Name())
			case "Exec", "ExecContext", "NamedExec", "Query", "Queryx", "QueryRowx", "Preparex":
				t.Errorf("%s issues SQL", entry.Name())
			}
			if selector.Sel.Name == "NewAPI" {
				constructors++
				if entry.Name() != "service.go" {
					t.Errorf("%s constructs Pion outside service", entry.Name())
				}
			}
			return true
		})
	}
	if constructors != 1 {
		t.Fatalf("Pion API constructors=%d, want one", constructors)
	}
}
