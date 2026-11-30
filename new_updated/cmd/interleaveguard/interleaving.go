package main

import (
	"sort"
	"strconv"
)

const (
	maxInterleavings        = 64
	maxConcurrentExecutions = 4
	maxScheduleEvents       = 64
)

type Counterexample struct {
	Kind          string           `json:"kind"`
	Resource      string           `json:"resource,omitempty"`
	FromEventID   int              `json:"from_event_id,omitempty"`
	ToEventID     int              `json:"to_event_id,omitempty"`
	Events        []ExecutionEvent `json:"events"`
	BlockedEvents []ExecutionEvent `json:"blocked_events,omitempty"`
}

type InterleavingSummary struct {
	SchedulesExplored int              `json:"schedules_explored"`
	Limit             int              `json:"limit"`
	Truncated         bool             `json:"truncated,omitempty"`
	Counterexamples   []Counterexample `json:"counterexamples,omitempty"`
}

type lockState struct {
	writer  string
	readers map[string]int
}

func occurrenceKey(event ExecutionEvent) string {
	return event.ExecutionID + "|" + event.ContextID + "|" + event.TraceID + "|" + strconv.Itoa(event.EventID)
}

func dependencyMatches(dependency Dependency, event ExecutionEvent, target bool) bool {
	if target {
		return dependency.ToExecutionID == event.ExecutionID &&
			dependency.ToContextID == event.ContextID &&
			dependency.ToTraceID == event.TraceID &&
			dependency.ToEventID == event.EventID
	}
	return dependency.FromExecutionID == event.ExecutionID &&
		dependency.FromContextID == event.ContextID &&
		dependency.FromTraceID == event.TraceID &&
		dependency.FromEventID == event.EventID
}

func lockAvailable(kind string, executionID, resource string, locks map[string]*lockState) bool {
	state := locks[resource]
	if state == nil {
		return true
	}
	if kind == "RW_MUTEX_RLock" {
		return state.writer == ""
	}
	return state.writer == "" && len(state.readers) == 0
}

func updateLockState(kind, executionID, resource string, locks map[string]*lockState) {
	state := locks[resource]
	if state == nil {
		state = &lockState{readers: make(map[string]int)}
		locks[resource] = state
	}
	switch kind {
	case "MUTEX_Lock", "RW_MUTEX_Lock":
		state.writer = executionID
	case "RW_MUTEX_RLock":
		state.readers[executionID]++
	case "MUTEX_Unlock", "RW_MUTEX_Unlock":
		if state.writer == executionID {
			state.writer = ""
		}
	case "RW_MUTEX_RUnlock":
		if state.readers[executionID] > 1 {
			state.readers[executionID]--
		} else {
			delete(state.readers, executionID)
		}
	}
	if state.writer == "" && len(state.readers) == 0 {
		delete(locks, resource)
	}
}

func exploreInterleavings(program *ProgramModel, limit int) InterleavingSummary {
	if limit <= 0 {
		limit = maxInterleavings
	}
	summary := InterleavingSummary{Limit: limit}
	tracesByExecution := make(map[string][]ExecutionTrace)
	for _, trace := range program.ExecutionTraces {
		tracesByExecution[trace.ExecutionID] = append(tracesByExecution[trace.ExecutionID], trace)
	}
	executionIDs := make([]string, 0, len(tracesByExecution))
	for executionID := range tracesByExecution {
		executionIDs = append(executionIDs, executionID)
	}
	sort.Strings(executionIDs)
	if len(executionIDs) > maxConcurrentExecutions {
		executionIDs = prioritizeExecutions(executionIDs, program.Dependencies, maxConcurrentExecutions)
		summary.Truncated = true
	}

	selected := make([]ExecutionTrace, 0, len(executionIDs))
	var chooseTraces func(int)
	chooseTraces = func(index int) {
		if summary.SchedulesExplored >= limit {
			summary.Truncated = true
			return
		}
		if index == len(executionIDs) {
			exploreTraceCombination(selected, program, &summary)
			return
		}
		for _, trace := range tracesByExecution[executionIDs[index]] {
			selected = append(selected, trace)
			chooseTraces(index + 1)
			selected = selected[:len(selected)-1]
			if summary.SchedulesExplored >= limit {
				summary.Truncated = true
				return
			}
		}
	}
	chooseTraces(0)
	return summary
}

func prioritizeExecutions(executionIDs []string, dependencies []Dependency, limit int) []string {
	type rankedExecution struct {
		id    string
		score int
	}
	scores := make(map[string]int, len(executionIDs))
	for _, dependency := range dependencies {
		switch dependency.Kind {
		case "SHARED_RESOURCE_CONFLICT", "ATOMICITY_VIOLATION", "MUTEX_EXCLUSION", "CHANNEL_SYNCHRONIZATION", "WAITGROUP_SYNCHRONIZATION":
			scores[dependency.FromExecutionID]++
			scores[dependency.ToExecutionID]++
		}
	}
	ranked := make([]rankedExecution, 0, len(executionIDs))
	for _, id := range executionIDs {
		ranked = append(ranked, rankedExecution{id: id, score: scores[id]})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].id < ranked[j].id
		}
		return ranked[i].score > ranked[j].score
	})
	if limit > len(ranked) {
		limit = len(ranked)
	}
	selected := make([]string, 0, limit)
	for _, candidate := range ranked[:limit] {
		selected = append(selected, candidate.id)
	}
	sort.Strings(selected)
	return selected
}

