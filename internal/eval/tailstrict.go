/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package eval

import (
	"github.com/google/go-jsonnet"
	"github.com/google/go-jsonnet/ast"
	"github.com/google/go-jsonnet/toolutils"
)

// go-jsonnet trims its Jsonnet call stack on a tailstrict call, so the call
// never counts toward MaxStack, yet the interpreter still recurses in Go on
// every iteration. A flat tailstrict loop of about a million iterations
// exhausts the goroutine stack limit, a fatal error that no recover catches,
// and the whole process exits. Clearing the flag makes every such call an
// ordinary counted frame, so MaxStack fails the render long before the Go
// stack runs out.
//
// The flag also makes the call force its arguments before entering the
// function. Without it the arguments stay lazy, which changes a result only
// for an argument that errors or never terminates and is never used: that
// call now succeeds. The flag is cleared on caller source only; go-jsonnet's
// own standard library keeps it.

// boundTailCalls clears TailStrict on every call in node and, through vm's
// import cache, in every file node imports transitively. go-jsonnet evaluates
// the cached ASTs ImportAST returns, so the cleared flags are the ones the
// evaluation sees. foundAt is the entry's own import key, "" for a snippet
// that was never imported.
//
// Import errors are left for the evaluation to report: an import on a branch
// the evaluation never takes must not fail the render. importstr and
// importbin read data, not code, and are not walked.
func boundTailCalls(vm *jsonnet.VM, node ast.Node, foundAt string) {
	seen := map[string]bool{}
	if foundAt != "" {
		seen[foundAt] = true
	}
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		switch n := n.(type) {
		case *ast.Apply:
			n.TailStrict = false
		case *ast.Import:
			imported, at, err := vm.ImportAST(n.Loc().FileName, n.File.Value)
			if err == nil && !seen[at] {
				seen[at] = true
				walk(imported)
			}
		}
		for _, child := range toolutils.Children(n) {
			walk(child)
		}
	}
	walk(node)
}

// snippetToAST parses source the way vm.EvaluateAnonymousSnippet does: name
// labels diagnostics, while every node's import-from path stays empty. That
// empty path is what std.thisFile reports and what the importer receives as
// importedFrom for the snippet's own imports. jsonnet.SnippetToAST uses name
// for both, so the path is reset after parsing.
func snippetToAST(name, source string) (ast.Node, error) {
	node, err := jsonnet.SnippetToAST(name, source)
	if err != nil {
		return nil, err
	}
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		n.Loc().FileName = ""
		for _, child := range toolutils.Children(n) {
			walk(child)
		}
	}
	walk(node)
	return node, nil
}

// boundedCode parses Jsonnet source bound as an ext or tla code variable into
// an AST with bounded tail calls. go-jsonnet labels the variable's
// diagnostics "<kind:name>". ok is false when the source does not parse: the
// caller then binds it as source, and go-jsonnet reports the parse error
// when, and only if, the evaluation reads the variable.
func boundedCode(vm *jsonnet.VM, kind, name, source string) (node ast.Node, ok bool) {
	node, err := snippetToAST("<"+kind+":"+name+">", source)
	if err != nil {
		return nil, false
	}
	boundTailCalls(vm, node, "")
	return node, true
}
