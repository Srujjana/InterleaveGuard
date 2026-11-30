package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// Extract direct calls between functions declared in the analyzed file.
func buildGoroutineExecutions(program *ProgramModel) []GoroutineExecution {
	var executions []GoroutineExecution
	functions := make(map[string]bool)
	called := make(map[string]bool)
	launched := make(map[string]bool)
	for _, function := range program.Functions {
		functions[function.Name] = true
	}
	for _, functionName := range program.FunctionNames {
		functions[functionName] = true
	}
	for _, edge := range program.CallGraph {
		called[edge.Callee] = true
	}
	for _, launch := range program.GoroutineLaunches {
		launched[launch.Target] = true
	}

	// Analyze main when present. For package-style inputs, also analyze
	// top-level entry functions that can be called directly by their users.
	if functions["main"] {
		executions = append(executions, GoroutineExecution{
			ID:                 "main",
			Kind:               "MAIN",
			Entry:              "main",
			ContextID:          "main",
			ReachableFunctions: reachableFunctions("main", program.CallGraph),
		})
	}
	functionNames := append([]string(nil), program.FunctionNames...)
	if len(functionNames) == 0 {
		for _, function := range program.Functions {
			functionNames = append(functionNames, function.Name)
		}
	}
	for _, functionName := range functionNames {
		if functionName == "main" || called[functionName] || launched[functionName] {
			continue
		}
		executions = append(executions, GoroutineExecution{
			ID:                 "entry_" + functionName,
			Kind:               "ENTRY",
			Entry:              functionName,
			ContextID:          "entry_" + functionName,
			ReachableFunctions: reachableFunctions(functionName, program.CallGraph),
		})
		if !functions["main"] {
			// Package APIs can be called concurrently by their users. A second
			// entry instance lets dependency analysis compare those invocations.
			executions = append(executions, GoroutineExecution{
				ID:                 "entry_" + functionName + "_concurrent",
				Kind:               "ENTRY",
				Entry:              functionName,
				ContextID:          "entry_" + functionName + "_concurrent",
				ReachableFunctions: reachableFunctions(functionName, program.CallGraph),
			})
		}
	}
	if len(executions) == 0 && len(program.Functions) > 0 {
		function := program.Functions[0]
		executions = append(executions, GoroutineExecution{
			ID:                 "entry_" + function.Name,
			Kind:               "ENTRY",
			Entry:              function.Name,
			ContextID:          "entry_" + function.Name,
			ReachableFunctions: reachableFunctions(function.Name, program.CallGraph),
		})
	}

	// Represent each explicitly launched goroutine separately.
	for i, launch := range program.GoroutineLaunches {
		instances := 1
		if launch.InLoop {
			// Two instances are enough to expose cross-iteration conflicts.
			instances = 2
		}
		for instance := 0; instance < instances; instance++ {
			id := fmt.Sprintf("goroutine%d", i+1)
			contextID := fmt.Sprintf("goroutine%d@%d", i+1, launch.CallSite)
			if instance > 0 {
				id += fmt.Sprintf("_iteration%d", instance+1)
				contextID += fmt.Sprintf("_iteration%d", instance+1)
			}
			executions = append(executions, GoroutineExecution{
				ID:                 id,
				Kind:               "GOROUTINE",
				Caller:             launch.Caller,
				Entry:              launch.Target,
				Arguments:          launch.Arguments,
				ContextID:          contextID,
				CallSite:           launch.CallSite,
				argumentExprs:      launch.argumentExprs,
				ReachableFunctions: reachableFunctions(launch.Target, program.CallGraph),
			})
		}
	}

	return executions
}
func buildExecutionEvents(program *ProgramModel) []ExecutionEvent {
	var result []ExecutionEvent
	var executionTraces []ExecutionTrace
	truncated := false
	functionByName := make(map[string]FunctionModel)
	edgesByCaller := make(map[string][]CallEdge)
	for _, function := range program.Functions {
		functionByName[function.Name] = function
	}
	for _, edge := range program.CallGraph {
		edgesByCaller[edge.Caller] = append(edgesByCaller[edge.Caller], edge)
	}

	for _, execution := range program.GoroutineExecutions {
		entry, exists := functionByName[execution.Entry]
		if !exists {
			continue
		}
		environment := bindArguments(entry.Parameters, execution.argumentExprs, nil)
		traces := executionTracesForContext(
			execution.ID,
			execution.ContextID,
			execution.Entry,
			environment,
			functionByName,
			edgesByCaller,
			make(map[string]bool),
			0,
			&truncated,
		)
		for traceIndex, events := range traces {
			traceID := fmt.Sprintf("%s#trace%d", execution.ID, traceIndex+1)
			for eventIndex := range events {
				events[eventIndex].TraceID = traceID
				events[eventIndex].Order = eventIndex
			}
			executionTraces = append(executionTraces, ExecutionTrace{
				ID:          traceID,
				ExecutionID: execution.ID,
				Events:      events,
			})
			result = append(result, events...)
		}
	}

	program.ExecutionTraces = executionTraces
	program.PathAnalysisTruncated = truncated
	return result
}
func extractCallGraph(
	file *ast.File,
	info *types.Info,
	anonymousGoroutines map[string]*ast.FuncLit,
	fset *token.FileSet,
) []CallEdge {

	// Map declared functions and methods to their names.
	declaredFunctions := make(map[*types.Func]string)

	for _, declaration := range file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		function, ok := info.Defs[fn.Name].(*types.Func)
		if !ok {
			continue
		}

		declaredFunctions[function] = fn.Name.Name
	}

	var callGraph []CallEdge

	// Find calls made inside a function body.
	inspectCalls := func(caller string, body *ast.BlockStmt) {
		ast.Inspect(body, func(n ast.Node) bool {
			// A go statement starts a different execution context; its target
			// is represented by GoroutineLaunch, not by a synchronous call edge.
			if _, ok := n.(*ast.GoStmt); ok {
				return false
			}

			// Anonymous goroutines are analyzed separately.
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}

			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			var calledFunction *types.Func

			switch expression := call.Fun.(type) {
			case *ast.Ident:
				calledFunction, _ = info.Uses[expression].(*types.Func)

			case *ast.SelectorExpr:
				if selection := info.Selections[expression]; selection != nil {
					calledFunction, _ = selection.Obj().(*types.Func)
				} else {
					calledFunction, _ = info.Uses[expression.Sel].(*types.Func)
				}
			}

			callee, exists := declaredFunctions[calledFunction]
			if !exists {
				return true
			}

			callGraph = append(callGraph, CallEdge{
				Caller:           caller,
				Callee:           callee,
				CallSite:         int(call.Pos()),
				Arguments:        expressionTexts(fset, call.Args),
				argumentExprs:    append([]ast.Expr(nil), call.Args...),
				branchConditions: branchConditionsAt(call.Pos(), body),
			})

			return true
		})
	}

	// Analyze normal functions and methods.
	for _, declaration := range file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		inspectCalls(fn.Name.Name, fn.Body)
	}

	// Analyze anonymous goroutine bodies separately.
	for name, literal := range anonymousGoroutines {
		inspectCalls(name, literal.Body)
	}

	return callGraph
}