func exploreTraceCombination(traces []ExecutionTrace, program *ProgramModel, summary *InterleavingSummary) {
	selectedTraceIDs := make(map[string]bool)
	for _, trace := range traces {
		selectedTraceIDs[trace.ID] = true
	}
	var constraints []Dependency
	for _, dependency := range program.Dependencies {
		if dependency.Kind != "CHANNEL_SYNCHRONIZATION" && dependency.Kind != "WAITGROUP_SYNCHRONIZATION" {
			continue
		}
		if selectedTraceIDs[dependency.FromTraceID] && selectedTraceIDs[dependency.ToTraceID] {
			constraints = append(constraints, dependency)
		}
	}

	events := make(map[int]Event)
	for _, function := range program.Functions {
		for _, event := range function.Events {
			events[event.ID] = event
		}
	}
	detectChannelDeadlocks(traces, events, summary)

	indices := make([]int, len(traces))
	completed := make(map[string]bool)
	locks := make(map[string]*lockState)
	var schedule []ExecutionEvent
	var visit func()
	visit = func() {
		if summary.SchedulesExplored >= summary.Limit {
			summary.Truncated = true
			return
		}
		if len(schedule) >= maxScheduleEvents {
			summary.SchedulesExplored++
			summary.Truncated = true
			collectScheduleFindings(schedule, program.Dependencies, summary)
			return
		}
		done := true
		for index, trace := range traces {
			if indices[index] < len(trace.Events) {
				done = false
				break
			}
		}
		if done {
			summary.SchedulesExplored++
			collectScheduleFindings(schedule, program.Dependencies, summary)
			return
		}

		progressed := false
		for index, trace := range traces {
			if indices[index] >= len(trace.Events) {
				continue
			}
			candidate := trace.Events[indices[index]]
			blocked := false
			for _, dependency := range constraints {
				if dependencyMatches(dependency, candidate, true) &&
					!completed[occurrenceKey(ExecutionEvent{
						ExecutionID: dependency.FromExecutionID,
						ContextID:   dependency.FromContextID,
						TraceID:     dependency.FromTraceID,
						EventID:     dependency.FromEventID,
					})] {
					blocked = true
					break
				}
			}
			operation := events[candidate.EventID]
			if !blocked && isLockAcquisition(operation.Kind) && !lockAvailable(operation.Kind, candidate.ExecutionID, operation.Resource, locks) {
				blocked = true
			}
			if blocked {
				continue
			}

			progressed = true
			previousLocks := copyLocks(locks)
			if isLockAcquisition(operation.Kind) || isLockRelease(operation.Kind) {
				updateLockState(operation.Kind, candidate.ExecutionID, operation.Resource, locks)
			}
			key := occurrenceKey(candidate)
			completed[key] = true
			indices[index]++
			schedule = append(schedule, candidate)
			visit()
			schedule = schedule[:len(schedule)-1]
			indices[index]--
			delete(completed, key)
			locks = previousLocks
			if summary.SchedulesExplored >= summary.Limit {
				return
			}
		}
		if !progressed {
			summary.SchedulesExplored++
			collectScheduleFindings(schedule, program.Dependencies, summary)
			blocked := make([]ExecutionEvent, 0, len(traces))
			for index, trace := range traces {
				if indices[index] < len(trace.Events) {
					blocked = append(blocked, trace.Events[indices[index]])
				}
			}
			addCounterexample(summary, Counterexample{
				Kind:          "DEADLOCK",
				Events:        append([]ExecutionEvent(nil), schedule...),
				BlockedEvents: blocked,
			})
		}
	}
	visit()
}

