package main

import (
	"fmt"
	"go/ast"
	"go/types"
)

// Extract direct calls between functions declared in the analyzed file.
func buildGoroutineExecutions(program *ProgramModel) []GoroutineExecution {
	var executions []GoroutineExecution

	// Represent the main goroutine.
	executions = append(executions, GoroutineExecution{
		ID:                 "main",
		Kind:               "MAIN",
		Entry:              "main",
		ReachableFunctions: reachableFunctions("main", program.CallGraph),
	})

	// Represent each explicitly launched goroutine separately.
	for i, launch := range program.GoroutineLaunches {
		executions = append(executions, GoroutineExecution{
			ID:                 fmt.Sprintf("goroutine%d", i+1),
			Kind:               "GOROUTINE",
			Caller:             launch.Caller,
			Entry:              launch.Target,
			ReachableFunctions: reachableFunctions(launch.Target, program.CallGraph),
		})
	}

	return executions
}
func buildExecutionEvents(program *ProgramModel) []ExecutionEvent {
	var result []ExecutionEvent

	for _, execution := range program.GoroutineExecutions {
		for _, functionName := range execution.ReachableFunctions {
			for _, function := range program.Functions {
				if function.Name != functionName {
					continue
				}

				for _, event := range function.Events {
					result = append(result, ExecutionEvent{
						ExecutionID: execution.ID,
						Function:    function.Name,
						EventID:     event.ID,
					})
				}
			}
		}
	}

	return result
}
func extractCallGraph(
	file *ast.File,
	info *types.Info,
	anonymousGoroutines map[string]*ast.FuncLit,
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
				Caller: caller,
				Callee: callee,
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