// Find all functions reachable from a given starting function.
func reachableFunctions(start string, callGraph []CallEdge) []string {
	// Build an adjacency list from the call graph.
	adjacency := make(map[string][]string)

	for _, edge := range callGraph {
		adjacency[edge.Caller] = append(
			adjacency[edge.Caller],
			edge.Callee,
		)
	}

	visited := make(map[string]bool)
	var reachable []string

	// DFS traversal.
	var visit func(string)

	visit = func(function string) {
		if visited[function] {
			return
		}

		visited[function] = true
		reachable = append(reachable, function)

		for _, callee := range adjacency[function] {
			visit(callee)
		}
	}

	visit(start)

	return reachable
}

// Add a potentially concurrent relationship between two functions.
func addConcurrentPair(
	pairs map[string]map[string]bool,
	first string,
	second string,
) {
	if pairs[first] == nil {
		pairs[first] = make(map[string]bool)
	}

	if pairs[second] == nil {
		pairs[second] = make(map[string]bool)
	}

	pairs[first][second] = true
	pairs[second][first] = true
}

// Build function pairs that may execute concurrently.
func buildConcurrentFunctionPairs(
	program *ProgramModel,
) map[string]map[string]bool {

	pairs := make(map[string]map[string]bool)
	entryCounts := make(map[string]int)
	for _, execution := range program.GoroutineExecutions {
		if execution.Kind == "ENTRY" {
			entryCounts[execution.Entry]++
		}
	}
	for entry, count := range entryCounts {
		if count > 1 {
			addConcurrentPair(pairs, entry, entry)
		}
	}

	// Store the reachable functions for each goroutine launch,
	// grouped by the function that launches them.
	launchesByCaller := make(map[string][][]string)

	for _, launch := range program.GoroutineLaunches {
		reachable := reachableFunctions(
			launch.Target,
			program.CallGraph,
		)

		launchesByCaller[launch.Caller] = append(
			launchesByCaller[launch.Caller],
			reachable,
		)

		// The launching function may continue executing
		// while the new goroutine runs.
		for _, function := range reachable {
			// The launching function may continue while the goroutine runs.
			addConcurrentPair(pairs, launch.Caller, function)

			// The launching function may also call the goroutine target
			// directly, allowing two executions of the target to overlap.
			for _, edge := range program.CallGraph {
				if edge.Caller == launch.Caller &&
					edge.Callee == function {
					addConcurrentPair(pairs, function, function)
					break
				}
			}

			// A goroutine launched inside a loop may have multiple
			// concurrent executions of the same function.
			if launch.InLoop {
				addConcurrentPair(pairs, function, function)
			}
		}
	}

	// Different goroutines launched by the same function
	// may execute concurrently with one another.
	for _, launches := range launchesByCaller {
		for i := 0; i < len(launches); i++ {
			for j := i + 1; j < len(launches); j++ {
				for _, first := range launches[i] {
					for _, second := range launches[j] {
						addConcurrentPair(pairs, first, second)
					}
				}
			}
		}
	}

	return pairs
}
