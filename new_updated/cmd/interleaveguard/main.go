package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/cfg"
)

// Represents one concurrency-related operation.
type Event struct {
	ID               int         `json:"id"`
	Function         string      `json:"function"`
	Kind             string      `json:"kind"`
	Resource         string      `json:"resource,omitempty"`
	SyncDelta        int         `json:"sync_delta,omitempty"`
	SyncDeltaKnown   bool        `json:"sync_delta_known,omitempty"`
	ProtectedBy      string      `json:"protected_by,omitempty"`
	Line             int         `json:"line"`
	BranchPath       map[int]int `json:"branch_path,omitempty"`
	branchConditions []branchCondition
	pos              token.Pos
}

// Represents a region protected by a synchronization lock.
type CriticalSection struct {
	Lock      string   `json:"lock"`
	StartLine int      `json:"start_line"`
	EndLine   int      `json:"end_line"`
	Resources []string `json:"resources"`

	startPos token.Pos
	endPos   token.Pos
}

// Represents all events found inside a function.
type FunctionModel struct {
	Name             string            `json:"name"`
	Parameters       []string          `json:"parameters,omitempty"`
	Events           []Event           `json:"events"`
	CriticalSections []CriticalSection `json:"critical_sections"`
	CFG              *cfg.CFG          `json:"-"`
}

// Represents a dependency between two operations.
type Dependency struct {
	FromExecutionID string `json:"from_execution_id,omitempty"`
	FromContextID   string `json:"from_context_id,omitempty"`
	FromTraceID     string `json:"from_trace_id,omitempty"`
	FromEventID     int    `json:"from_event_id"`
	ToExecutionID   string `json:"to_execution_id,omitempty"`
	ToContextID     string `json:"to_context_id,omitempty"`
	ToTraceID       string `json:"to_trace_id,omitempty"`
	ToEventID       int    `json:"to_event_id"`
	Kind            string `json:"kind"`
	Resource        string `json:"resource,omitempty"`
}

// Represents a goroutine launch relationship.
// Represents a goroutine launch relationship.
type GoroutineLaunch struct {
	Caller           string   `json:"caller"`
	Target           string   `json:"target"`
	InLoop           bool     `json:"in_loop"`
	CallSite         int      `json:"call_site"`
	Arguments        []string `json:"arguments,omitempty"`
	argumentExprs    []ast.Expr
	branchConditions []branchCondition
}

// Represents a direct function-call relationship.
type CallEdge struct {
	Caller           string   `json:"caller"`
	Callee           string   `json:"callee"`
	CallSite         int      `json:"call_site"`
	Arguments        []string `json:"arguments,omitempty"`
	argumentExprs    []ast.Expr
	branchConditions []branchCondition
}

type GoroutineExecution struct {
	ID                 string   `json:"id"`
	Kind               string   `json:"kind"`
	Caller             string   `json:"caller"`
	Entry              string   `json:"entry"`
	Arguments          []string `json:"arguments,omitempty"`
	ContextID          string   `json:"context_id"`
	CallSite           int      `json:"call_site,omitempty"`
	argumentExprs      []ast.Expr
	ReachableFunctions []string `json:"reachable_functions"`
}
type ExecutionEvent struct {
	ExecutionID string      `json:"execution_id"`
	ContextID   string      `json:"context_id"`
	TraceID     string      `json:"trace_id"`
	Order       int         `json:"order"`
	Function    string      `json:"function"`
	EventID     int         `json:"event_id"`
	BranchPath  map[int]int `json:"branch_path,omitempty"`
}

type ExecutionTrace struct {
	ID          string           `json:"id"`
	ExecutionID string           `json:"execution_id"`
	Events      []ExecutionEvent `json:"events"`
}

// Represents the analyzed Go program.
type ProgramModel struct {
	File                  string               `json:"file"`
	FunctionNames         []string             `json:"-"`
	Functions             []FunctionModel      `json:"functions"`
	Dependencies          []Dependency         `json:"dependencies"`
	GoroutineLaunches     []GoroutineLaunch    `json:"goroutine_launches"`
	CallGraph             []CallEdge           `json:"call_graph"`
	GoroutineExecutions   []GoroutineExecution `json:"goroutine_executions"`
	ExecutionEvents       []ExecutionEvent     `json:"execution_events"`
	ExecutionTraces       []ExecutionTrace     `json:"execution_traces,omitempty"`
	PathAnalysisTruncated bool                 `json:"path_analysis_truncated,omitempty"`
	Interleavings         InterleavingSummary  `json:"interleavings,omitempty"`
}

