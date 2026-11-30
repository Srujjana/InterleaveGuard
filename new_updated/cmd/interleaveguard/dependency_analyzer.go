package main

import (
	"go/token"
	"sort"
	"strings"

	"golang.org/x/tools/go/cfg"
)

// Map each event to the CFG basic block containing its source position.
func mapEventsToCFGBlocks(function FunctionModel) map[int][]Event {
	eventsByBlock := make(map[int][]Event)

	if function.CFG == nil {
		return eventsByBlock
	}

	for _, event := range function.Events {
		if event.pos == 0 {
			continue
		}

		var bestBlock *cfg.Block
		smallestSpan := token.Pos(0)

		for _, block := range function.CFG.Blocks {
			if !block.Live {
				continue
			}

			for _, node := range block.Nodes {
				if node == nil {
					continue
				}

				if event.pos >= node.Pos() && event.pos <= node.End() {
					span := node.End() - node.Pos()

					if bestBlock == nil || span < smallestSpan {
						bestBlock = block
						smallestSpan = span
					}
				}
			}
		}

		if bestBlock != nil {
			eventsByBlock[int(bestBlock.Index)] = append(
				eventsByBlock[int(bestBlock.Index)],
				event,
			)
		}
	}

	for blockID := range eventsByBlock {
		sort.Slice(eventsByBlock[blockID], func(i, j int) bool {
			return eventsByBlock[blockID][i].pos <
				eventsByBlock[blockID][j].pos
		})
	}

	return eventsByBlock
}

// Check whether an event modifies a resource.
func isWriteOperation(kind string) bool {
	return kind == "WRITE" || kind == "READ_WRITE"
}

// Check whether a channel event is a send, receive, or close.
func isChannelEvent(kind string) bool {
	return kind == "CHANNEL_SEND" ||
		kind == "CHANNEL_RECEIVE" ||
		kind == "CHANNEL_CLOSE"
}

// Check whether two events are synchronized through a channel.
func channelSynchronizes(
	first Event,
	second Event,
) bool {
	if first.Resource == "" ||
		first.Resource != second.Resource {
		return false
	}

	if first.Kind == "CHANNEL_SEND" &&
		second.Kind == "CHANNEL_RECEIVE" {
		return true
	}

	if first.Kind == "CHANNEL_CLOSE" &&
		second.Kind == "CHANNEL_RECEIVE" {
		return true
	}

	return false
}

// Check whether one event occurrence happens before another.
func eventsOrderedBefore(
	from ExecutionEvent,
	to ExecutionEvent,
	dependencies []Dependency,
) bool {
	type eventOccurrence struct {
		ExecutionID string
		ContextID   string
		TraceID     string
		EventID     int
	}

	fromNode := eventOccurrence{from.ExecutionID, from.ContextID, from.TraceID, from.EventID}
	target := eventOccurrence{to.ExecutionID, to.ContextID, to.TraceID, to.EventID}

	if fromNode == target {
		return false
	}

	graph := make(map[eventOccurrence][]eventOccurrence)

	for _, dependency := range dependencies {
		switch dependency.Kind {
		case "PROGRAM_ORDER", "CHANNEL_SYNCHRONIZATION", "WAITGROUP_SYNCHRONIZATION":
			fromNode := eventOccurrence{dependency.FromExecutionID, dependency.FromContextID, dependency.FromTraceID, dependency.FromEventID}
			toNode := eventOccurrence{dependency.ToExecutionID, dependency.ToContextID, dependency.ToTraceID, dependency.ToEventID}
			graph[fromNode] = append(graph[fromNode], toNode)
		}
	}

	visited := make(map[eventOccurrence]bool)
	stack := []eventOccurrence{fromNode}

	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if visited[current] {
			continue
		}
		visited[current] = true

		for _, next := range graph[current] {
			if next == target {
				return true
			}

			if !visited[next] {
				stack = append(stack, next)
			}
		}
	}

	return false
}

