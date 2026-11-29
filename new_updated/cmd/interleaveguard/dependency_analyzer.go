package main

import (
	"go/token"
	"sort"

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
	fromExecutionID string,
	fromID int,
	toExecutionID string,
	toID int,
	dependencies []Dependency,
	executionEvents []ExecutionEvent,
) bool {
	type eventOccurrence struct {
		ExecutionID string
		EventID     int
	}

	from := eventOccurrence{fromExecutionID, fromID}
	target := eventOccurrence{toExecutionID, toID}

	if from == target {
		return false
	}

	graph := make(map[eventOccurrence][]eventOccurrence)

	// Record which static events occur in each execution.
	eventsByExecution := make(map[string]map[int]bool)

	for _, occurrence := range executionEvents {
		if eventsByExecution[occurrence.ExecutionID] == nil {
			eventsByExecution[occurrence.ExecutionID] = make(map[int]bool)
		}
		eventsByExecution[occurrence.ExecutionID][occurrence.EventID] = true
	}

	for _, dependency := range dependencies {
		switch dependency.Kind {
		case "PROGRAM_ORDER":
			// Program order applies separately within each execution.
			for executionID, eventIDs := range eventsByExecution {
				if eventIDs[dependency.FromEventID] &&
					eventIDs[dependency.ToEventID] {
					fromNode := eventOccurrence{
						ExecutionID: executionID,
						EventID:     dependency.FromEventID,
					}
					toNode := eventOccurrence{
						ExecutionID: executionID,
						EventID:     dependency.ToEventID,
					}
					graph[fromNode] = append(graph[fromNode], toNode)
				}
			}

		case "CHANNEL_SYNCHRONIZATION":
			// Channel synchronization can connect different executions.
			fromNode := eventOccurrence{
				ExecutionID: dependency.FromExecutionID,
				EventID:     dependency.FromEventID,
			}
			toNode := eventOccurrence{
				ExecutionID: dependency.ToExecutionID,
				EventID:     dependency.ToEventID,
			}
			graph[fromNode] = append(graph[fromNode], toNode)
		}
	}

	visited := make(map[eventOccurrence]bool)
	stack := []eventOccurrence{from}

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

	// Compare events within each function.
	// Source order establishes program-order relationships.
	// Generate program-order dependencies using control flow.
	for _, function := range program.Functions {
		dependencies = append(
			dependencies,
			buildProgramOrderDependencies(function)...,
		)
	}

	// Identify function pairs that may execute concurrently,
	// including functions indirectly reachable from goroutine targets.
	concurrentPairs := buildConcurrentFunctionPairs(program)
	// Detect check-then-act atomicity violations.
	for _, function := range program.Functions {

		// The function must be capable of executing concurrently with itself.
		if !concurrentPairs[function.Name][function.Name] {
			continue
		}

		for _, readEvent := range function.Events {

			if readEvent.Kind != "READ" ||
				readEvent.Resource == "" ||
				readEvent.ProtectedBy == "" {
				continue
			}

			for _, writeEvent := range function.Events {

				if !isWriteOperation(writeEvent.Kind) ||
					writeEvent.Resource != readEvent.Resource ||
					writeEvent.ProtectedBy != readEvent.ProtectedBy ||
					writeEvent.Line <= readEvent.Line {
					continue
				}

				readSection := findCriticalSection(
					readEvent,
					function.CriticalSections,
				)

				writeSection := findCriticalSection(
					writeEvent,
					function.CriticalSections,
				)

				// The read and write must belong to different
				// critical sections protected by the same lock.
				if readSection == -1 ||
					writeSection == -1 ||
					readSection == writeSection {
					continue
				}
				for _, readOccurrence := range program.ExecutionEvents {
					if readOccurrence.Function != function.Name ||
						readOccurrence.EventID != readEvent.ID {
						continue
					}

					for _, writeOccurrence := range program.ExecutionEvents {
						if writeOccurrence.Function != function.Name ||
							writeOccurrence.EventID != writeEvent.ID {
							continue
						}

						// The read and write must belong to different executions.
						if readOccurrence.ExecutionID == writeOccurrence.ExecutionID {
							continue
						}

						dependencies = append(dependencies, Dependency{
							FromExecutionID: readOccurrence.ExecutionID,
							FromEventID:     readEvent.ID,
							ToExecutionID:   writeOccurrence.ExecutionID,
							ToEventID:       writeEvent.ID,
							Kind:            "ATOMICITY_VIOLATION",
							Resource:        readEvent.Resource,
						})
					}
				}
				// dependencies = append(dependencies, Dependency{
				// 	FromEventID: readEvent.ID,
				// 	ToEventID:   writeEvent.ID,
				// 	Kind:        "ATOMICITY_VIOLATION",
				// 	Resource:    readEvent.Resource,
				// })
			}
		}
	}
	// Build a lookup for static events.
	eventMap := make(map[int]Event)

	for _, function := range program.Functions {
		for _, event := range function.Events {
			eventMap[event.ID] = event
		}
	}

	// Identify channel synchronization between different execution instances.
	for i := 0; i < len(program.ExecutionEvents); i++ {
		occurrenceA := program.ExecutionEvents[i]
		eventA := eventMap[occurrenceA.EventID]

		for j := i + 1; j < len(program.ExecutionEvents); j++ {
			occurrenceB := program.ExecutionEvents[j]

			// Ignore occurrences within the same execution.
			if occurrenceA.ExecutionID == occurrenceB.ExecutionID {
				continue
			}

			eventB := eventMap[occurrenceB.EventID]

			if !channelSynchronizes(eventA, eventB) &&
				!channelSynchronizes(eventB, eventA) {
				continue
			}

			fromExecutionID := occurrenceA.ExecutionID
			toExecutionID := occurrenceB.ExecutionID
			fromEventID := eventA.ID
			toEventID := eventB.ID

			// Send or close happens before the matching receive.
			if eventB.Kind == "CHANNEL_SEND" ||
				eventB.Kind == "CHANNEL_CLOSE" {
				fromExecutionID, toExecutionID =
					toExecutionID, fromExecutionID
				fromEventID, toEventID =
					toEventID, fromEventID
			}

			dependencies = append(dependencies, Dependency{
				FromExecutionID: fromExecutionID,
				FromEventID:     fromEventID,
				ToExecutionID:   toExecutionID,
				ToEventID:       toEventID,
				Kind:            "CHANNEL_SYNCHRONIZATION",
				Resource:        eventA.Resource,
			})
		}
	}

	// Compare events between potentially concurrent functions.
	// Compare event occurrences from different execution instances.

	for _, function := range program.Functions {
		for _, event := range function.Events {
			eventMap[event.ID] = event
		}
	}

	for i := 0; i < len(program.ExecutionEvents); i++ {
		occurrenceA := program.ExecutionEvents[i]
		eventA := eventMap[occurrenceA.EventID]

		for j := i + 1; j < len(program.ExecutionEvents); j++ {
			occurrenceB := program.ExecutionEvents[j]

			// Only compare different execution instances.
			if occurrenceA.ExecutionID == occurrenceB.ExecutionID {
				continue
			}

			eventB := eventMap[occurrenceB.EventID]

			if eventA.Resource == "" ||
				eventA.Resource != eventB.Resource {
				continue
			}

			// Same mutex protection prevents a data race.
			if eventA.ProtectedBy != "" &&
				eventA.ProtectedBy == eventB.ProtectedBy {
				continue
			}

			if !isWriteOperation(eventA.Kind) &&
				!isWriteOperation(eventB.Kind) {
				continue
			}
			// Skip accesses that are already ordered by happens-before.
			if eventsOrderedBefore(
				occurrenceA.ExecutionID,
				eventA.ID,
				occurrenceB.ExecutionID,
				eventB.ID,
				dependencies,
				program.ExecutionEvents,
			) || eventsOrderedBefore(
				occurrenceB.ExecutionID,
				eventB.ID,
				occurrenceA.ExecutionID,
				eventA.ID,
				dependencies,
				program.ExecutionEvents,
			) {
				continue
			}
			dependencies = append(dependencies, Dependency{
				FromExecutionID: occurrenceA.ExecutionID,
				FromEventID:     eventA.ID,
				ToExecutionID:   occurrenceB.ExecutionID,
				ToEventID:       eventB.ID,
				Kind:            "SHARED_RESOURCE_CONFLICT",
				Resource:        eventA.Resource,
			})
		}
	}

	program.Dependencies = dependencies
}