// Extract a readable function name.
func getCallName(expr ast.Expr) string {
	switch fn := expr.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return getCallName(fn.X) + "." + fn.Sel.Name
	}
	return "<unknown>"
}
func buildControlFlowGraph(body *ast.BlockStmt) *cfg.CFG {
	if body == nil {
		return nil
	}

	return cfg.New(body, func(call *ast.CallExpr) bool {
		return true
	})
}
func getGoroutineTarget(
	call *ast.CallExpr,
	caller string,
	anonymousIndex int,
) (string, *ast.FuncLit) {
	if literal, ok := call.Fun.(*ast.FuncLit); ok {
		name := fmt.Sprintf("%s$goroutine%d", caller, anonymousIndex)
		return name, literal
	}

	return getCallName(call.Fun), nil
}

// Collect package-level variables.
// Collect package-level variables by their actual declarations.
func getGlobalVariables(
	file *ast.File,
	info *types.Info,
) map[*types.Var]bool {
	globals := make(map[*types.Var]bool)

	for _, declaration := range file.Decls {
		gen, ok := declaration.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}

		for _, spec := range gen.Specs {
			valueSpec := spec.(*ast.ValueSpec)

			for _, name := range valueSpec.Names {
				if variable, ok := info.Defs[name].(*types.Var); ok {
					globals[variable] = true
				}
			}
		}
	}

	return globals
}

// Include local variables captured by goroutine closures, since those values
// are shared with the goroutine even when they are not package globals.
func getSharedVariables(file *ast.File, info *types.Info) map[*types.Var]bool {
	shared := getGlobalVariables(file, info)

	ast.Inspect(file, func(node ast.Node) bool {
		goStatement, ok := node.(*ast.GoStmt)
		if !ok {
			return true
		}
		literal, ok := goStatement.Call.Fun.(*ast.FuncLit)
		if !ok {
			return true
		}

		local := make(map[*types.Var]bool)
		collectDefinitions := func(root ast.Node) {
			if root == nil {
				return
			}
			ast.Inspect(root, func(child ast.Node) bool {
				if _, nested := child.(*ast.FuncLit); nested {
					return false
				}
				if identifier, ok := child.(*ast.Ident); ok {
					if variable, ok := info.Defs[identifier].(*types.Var); ok {
						local[variable] = true
					}
				}
				return true
			})
		}
		if literal.Type.Params != nil {
			collectDefinitions(literal.Type.Params)
		}
		if literal.Type.Results != nil {
			collectDefinitions(literal.Type.Results)
		}
		collectDefinitions(literal.Body)

		ast.Inspect(literal.Body, func(child ast.Node) bool {
			if _, nested := child.(*ast.FuncLit); nested {
				return false
			}
			if identifier, ok := child.(*ast.Ident); ok {
				if variable, ok := info.Uses[identifier].(*types.Var); ok && !local[variable] {
					shared[variable] = true
				}
			}
			return true
		})
		return true
	})

	return shared
}

