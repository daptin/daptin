package media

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

func TestMediaUsesResourcesAndGatewayWithoutAnotherQueue(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, "../resource/media.go", "../resource/media_schema.go")
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imported := range file.Imports {
			path, err := strconv.Unquote(imported.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if path == "github.com/daptin/daptin/server/statementbuilder" || strings.Contains(path, "llmgateway/provider") || (path == "os/exec" && name != "audio.go") {
				t.Errorf("%s bypasses resource/gateway/extraction authorities", name)
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch selector.Sel.Name {
			case "Exec", "ExecContext", "NamedExec", "Query", "Queryx", "QueryRowx", "Preparex", "PermissionInstance":
				t.Errorf("%s bypasses persistence or permission authority", name)
			}
			if receiver, ok := selector.X.(*ast.Ident); ok && receiver.Name == "http" {
				switch selector.Sel.Name {
				case "Client", "DefaultClient", "NewRequest", "NewRequestWithContext", "Post", "Get":
					t.Errorf("%s calls an upstream outside the gateway", name)
				}
			}
			return true
		})
	}
	definition, err := os.ReadFile("../resource/media_schema.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(definition), "SystemExchanges = append") || !strings.Contains(string(definition), `Method: "SWITCH_USER"`) {
		t.Fatal("media processing must use durable exchanges and the explicit admitted owner")
	}
}
