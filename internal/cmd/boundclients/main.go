// Command boundclients runs after protoc-gen-connect-go. Connect supports
// conditional options on handlers only. Route each generated client
// constructor through the same procedure table at generation time.
package main

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sudosylabs/execenv/internal/rpclimits"
)

func main() {
	if err := filepath.WalkDir("internal/gen", bound); err != nil {
		log.Fatal(err)
	}
}

func bound(path string, entry fs.DirEntry, err error) error {
	if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".connect.go") {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, raw, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	count := 0
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			value := spec.(*ast.ValueSpec)
			if len(value.Names) != 1 || !strings.HasSuffix(value.Names[0].Name, "Procedure") || len(value.Values) != 1 {
				continue
			}
			literal, ok := value.Values[0].(*ast.BasicLit)
			if !ok {
				return fmt.Errorf("unrecognized procedure in %s", path)
			}
			proc, err := strconv.Unquote(literal.Value)
			if err != nil {
				return err
			}
			if !rpclimits.Defined(proc) {
				return fmt.Errorf("%s: missing RPC envelope for %s", path, proc)
			}
			count++
		}
	}
	source := string(raw)
	const ctor = "connect.NewClient["
	if count == 0 || count != strings.Count(source, ctor) || strings.Count(source, ctor) != strings.Count(source, "connect.WithClientOptions(opts...)") {
		return fmt.Errorf("unrecognized Connect client constructors in %s", path)
	}
	source = strings.ReplaceAll(source, ctor, "rpclimits.NewClient[")
	source = strings.Replace(source, "import (", "import (\n\trpclimits \"github.com/sudosylabs/execenv/internal/rpclimits\"", 1)
	formatted, err := format.Source([]byte(source))
	if err != nil {
		return err
	}
	return os.WriteFile(path, formatted, 0644)
}