// Find the critical section containing an event.
func findCriticalSection(
	event Event,
	sections []CriticalSection,
) int {
	for i, section := range sections {
		if section.Lock == event.ProtectedBy &&
			event.Line >= section.StartLine &&
			event.Line <= section.EndLine {
			return i
		}
	}

	return -1
}

// Check whether two events can execute in the same branch.
func sameExecutionBranch(first Event, second Event) bool {
	for branch, firstChoice := range first.BranchPath {
		if secondChoice, exists := second.BranchPath[branch]; exists {
			if firstChoice != secondChoice {
				return false
			}
		}
	}

	return true
}

// Generate direct program-order dependencies using the CFG.
func buildProgramOrderDependencies(function FunctionModel) []Dependency {
	var dependencies []Dependency

	if function.CFG == nil {
		return dependencies
	}

	eventsByBlock := mapEventsToCFGBlocks(function)
	added := make(map[[2]int]bool)

	addDependency := func(from Event, to Event) {
		if from.ID == to.ID {
			return
		}

		key := [2]int{from.ID, to.ID}
		if added[key] {
			return
		}

		added[key] = true
		dependencies = append(dependencies, Dependency{
			FromEventID: from.ID,
			ToEventID:   to.ID,
			Kind:        "PROGRAM_ORDER",
		})
	}

	for _, block := range function.CFG.Blocks {
		events := eventsByBlock[int(block.Index)]

		if len(events) == 0 {
			continue
		}

		// Connect consecutive events within the same block.
		for i := 0; i < len(events)-1; i++ {
			addDependency(events[i], events[i+1])
		}

		// Find the first event in each reachable successor block.
		lastEvent := events[len(events)-1]
		queue := append([]*cfg.Block(nil), block.Succs...)
		visited := make(map[int32]bool)

		for len(queue) > 0 {
			current := queue[0]
			queue = queue[1:]

			if visited[current.Index] {
				continue
			}
			visited[current.Index] = true

			successorEvents := eventsByBlock[int(current.Index)]

			if len(successorEvents) > 0 {
				addDependency(lastEvent, successorEvents[0])
				continue
			}

			// Continue through blocks without events.
			queue = append(queue, current.Succs...)
		}
	}

	return dependencies
}

