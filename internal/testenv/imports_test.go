/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package testenv

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestImports keeps every envtest start behind this package, and this package
// out of the release binary.
func TestImports(t *testing.T) {
	const (
		envtestPackage = "sigs.k8s.io/controller-runtime/pkg/envtest"
		helperPackage  = "github.com/metio/jaas/internal/testenv"
	)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	helperDir := filepath.Join(root, "internal", "testenv")
	starts, uses := 0, 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			// .claude can hold worktrees, which are checkouts of their own.
			if path != root && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			switch {
			case imported == envtestPackage || strings.HasPrefix(imported, envtestPackage+"/"):
				starts++
				if filepath.Dir(path) != helperDir {
					t.Errorf("%s imports %s; start envtest through %s", path, imported, helperPackage)
				}
			case imported == helperPackage:
				uses++
				if !strings.HasSuffix(path, "_test.go") {
					t.Errorf("%s imports %s, which only tests may use", path, imported)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if starts == 0 || uses == 0 {
		t.Errorf("found %d imports of envtest and %d of the helper; the walk missed the sources", starts, uses)
	}
}
