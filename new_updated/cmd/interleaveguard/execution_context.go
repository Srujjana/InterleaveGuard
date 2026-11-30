package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/constant"
	"go/format"
	"go/token"
	"sort"
	"strconv"
)

const maxPathAlternatives = 256

type branchCondition struct {
	id        int
	condition ast.Expr
	choice    int
}

// parameterNames returns the declared names in a function's parameter list.
func parameterNames(fields *ast.FieldList) []string {
	if fields == nil {
		return nil
	}

	var names []string
	for _, field := range fields.List {
		if len(field.Names) == 0 {
			names = append(names, "")
			continue
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

func expressionText(fset *token.FileSet, expression ast.Expr) string {
	if expression == nil {
		return ""
	}
	var buffer bytes.Buffer
	if err := format.Node(&buffer, fset, expression); err != nil {
		return "<expression>"
	}
	return buffer.String()
}

func expressionTexts(fset *token.FileSet, expressions []ast.Expr) []string {
	texts := make([]string, 0, len(expressions))
	for _, expression := range expressions {
		texts = append(texts, expressionText(fset, expression))
	}
	return texts
}

type executionEnvironment map[string]constant.Value

func evaluateExpression(expression ast.Expr, environment executionEnvironment) (constant.Value, bool) {
	switch value := expression.(type) {
	case *ast.BasicLit:
		constantValue := constant.MakeFromLiteral(value.Value, value.Kind, 0)
		return constantValue, constantValue.Kind() != constant.Unknown

	case *ast.Ident:
		constantValue, exists := environment[value.Name]
		return constantValue, exists

	case *ast.ParenExpr:
		return evaluateExpression(value.X, environment)

	case *ast.UnaryExpr:
		operand, known := evaluateExpression(value.X, environment)
		if !known {
			return nil, false
		}
		result := constant.UnaryOp(value.Op, operand, 0)
		return result, result.Kind() != constant.Unknown

	case *ast.BinaryExpr:
		left, leftKnown := evaluateExpression(value.X, environment)
		right, rightKnown := evaluateExpression(value.Y, environment)
		if !leftKnown || !rightKnown {
			return nil, false
		}

		switch value.Op {
		case token.EQL:
			return constant.MakeBool(constant.Compare(left, token.EQL, right)), true
		case token.NEQ:
			return constant.MakeBool(constant.Compare(left, token.NEQ, right)), true
		case token.LSS:
			return constant.MakeBool(constant.Compare(left, token.LSS, right)), true
		case token.LEQ:
			return constant.MakeBool(constant.Compare(left, token.LEQ, right)), true
		case token.GTR:
			return constant.MakeBool(constant.Compare(left, token.GTR, right)), true
		case token.GEQ:
			return constant.MakeBool(constant.Compare(left, token.GEQ, right)), true
		default:
			result := constant.BinaryOp(left, value.Op, right)
			return result, result.Kind() != constant.Unknown
		}
	}

	return nil, false
}

func bindArguments(parameters []string, arguments []ast.Expr, parent executionEnvironment) executionEnvironment {
	bound := make(executionEnvironment)
	for index, parameter := range parameters {
		if index >= len(arguments) {
			break
		}
		if parameter == "" {
			continue
		}
		if value, known := evaluateExpression(arguments[index], parent); known {
			bound[parameter] = value
		}
	}
	return bound
}

func mergeEnvironment(parent, bound executionEnvironment) executionEnvironment {
	merged := make(executionEnvironment, len(parent)+len(bound))
	for name, value := range parent {
		merged[name] = value
	}
	for name, value := range bound {
		merged[name] = value
	}
	return merged
}

func functionPathAlternatives(
	function FunctionModel,
	edges []CallEdge,
	environment executionEnvironment,
) ([]map[int]int, bool) {
	conditions := make(map[int]ast.Expr)
	for _, event := range function.Events {
		for _, condition := range event.branchConditions {
			conditions[condition.id] = condition.condition
		}
	}
	for _, edge := range edges {
		for _, condition := range edge.branchConditions {
			conditions[condition.id] = condition.condition
		}
	}

	branchIDs := make([]int, 0, len(conditions))
	for branchID := range conditions {
		branchIDs = append(branchIDs, branchID)
	}
	sort.Ints(branchIDs)

	paths := []map[int]int{{}}
	truncated := false
	for _, branchID := range branchIDs {
		choices := []int{0, 1}
		if value, known := evaluateExpression(conditions[branchID], environment); known && value.Kind() == constant.Bool {
			selected := 0
			if !constant.BoolVal(value) {
				selected = 1
			}
			choices = []int{selected}
		}

		var expanded []map[int]int
		for _, path := range paths {
			for _, choice := range choices {
				if len(expanded) >= maxPathAlternatives {
					truncated = true
					break
				}
				alternative := make(map[int]int, len(path)+1)
				for existingID, existingChoice := range path {
					alternative[existingID] = existingChoice
				}
				alternative[branchID] = choice
				expanded = append(expanded, alternative)
			}
			if len(expanded) >= maxPathAlternatives {
				break
			}
		}
		paths = expanded
	}

	return paths, truncated
}

func conditionsMatchPath(conditions []branchCondition, path map[int]int) bool {
	for _, condition := range conditions {
		choice, exists := path[condition.id]
		if exists && choice != condition.choice {
			return false
		}
	}
	return true
}

func pathContextID(contextID string, path map[int]int) string {
	branchIDs := make([]int, 0, len(path))
	for branchID := range path {
		branchIDs = append(branchIDs, branchID)
	}
	sort.Ints(branchIDs)
	if len(branchIDs) == 0 {
		return contextID
	}

	var suffix string
	for _, branchID := range branchIDs {
		suffix += fmt.Sprintf("%d=%d,", branchID, path[branchID])
	}
	return contextID + "#" + suffix
}

func environmentKey(environment executionEnvironment) string {
	names := make([]string, 0, len(environment))
	for name := range environment {
		names = append(names, name)
	}
	sort.Strings(names)

	var buffer bytes.Buffer
	for _, name := range names {
		buffer.WriteString(strconv.Quote(name))
		buffer.WriteByte('=')
		buffer.WriteString(environment[name].ExactString())
		buffer.WriteByte(';')
	}
	return buffer.String()
}

func executionTracesForContext(
	executionID string,
	contextID string,
	functionName string,
	environment executionEnvironment,
	functionByName map[string]FunctionModel,
	edgesByCaller map[string][]CallEdge,
	stack map[string]bool,
	depth int,
	truncated *bool,
) [][]ExecutionEvent {
	if depth > 64 {
		*truncated = true
		return [][]ExecutionEvent{{}}
	}

	function, exists := functionByName[functionName]
	if !exists {
		return [][]ExecutionEvent{{}}
	}

	frame := functionName + "(" + environmentKey(environment) + ")"
	if stack[frame] {
		return [][]ExecutionEvent{{}}
	}
	stack[frame] = true
	defer delete(stack, frame)

	paths, pathsTruncated := functionPathAlternatives(function, edgesByCaller[functionName], environment)
	if pathsTruncated {
		*truncated = true
	}

	type executionItem struct {
		position int
		event    *Event
		edge     *CallEdge
	}

	var allTraces [][]ExecutionEvent
	for _, path := range paths {
		invocationContextID := pathContextID(contextID, path)
		var items []executionItem
		for _, event := range function.Events {
			if !conditionsMatchPath(event.branchConditions, path) {
				continue
			}
			items = append(items, executionItem{position: int(event.pos), event: &event})
		}

		for _, edge := range edgesByCaller[functionName] {
			if !conditionsMatchPath(edge.branchConditions, path) {
				continue
			}
			items = append(items, executionItem{position: edge.CallSite, edge: &edge})
		}
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].position < items[j].position
		})

		traces := [][]ExecutionEvent{{}}
		for _, item := range items {
			if item.event != nil {
				event := item.event
				resolvedPath := make(map[int]int, len(event.BranchPath))
				for branchID, choice := range event.BranchPath {
					resolvedPath[branchID] = choice
				}
				occurrence := ExecutionEvent{
					ExecutionID: executionID,
					ContextID:   invocationContextID,
					Function:    function.Name,
					EventID:     event.ID,
					BranchPath:  resolvedPath,
				}
				for i := range traces {
					traces[i] = append(traces[i], occurrence)
				}
				continue
			}

			edge := item.edge
			callee, exists := functionByName[edge.Callee]
			if !exists {
				continue
			}
			arguments := bindArguments(callee.Parameters, edge.argumentExprs, environment)
			childContext := invocationContextID + "/" + strconv.Itoa(edge.CallSite)
			childTraces := executionTracesForContext(
				executionID,
				childContext,
				edge.Callee,
				arguments,
				functionByName,
				edgesByCaller,
				stack,
				depth+1,
				truncated,
			)
			if len(childTraces) == 0 {
				childTraces = [][]ExecutionEvent{{}}
			}

			var combined [][]ExecutionEvent
			for _, prefix := range traces {
				for _, suffix := range childTraces {
					if len(combined) >= maxPathAlternatives {
						*truncated = true
						break
					}
					trace := make([]ExecutionEvent, 0, len(prefix)+len(suffix))
					trace = append(trace, prefix...)
					trace = append(trace, suffix...)
					combined = append(combined, trace)
				}
				if len(combined) >= maxPathAlternatives {
					break
				}
			}
			traces = combined
		}

		for _, trace := range traces {
			if len(allTraces) >= maxPathAlternatives {
				*truncated = true
				break
			}
			allTraces = append(allTraces, trace)
		}
		if len(allTraces) >= maxPathAlternatives {
			break
		}
	}
	return allTraces
}