func detectChannelDeadlocks(traces []ExecutionTrace, events map[int]Event, summary *InterleavingSummary) {
	channelEvents := make(map[string]map[int]bool)
	for _, trace := range traces {
		for _, occurrence := range trace.Events {
			event := events[occurrence.EventID]
			if isChannelEvent(event.Kind) {
				if channelEvents[event.Function] == nil {
					channelEvents[event.Function] = make(map[int]bool)
				}
				channelEvents[event.Function][event.ID] = true
			}
		}
	}
	for _, trace := range traces {
		for _, occurrence := range trace.Events {
			send := events[occurrence.EventID]
			// A lone send in a function cannot rendezvous with a local receive.
			// For functions with other channel operations, the caller may supply
			// the matching operation outside the analyzed source.
			if send.Kind != "CHANNEL_SEND" || send.Resource == "" || len(channelEvents[send.Function]) != 1 {
				continue
			}
			matched := false
			for _, otherTrace := range traces {
				if otherTrace.ExecutionID == trace.ExecutionID {
					continue
				}
				for _, otherOccurrence := range otherTrace.Events {
					other := events[otherOccurrence.EventID]
					if other.Resource == send.Resource && (other.Kind == "CHANNEL_RECEIVE" || other.Kind == "CHANNEL_CLOSE") {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				addCounterexample(summary, Counterexample{
					Kind:          "DEADLOCK",
					Events:        []ExecutionEvent{occurrence},
					BlockedEvents: []ExecutionEvent{occurrence},
				})
			}
		}
	}

	for firstIndex, firstTrace := range traces {
		for secondIndex := firstIndex + 1; secondIndex < len(traces); secondIndex++ {
			secondTrace := traces[secondIndex]
			for _, firstSendOccurrence := range firstTrace.Events {
				firstSend := events[firstSendOccurrence.EventID]
				if firstSend.Kind != "CHANNEL_SEND" {
					continue
				}
				for _, secondSendOccurrence := range secondTrace.Events {
					secondSend := events[secondSendOccurrence.EventID]
					if secondSend.Kind != "CHANNEL_SEND" {
						continue
					}
					firstReceiveIndex := matchingChannelEventIndex(secondTrace.Events, events, firstSend.Resource, "CHANNEL_RECEIVE")
					secondReceiveIndex := matchingChannelEventIndex(firstTrace.Events, events, secondSend.Resource, "CHANNEL_RECEIVE")
					if firstReceiveIndex < 0 || secondReceiveIndex < 0 ||
						firstReceiveIndex <= secondSendOccurrence.Order || secondReceiveIndex <= firstSendOccurrence.Order {
						continue
					}
					addCounterexample(summary, Counterexample{
						Kind:          "DEADLOCK",
						Events:        []ExecutionEvent{firstSendOccurrence, secondSendOccurrence},
						BlockedEvents: []ExecutionEvent{secondTrace.Events[firstReceiveIndex], firstTrace.Events[secondReceiveIndex]},
					})
				}
			}
		}
	}
}

func matchingChannelEventIndex(trace []ExecutionEvent, events map[int]Event, resource, kind string) int {
	for index, occurrence := range trace {
		event := events[occurrence.EventID]
		if event.Resource == resource && event.Kind == kind {
			return index
		}
	}
	return -1
}

func copyLocks(source map[string]*lockState) map[string]*lockState {
	copy := make(map[string]*lockState, len(source))
	for resource, state := range source {
		clone := &lockState{writer: state.writer, readers: make(map[string]int, len(state.readers))}
		for reader, count := range state.readers {
			clone.readers[reader] = count
		}
		copy[resource] = clone
	}
	return copy
}

func isLockRelease(kind string) bool {
	return kind == "MUTEX_Unlock" || kind == "RW_MUTEX_Unlock" || kind == "RW_MUTEX_RUnlock"
}

func collectScheduleFindings(schedule []ExecutionEvent, dependencies []Dependency, summary *InterleavingSummary) {
	positions := make(map[string]int, len(schedule))
	for index, event := range schedule {
		positions[occurrenceKey(event)] = index
	}
	for _, dependency := range dependencies {
		kind := ""
		switch dependency.Kind {
		case "SHARED_RESOURCE_CONFLICT":
			kind = "DATA_RACE"
		case "ATOMICITY_VIOLATION":
			kind = "ATOMICITY_VIOLATION"
		default:
			continue
		}
		from := ExecutionEvent{ExecutionID: dependency.FromExecutionID, ContextID: dependency.FromContextID, TraceID: dependency.FromTraceID, EventID: dependency.FromEventID}
		to := ExecutionEvent{ExecutionID: dependency.ToExecutionID, ContextID: dependency.ToContextID, TraceID: dependency.ToTraceID, EventID: dependency.ToEventID}
		fromIndex, fromExists := positions[occurrenceKey(from)]
		toIndex, toExists := positions[occurrenceKey(to)]
		if !fromExists || !toExists {
			continue
		}
		start, end := fromIndex, toIndex
		if start > end {
			start, end = end, start
		}
		addCounterexample(summary, Counterexample{
			Kind:        kind,
			Resource:    dependency.Resource,
			FromEventID: dependency.FromEventID,
			ToEventID:   dependency.ToEventID,
			Events:      append([]ExecutionEvent(nil), schedule[start:end+1]...),
		})
	}
}

func addCounterexample(summary *InterleavingSummary, candidate Counterexample) {
	for _, existing := range summary.Counterexamples {
		if existing.Kind == candidate.Kind && existing.Resource == candidate.Resource &&
			existing.FromEventID == candidate.FromEventID && existing.ToEventID == candidate.ToEventID &&
			existing.Kind != "DEADLOCK" {
			return
		}
		if candidate.Kind == "DEADLOCK" && existing.Kind == "DEADLOCK" {
			return
		}
	}
	if len(summary.Counterexamples) < 32 {
		summary.Counterexamples = append(summary.Counterexamples, candidate)
	}
}
