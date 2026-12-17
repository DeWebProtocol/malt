package architecture_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSharedNodeBoundaries(t *testing.T) {
	root := moduleRoot(t)
	for _, directory := range []string{"storage", "node", "gateway"} {
		checkImports(t, filepath.Join(root, directory), []string{"github.com/dewebprotocol/gateway", "github.com/dewebprotocol/malt-client/trust", "github.com/dewebprotocol/malt-client/application", "github.com/dewebprotocol/malt-client/transport", "github.com/dewebprotocol/malt-client/filesystem", "github.com/dewebprotocol/malt-evaluation"})
	}
	checkImports(t, filepath.Join(root, "storage/native"), []string{"net/http", "github.com/dewebprotocol/malt-client/gateway"})
	checkImports(t, filepath.Join(root, "node/profile"), []string{"net/http", "github.com/ipfs/boxo"})
}

func TestNativeProfileConsumesCoreCanonicalContracts(t *testing.T) {
	root := filepath.Join(moduleRoot(t), "node/profile")
	checkRequiredImports(t, root, []string{
		"github.com/dewebprotocol/malt-core/engine",
	})
	checkForbiddenTypes(t, root, []string{
		"SemanticMutationRequest", "SemanticMutationDelta", "SemanticMutationChange",
		"SemanticMutationTarget", "SemanticCommitDescriptor", "SemanticFixedListCommit",
		"MutationReceipt", "CreateStructureRequest", "CreateStructureResult",
		"AuthenticationExecutor", "AuthenticationManager", "AuthenticationBatchManager",
	})
}

func walkModuleGoFiles(root string, visit func(string) error) error {
	root = filepath.Clean(root)
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root {
				info, err := os.Stat(filepath.Join(path, "go.mod"))
				if err == nil && info.Mode().IsRegular() {
					return fs.SkipDir
				}
				if err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		return visit(path)
	})
}

func checkRequiredImports(t *testing.T, root string, required []string) {
	t.Helper()
	found := make(map[string]bool, len(required))
	set := token.NewFileSet()
	err := walkModuleGoFiles(root, func(path string) error {
		file, err := parser.ParseFile(set, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			value, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			found[value] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range required {
		if !found[path] {
			t.Errorf("%s must consume canonical core contract %s", root, path)
		}
	}
}

func checkForbiddenTypes(t *testing.T, root string, forbidden []string) {
	t.Helper()
	names := make(map[string]struct{}, len(forbidden))
	for _, name := range forbidden {
		names[name] = struct{}{}
	}
	set := token.NewFileSet()
	err := walkModuleGoFiles(root, func(path string) error {
		file, err := parser.ParseFile(set, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			spec, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if _, blocked := names[spec.Name.Name]; blocked {
				t.Errorf("%s redefines MALT-owned canonical contract %s", path, spec.Name.Name)
			}
			return false
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