// Returns the package-level variable an identifier refers to, or nil.
func asGlobal(
	id *ast.Ident,
	globals map[*types.Var]bool,
	info *types.Info,
) *types.Var {
	if v, ok := info.Uses[id].(*types.Var); ok && globals[v] {
		return v
	}
	return nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: go run ./cmd/interleaveguard <go-file>")
		return
	}

	filePath := os.Args[1]
	fset := token.NewFileSet()

	var files []*ast.File
	var file *ast.File

	inputInfo, err := os.Stat(filePath)
	if err != nil {
		fmt.Println("Error accessing input:", err)
		return
	}

	if inputInfo.IsDir() {
		packages, err := parser.ParseDir(
			fset,
			filePath,
			func(info os.FileInfo) bool {
				return !strings.HasPrefix(info.Name(), "interleaveguard_generated")
			},
			parser.ParseComments,
		)
		if err != nil {
			fmt.Println("Error parsing directory:", err)
			return
		}

		if len(packages) != 1 {
			fmt.Println("Please provide a directory containing one Go package.")
			return
		}

		var packageNames []string
		for name := range packages {
			packageNames = append(packageNames, name)
		}
		sort.Strings(packageNames)

		packageAST := packages[packageNames[0]]

		var fileNames []string
		for name := range packageAST.Files {
			fileNames = append(fileNames, name)
		}
		sort.Strings(fileNames)

		for _, name := range fileNames {
			files = append(files, packageAST.Files[name])
		}

		file = &ast.File{
			Name: files[0].Name,
		}

		for _, parsedFile := range files {
			file.Decls = append(file.Decls, parsedFile.Decls...)
		}
	} else {
		parsedFile, err := parser.ParseFile(
			fset,
			filePath,
			nil,
			parser.ParseComments,
		)
		if err != nil {
			fmt.Println("Error parsing file:", err)
			return
		}

		file = parsedFile
		files = append(files, parsedFile)
	}

	// Resolve identifiers to their actual declarations.
	info := &types.Info{
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}

	config := types.Config{
		Importer: importer.Default(),
	}

	_, err = config.Check(file.Name.Name, fset, files, info)
	if err != nil {
		fmt.Println("Type-checking error:", err)
		return
	}

	fmt.Println("Analyzing:", filePath)

	// Collect declared functions.
	declaredFunctions := make(map[string]bool)

	for _, declaration := range file.Decls {
		if fn, ok := declaration.(*ast.FuncDecl); ok {
			declaredFunctions[fn.Name.Name] = true
		}
	}

	// Display functions.
	fmt.Println("\nFunctions and methods:")

	for _, declaration := range file.Decls {
		if fn, ok := declaration.(*ast.FuncDecl); ok {
			kind := "function"
			if fn.Recv != nil {
				kind = "method"
			}

			fmt.Printf("- %s (%s)\n", fn.Name.Name, kind)
		}
	}

	// Identify goroutine launches.
	// Identify named and anonymous goroutine launches.
	fmt.Println("\nGoroutine targets:")

	var goroutineLaunches []GoroutineLaunch
	anonymousGoroutines := make(map[string]*ast.FuncLit)
	anonymousIndex := 0

	for _, declaration := range file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			goStmt, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}

			target, literal := getGoroutineTarget(
				goStmt.Call,
				fn.Name.Name,
				anonymousIndex+1,
			)

			if literal != nil {
				anonymousIndex++
				anonymousGoroutines[target] = literal
			}

			// Check whether this goroutine launch is inside a loop.
			inLoop := false

			ast.Inspect(fn.Body, func(node ast.Node) bool {
				if node == nil || node == goStmt {
					return false
				}

				switch loop := node.(type) {
				case *ast.ForStmt:
					if goStmt.Pos() >= loop.Pos() &&
						goStmt.End() <= loop.End() {
						inLoop = true
					}

				case *ast.RangeStmt:
					if goStmt.Pos() >= loop.Pos() &&
						goStmt.End() <= loop.End() {
						inLoop = true
					}
				}

				return true
			})

			fmt.Printf("- %s launches %s()\n", fn.Name.Name, target)
			arguments := make([]string, 0, len(goStmt.Call.Args))
			for _, argument := range goStmt.Call.Args {
				arguments = append(arguments, expressionText(fset, argument))
			}

			goroutineLaunches = append(goroutineLaunches, GoroutineLaunch{
				Caller:           fn.Name.Name,
				Target:           target,
				InLoop:           inLoop,
				CallSite:         int(goStmt.Pos()),
				Arguments:        arguments,
				argumentExprs:    append([]ast.Expr(nil), goStmt.Call.Args...),
				branchConditions: branchConditionsAt(goStmt.Pos(), fn.Body),
			})

			return true
		})
	}

	// Identify package-level shared variables.
	globals := getSharedVariables(file, info)

	// Build the structured program model.
	program := ProgramModel{
		File:              filePath,
		GoroutineLaunches: goroutineLaunches,
	}
	for _, declaration := range file.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
			program.FunctionNames = append(program.FunctionNames, function.Name.Name)
		}
	}
	// Extract direct function-call relationships.
	program.CallGraph = extractCallGraph(file, info, anonymousGoroutines, fset)
	program.GoroutineExecutions = buildGoroutineExecutions(&program)

	fmt.Println("\nGoroutine execution instances:")

	for _, execution := range program.GoroutineExecutions {
		fmt.Printf("\nID: %s | Kind: %s | Entry: %s\n",
			execution.ID, execution.Kind, execution.Entry)

		for _, function := range execution.ReachableFunctions {
			fmt.Println("  ", function)
		}
	}
	// Display functions reachable from each goroutine launch.
	fmt.Println("\nReachable functions per goroutine:")

	for _, launch := range program.GoroutineLaunches {
		reachable := reachableFunctions(launch.Target, program.CallGraph)

		fmt.Printf("\nGoroutine launched by %s -> %s:\n",
			launch.Caller, launch.Target)

		for _, function := range reachable {
			fmt.Println("  ", function)
		}
	}

	// Display direct function-call relationships.
	fmt.Println("\nFunction call graph:")

	for _, edge := range program.CallGraph {
		fmt.Printf("%s -> %s\n", edge.Caller, edge.Callee)
	}

	eventID := 1

	for _, declaration := range file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		events := extractEvents(fn, globals, info, fset, eventID)
		eventID += len(events)

		criticalSections := extractCriticalSections(fn, info, fset)

		functionModel := FunctionModel{
			Name:             fn.Name.Name,
			Parameters:       parameterNames(fn.Type.Params),
			Events:           events,
			CriticalSections: criticalSections,
			CFG:              buildControlFlowGraph(fn.Body),
		}

		annotateProtectedAccesses(&functionModel)

		program.Functions = append(program.Functions, functionModel)
	}

	// Extract events from anonymous goroutine bodies.
	var anonymousNames []string

	for name := range anonymousGoroutines {
		anonymousNames = append(anonymousNames, name)
	}

	sort.Strings(anonymousNames)

	for _, name := range anonymousNames {
		literal := anonymousGoroutines[name]

		events := extractEventsFromBody(
			name,
			literal.Body,
			globals,
			info,
			fset,
			eventID,
		)
		eventID += len(events)

		criticalSections := extractCriticalSectionsFromBody(
			literal.Body,
			info,
			fset,
		)

		functionModel := FunctionModel{
			Name:             name,
			Parameters:       parameterNames(literal.Type.Params),
			Events:           events,
			CriticalSections: criticalSections,
			CFG:              buildControlFlowGraph(literal.Body),
		}

		annotateProtectedAccesses(&functionModel)

		program.Functions = append(program.Functions, functionModel)
	}

	program.ExecutionEvents = buildExecutionEvents(&program)
	// Analyze dependencies between extracted operations.
	analyzeDependencies(&program)
	program.Interleavings = exploreInterleavings(&program, maxInterleavings)
	// Classify potential data races.
	fmt.Println("\nPotential data races:")

	for _, dependency := range program.Dependencies {
		if dependency.Kind != "SHARED_RESOURCE_CONFLICT" {
			continue
		}

		var first, second *Event

		for i := range program.Functions {
			for j := range program.Functions[i].Events {
				event := &program.Functions[i].Events[j]

				if event.ID == dependency.FromEventID {
					first = event
				}
				if event.ID == dependency.ToEventID {
					second = event
				}
			}
		}

		if first == nil || second == nil {
			continue
		}

		if first.ProtectedBy == "" || second.ProtectedBy == "" {
			fmt.Printf(
				"DATA_RACE_CANDIDATE | Resource: %s | %s <-> %s\n",
				dependency.Resource,
				first.Function,
				second.Function,
			)
		}
	}
	fmt.Println("\nStructured concurrency events:")

	fmt.Println("\nCritical sections:")

	for _, function := range program.Functions {
		for _, section := range function.CriticalSections {
			fmt.Printf(
				"Function %s | Lock: %s | Start: Line %d | End: Line %d | Resources: %v\n",
				function.Name,
				section.Lock,
				section.StartLine,
				section.EndLine,
				section.Resources,
			)
		}
	}

	for _, function := range program.Functions {
		for _, event := range function.Events {
			fmt.Printf(
				"Event %d | %s | %s | %s | Line %d | Protected by: %s\n",
				event.ID,
				event.Function,
				event.Kind,
				event.Resource,
				event.Line,
				event.ProtectedBy,
			)
		}
	}

	fmt.Println("\nOperation dependencies:")

	for _, dependency := range program.Dependencies {
		fmt.Printf(
			"Event %d -> Event %d | %s | Resource: %s\n",
			dependency.FromEventID,
			dependency.ToEventID,
			dependency.Kind,
			dependency.Resource,
		)
	}

	fmt.Println("\nPackage-level variables:")

	globalNames := make([]string, 0, len(globals))
	for variable := range globals {
		globalNames = append(globalNames, variable.Name())
	}
	sort.Strings(globalNames)

	for _, name := range globalNames {
		fmt.Println("-", name)
	}

	// Save the extracted program model for later analysis.
	modelJSON, err := json.MarshalIndent(program, "", "  ")
	if err != nil {
		fmt.Println("Error creating program model:", err)
		return
	}

	outputDir := filePath
	if !inputInfo.IsDir() {
		outputDir = filepath.Dir(filePath)
	}

	outputPath := filepath.Join(outputDir, "interleaveguard_model.json")

	err = os.WriteFile(outputPath, modelJSON, 0644)
	if err != nil {
		fmt.Println("Error saving program model:", err)
		return
	}

	fmt.Println("\nProgram model saved to:", outputPath)
}
