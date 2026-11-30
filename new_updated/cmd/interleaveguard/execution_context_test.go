package main

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

func TestExecutionContextsUseInvocationArgumentsForBranches(t *testing.T) {
	const source = `package sample
var claimedA, claimedB int
var claimedC, claimedD int

func worker(role string) {
	if role == "A" {
		claimedA++
	} else {
		claimedB++
	}
}

func conditional(flag bool) {
	if flag {
		claimedC++
	} else {
		claimedD++
	}
}

func main() {
	var unknown bool
	go worker("B")
	worker("A")
	conditional(unknown)
}`

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", source, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}

	info := &types.Info{
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	if _, err := (&types.Config{Importer: importer.Default()}).Check(
		file.Name.Name, fset, []*ast.File{file}, info,
	); err != nil {
		t.Fatal(err)
	}

	globals := getGlobalVariables(file, info)
	program := ProgramModel{}
	var anonymous = make(map[string]*ast.FuncLit)

	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Body == nil {
			continue
		}

		program.Functions = append(program.Functions, FunctionModel{
			Name:       function.Name.Name,
			Parameters: parameterNames(function.Type.Params),
			Events:     extractEvents(function, globals, info, fset, len(program.Functions)*10+1),
		})

		ast.Inspect(function.Body, func(node ast.Node) bool {
			launch, ok := node.(*ast.GoStmt)
			if !ok {
				return true
			}

			target, literal := getGoroutineTarget(launch.Call, function.Name.Name, 1)
			if literal != nil {
				anonymous[target] = literal
			}
			program.GoroutineLaunches = append(program.GoroutineLaunches, GoroutineLaunch{
				Caller:        function.Name.Name,
				Target:        target,
				CallSite:      int(launch.Pos()),
				Arguments:     expressionTexts(fset, launch.Call.Args),
				argumentExprs: append([]ast.Expr(nil), launch.Call.Args...),
			})
			return true
		})
	}

	program.CallGraph = extractCallGraph(file, info, anonymous, fset)
	program.GoroutineExecutions = buildGoroutineExecutions(&program)
	program.ExecutionEvents = buildExecutionEvents(&program)
	if program.PathAnalysisTruncated {
		t.Fatal("small test program should not truncate path alternatives")
	}

	observed := make(map[string]map[string]bool)
	contextResources := make(map[string]map[string]bool)
	for _, occurrence := range program.ExecutionEvents {
		if observed[occurrence.ExecutionID] == nil {
			observed[occurrence.ExecutionID] = make(map[string]bool)
		}
		if contextResources[occurrence.ContextID] == nil {
			contextResources[occurrence.ContextID] = make(map[string]bool)
		}
		for _, function := range program.Functions {
			for _, event := range function.Events {
				if event.ID == occurrence.EventID {
					observed[occurrence.ExecutionID][event.Resource] = true
					contextResources[occurrence.ContextID][event.Resource] = true
				}
			}
		}
	}

	if !observed["main"]["claimedA"] || observed["main"]["claimedB"] {
		t.Fatalf("main invocation should contain only the A branch; got %v", observed["main"])
	}
	if !observed["goroutine1"]["claimedB"] || observed["goroutine1"]["claimedA"] {
		t.Fatalf("goroutine invocation should contain only the B branch; got %v", observed["goroutine1"])
	}

	var synchronousWorkerArguments []string
	var hasConditionalCall bool
	for _, edge := range program.CallGraph {
		if edge.Callee == "worker" {
			synchronousWorkerArguments = edge.Arguments
		}
		if edge.Callee == "conditional" && len(edge.Arguments) == 1 && edge.Arguments[0] == "unknown" {
			hasConditionalCall = true
		}
	}
	if len(program.CallGraph) != 2 || len(synchronousWorkerArguments) != 1 || synchronousWorkerArguments[0] != `"A"` || !hasConditionalCall {
		t.Fatalf("synchronous call arguments were not retained: %+v", program.CallGraph)
	}
	if len(program.GoroutineLaunches) != 1 || program.GoroutineLaunches[0].Arguments[0] != `"B"` {
		t.Fatalf("goroutine launch arguments were not retained: %+v", program.GoroutineLaunches)
	}

	conditionalPaths := 0
	for _, resources := range contextResources {
		if !resources["claimedC"] && !resources["claimedD"] {
			continue
		}
		conditionalPaths++
		if resources["claimedC"] && resources["claimedD"] {
			t.Fatalf("mutually exclusive conditional events share a path context: %v", resources)
		}
	}
	if conditionalPaths != 2 {
		t.Fatalf("expected two feasible paths for an unresolved condition; got %d contexts: %v", conditionalPaths, contextResources)
	}
}

func TestCapturedVariablesAreIncludedAsSharedState(t *testing.T) {
	const source = `package sample
func run(input int) {
	captured := 0
	go func(parameter int) {
		captured += parameter
	}(input)
}`

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", source, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	if _, err := (&types.Config{Importer: importer.Default()}).Check(
		file.Name.Name, fset, []*ast.File{file}, info,
	); err != nil {
		t.Fatal(err)
	}

	shared := getSharedVariables(file, info)
	var captured, parameter *types.Var
	for identifier, object := range info.Uses {
		variable, ok := object.(*types.Var)
		if !ok {
			continue
		}
		switch identifier.Name {
		case "captured":
			captured = variable
		case "parameter":
			parameter = variable
		}
	}
	if captured == nil || !shared[captured] {
		t.Fatal("goroutine-captured local variable was not marked shared")
	}
	if parameter == nil || shared[parameter] {
		t.Fatal("goroutine-local parameter was incorrectly marked shared")
	}
}
