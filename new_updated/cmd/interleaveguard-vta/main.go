package main

import (
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func runVTA(target string) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}

	fset := token.NewFileSet()

	config := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  root,
		Fset: fset,
	}

	pkgs, err := packages.Load(config, ".")
	if err != nil {
		return err
	}

	if len(pkgs) == 0 {
		return fmt.Errorf("no Go packages found in %s", root)
	}

	if packages.PrintErrors(pkgs) > 0 {
		return fmt.Errorf("package loading failed")
	}

	program, _ := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	program.Build()

	chaGraph := cha.CallGraph(program)
	graph := vta.CallGraph(ssautil.AllFunctions(program), chaGraph)

	var edges []string

	for _, node := range graph.Nodes {
		for _, edge := range node.Out {
			if edge.Site == nil || edge.Callee == nil {
				continue
			}

			position := fset.Position(edge.Site.Pos())

			if position.Filename == "" {
				continue
			}

			relative, err := filepath.Rel(root, position.Filename)
			if err != nil || relative == ".." ||
				strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				continue
			}

			caller := edge.Caller.Func.String()
			callee := edge.Callee.Func.String()

			edges = append(edges, fmt.Sprintf(
				"%s:%d | %s -> %s",
				relative,
				position.Line,
				caller,
				callee,
			))
		}
	}

	sort.Strings(edges)

	fmt.Println("VTA Call Graph")
	fmt.Println("==============")

	if len(edges) == 0 {
		fmt.Println("No call edges found.")
		return nil
	}

	for _, edge := range edges {
		fmt.Println(edge)
	}

	fmt.Printf("\nTotal possible call edges: %d\n", len(edges))

	return nil
}

func main() {
	target := "."
	if len(os.Args) > 1 {
		target = os.Args[1]
	}

	if err := runVTA(target); err != nil {
		fmt.Fprintln(os.Stderr, "VTA error:", err)
		os.Exit(1)
	}
}