// Analyze dependencies between operations.
func analyzeDependencies(program *ProgramModel) {
	var dependencies []Dependency
	seen := make(map[Dependency]bool)
	addDependency := func(dependency Dependency) {
		if seen[dependency] {
			return
		}
		seen[dependency] = true
		dependencies = append(dependencies, dependency)
	}

	eventMap := make(map[int]Event)
	for _, function := range program.Functions {
		for _, event := range function.Events {
			eventMap[event.ID] = event
		}
	}

	// Each feasible execution trace already contains events in source and
	// call order. Adjacent edges keep these constraints path-specific.
	for _, trace := range program.ExecutionTraces {
		for index := 0; index+1 < len(trace.Events); index++ {
			from := trace.Events[index]
			to := trace.Events[index+1]
			addDependency(Dependency{
				FromExecutionID: from.ExecutionID,
				FromContextID:   from.ContextID,
				FromTraceID:     from.TraceID,
				FromEventID:     from.EventID,
				ToExecutionID:   to.ExecutionID,
				ToContextID:     to.ContextID,
				ToTraceID:       to.TraceID,
				ToEventID:       to.EventID,
				Kind:            "PROGRAM_ORDER",
			})
		}
	}

	// Channel matches are treated as definite only when a pair of feasible
	// traces contains exactly one matching communication for that resource.
	for firstTraceIndex, firstTrace := range program.ExecutionTraces {
		for secondTraceIndex := firstTraceIndex + 1; secondTraceIndex < len(program.ExecutionTraces); secondTraceIndex++ {
			secondTrace := program.ExecutionTraces[secondTraceIndex]
			if firstTrace.ExecutionID == secondTrace.ExecutionID {
				continue
			}

			type channelPair struct {
				from, to ExecutionEvent
				resource string
			}
			candidates := make(map[string][]channelPair)
			for _, first := range firstTrace.Events {
				for _, second := range secondTrace.Events {
					firstEvent, secondEvent := eventMap[first.EventID], eventMap[second.EventID]
					if channelSynchronizes(firstEvent, secondEvent) {
						candidates[firstEvent.Resource] = append(candidates[firstEvent.Resource], channelPair{first, second, firstEvent.Resource})
					} else if channelSynchronizes(secondEvent, firstEvent) {
						candidates[secondEvent.Resource] = append(candidates[secondEvent.Resource], channelPair{second, first, secondEvent.Resource})
					}
				}
			}
			for resource, pairs := range candidates {
				if len(pairs) != 1 {
					continue
				}
				pair := pairs[0]
				addDependency(Dependency{
					FromExecutionID: pair.from.ExecutionID,
					FromContextID:   pair.from.ContextID,
					FromTraceID:     pair.from.TraceID,
					FromEventID:     pair.from.EventID,
					ToExecutionID:   pair.to.ExecutionID,
					ToContextID:     pair.to.ContextID,
					ToTraceID:       pair.to.TraceID,
					ToEventID:       pair.to.EventID,
					Kind:            "CHANNEL_SYNCHRONIZATION",
					Resource:        resource,
				})
			}
		}
	}

	// WaitGroup.Done happens before the Wait call returns. The extractor places
	// WAITGROUP_Wait at its return point, so these are directional constraints.
	// Require a positive Add in the caller before the goroutine launch; an Add
	// performed later inside the goroutine does not make the earlier Wait safe.
	launchByExecution := make(map[string]GoroutineExecution)
	for _, execution := range program.GoroutineExecutions {
		if execution.Kind == "GOROUTINE" {
			launchByExecution[execution.ID] = execution
		}
	}
	for _, doneTrace := range program.ExecutionTraces {
		for _, waitTrace := range program.ExecutionTraces {
			if doneTrace.ExecutionID == waitTrace.ExecutionID {
				continue
			}
			for _, doneOccurrence := range doneTrace.Events {
				doneEvent := eventMap[doneOccurrence.EventID]
				if doneEvent.Kind != "WAITGROUP_Done" {
					continue
				}
				launch, hasLaunch := launchByExecution[doneOccurrence.ExecutionID]
				if !hasLaunch {
					continue
				}
				for _, waitOccurrence := range waitTrace.Events {
					waitEvent := eventMap[waitOccurrence.EventID]
					if waitEvent.Kind != "WAITGROUP_Wait" || doneEvent.Resource != waitEvent.Resource {
						continue
					}
					if !waitGroupAddPrecedesLaunch(launch, waitOccurrence, program.ExecutionTraces, eventMap, doneEvent.Resource) {
						continue
					}
					addDependency(Dependency{
						FromExecutionID: doneOccurrence.ExecutionID,
						FromContextID:   doneOccurrence.ContextID,
						FromTraceID:     doneOccurrence.TraceID,
						FromEventID:     doneOccurrence.EventID,
						ToExecutionID:   waitOccurrence.ExecutionID,
						ToContextID:     waitOccurrence.ContextID,
						ToTraceID:       waitOccurrence.TraceID,
						ToEventID:       waitOccurrence.EventID,
						Kind:            "WAITGROUP_SYNCHRONIZATION",
						Resource:        doneEvent.Resource,
					})
				}
			}
		}
	}

	// Mutex acquisitions are mutual-exclusion constraints. Their direction is
	// schedule-dependent, so the analyzer records the pair without treating it
	// as a happens-before edge.
	for firstTraceIndex, firstTrace := range program.ExecutionTraces {
		for secondTraceIndex := firstTraceIndex + 1; secondTraceIndex < len(program.ExecutionTraces); secondTraceIndex++ {
			secondTrace := program.ExecutionTraces[secondTraceIndex]
			if firstTrace.ExecutionID == secondTrace.ExecutionID {
				continue
			}
			for _, first := range firstTrace.Events {
				firstEvent := eventMap[first.EventID]
				if !isLockAcquisition(firstEvent.Kind) {
					continue
				}
				for _, second := range secondTrace.Events {
					secondEvent := eventMap[second.EventID]
					if firstEvent.Resource != secondEvent.Resource || !isLockAcquisition(secondEvent.Kind) || !lockAcquisitionsConflict(firstEvent.Kind, secondEvent.Kind) {
						continue
					}
					addDependency(Dependency{
						FromExecutionID: first.ExecutionID,
						FromContextID:   first.ContextID,
						FromTraceID:     first.TraceID,
						FromEventID:     first.EventID,
						ToExecutionID:   second.ExecutionID,
						ToContextID:     second.ContextID,
						ToTraceID:       second.TraceID,
						ToEventID:       second.EventID,
						Kind:            "MUTEX_EXCLUSION",
						Resource:        firstEvent.Resource,
					})
				}
			}
		}
	}

	// Check-then-act sequences are suspicious when the read and later write
	// are in separate critical sections protected by the same lock.
	for _, function := range program.Functions {
		if !buildConcurrentFunctionPairs(program)[function.Name][function.Name] {
			continue
		}
		for _, readEvent := range function.Events {
			if readEvent.Kind != "READ" || readEvent.Resource == "" || readEvent.ProtectedBy == "" {
				continue
			}
			for _, writeEvent := range function.Events {
				if !isWriteOperation(writeEvent.Kind) || writeEvent.Resource != readEvent.Resource || writeEvent.ProtectedBy != readEvent.ProtectedBy || writeEvent.Line <= readEvent.Line {
					continue
				}
				readSection := findCriticalSection(readEvent, function.CriticalSections)
				writeSection := findCriticalSection(writeEvent, function.CriticalSections)
				if readSection < 0 || writeSection < 0 || readSection == writeSection {
					continue
				}
				for _, readOccurrence := range program.ExecutionEvents {
					if readOccurrence.EventID != readEvent.ID {
						continue
					}
					for _, writeOccurrence := range program.ExecutionEvents {
						if writeOccurrence.EventID != writeEvent.ID || readOccurrence.ExecutionID == writeOccurrence.ExecutionID {
							continue
						}
						addDependency(Dependency{
							FromExecutionID: readOccurrence.ExecutionID,
							FromContextID:   readOccurrence.ContextID,
							FromTraceID:     readOccurrence.TraceID,
							FromEventID:     readOccurrence.EventID,
							ToExecutionID:   writeOccurrence.ExecutionID,
							ToContextID:     writeOccurrence.ContextID,
							ToTraceID:       writeOccurrence.TraceID,
							ToEventID:       writeOccurrence.EventID,
							Kind:            "ATOMICITY_VIOLATION",
							Resource:        readEvent.Resource,
						})
					}
				}
			}
		}
	}

	// A channel pause between updates to two fields of the same object can
	// expose a partially applied operation, even when the accesses target
	// different fields and therefore do not form a data race.
	for _, function := range program.Functions {
		for _, firstWrite := range function.Events {
			if !isWriteOperation(firstWrite.Kind) || firstWrite.ProtectedBy != "" {
				continue
			}
			firstDot := strings.LastIndex(firstWrite.Resource, ".")
			if firstDot <= 0 {
				continue
			}
			for _, secondWrite := range function.Events {
				if !isWriteOperation(secondWrite.Kind) || secondWrite.ProtectedBy != "" || secondWrite.Line <= firstWrite.Line {
					continue
				}
				secondDot := strings.LastIndex(secondWrite.Resource, ".")
				if secondDot <= 0 || firstWrite.Resource[:firstDot] != secondWrite.Resource[:secondDot] {
					continue
				}
				pausedBetween := false
				for _, event := range function.Events {
					if isChannelEvent(event.Kind) && event.Line > firstWrite.Line && event.Line < secondWrite.Line {
						pausedBetween = true
						break
					}
				}
				if !pausedBetween {
					continue
				}
				for _, firstOccurrence := range program.ExecutionEvents {
					if firstOccurrence.EventID != firstWrite.ID {
						continue
					}
					for _, secondOccurrence := range program.ExecutionEvents {
						if secondOccurrence.EventID != secondWrite.ID || secondOccurrence.TraceID != firstOccurrence.TraceID || secondOccurrence.Order <= firstOccurrence.Order {
							continue
						}
						addDependency(Dependency{
							FromExecutionID: firstOccurrence.ExecutionID,
							FromContextID:   firstOccurrence.ContextID,
							FromTraceID:     firstOccurrence.TraceID,
							FromEventID:     firstOccurrence.EventID,
							ToExecutionID:   secondOccurrence.ExecutionID,
							ToContextID:     secondOccurrence.ContextID,
							ToTraceID:       secondOccurrence.TraceID,
							ToEventID:       secondOccurrence.EventID,
							Kind:            "ATOMICITY_VIOLATION",
							Resource:        firstWrite.Resource[:firstDot],
						})
					}
				}
			}
		}
	}

	for firstIndex, first := range program.ExecutionEvents {
		firstEvent := eventMap[first.EventID]
		for secondIndex := firstIndex + 1; secondIndex < len(program.ExecutionEvents); secondIndex++ {
			second := program.ExecutionEvents[secondIndex]
			if first.ExecutionID == second.ExecutionID {
				continue
			}
			secondEvent := eventMap[second.EventID]
			if firstEvent.Resource == "" || firstEvent.Resource != secondEvent.Resource ||
				(firstEvent.ProtectedBy != "" && firstEvent.ProtectedBy == secondEvent.ProtectedBy) ||
				(!isWriteOperation(firstEvent.Kind) && !isWriteOperation(secondEvent.Kind)) {
				continue
			}
			if eventsOrderedBefore(first, second, dependencies) || eventsOrderedBefore(second, first, dependencies) {
				continue
			}
			addDependency(Dependency{
				FromExecutionID: first.ExecutionID,
				FromContextID:   first.ContextID,
				FromTraceID:     first.TraceID,
				FromEventID:     first.EventID,
				ToExecutionID:   second.ExecutionID,
				ToContextID:     second.ContextID,
				ToTraceID:       second.TraceID,
				ToEventID:       second.EventID,
				Kind:            "SHARED_RESOURCE_CONFLICT",
				Resource:        firstEvent.Resource,
			})
		}
	}

	program.Dependencies = dependencies
}

func isLockAcquisition(kind string) bool {
	return kind == "MUTEX_Lock" || kind == "RW_MUTEX_Lock" || kind == "RW_MUTEX_RLock"
}

func lockAcquisitionsConflict(first, second string) bool {
	return !(first == "RW_MUTEX_RLock" && second == "RW_MUTEX_RLock")
}

func waitGroupAddPrecedesLaunch(
	launch GoroutineExecution,
	waitOccurrence ExecutionEvent,
	traces []ExecutionTrace,
	events map[int]Event,
	resource string,
) bool {
	for _, trace := range traces {
		if trace.ID != waitOccurrence.TraceID {
			continue
		}
		for _, occurrence := range trace.Events {
			addEvent := events[occurrence.EventID]
			if occurrence.Function == launch.Caller &&
				addEvent.Kind == "WAITGROUP_Add" &&
				addEvent.Resource == resource &&
				addEvent.SyncDeltaKnown && addEvent.SyncDelta > 0 &&
				addEvent.pos < token.Pos(launch.CallSite) {
				return true
			}
		}
	}
	return false
}
