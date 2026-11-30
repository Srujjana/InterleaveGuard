package main

import "testing"

func TestInterleaverPrioritizesConflictingExecutions(t *testing.T) {
	selected := prioritizeExecutions([]string{"worker1", "worker2", "worker3", "worker4", "worker5"}, []Dependency{{
		FromExecutionID: "worker4",
		ToExecutionID:   "worker5",
		Kind:            "SHARED_RESOURCE_CONFLICT",
	}}, 2)
	if len(selected) != 2 || selected[0] != "worker4" || selected[1] != "worker5" {
		t.Fatalf("expected conflicting executions to be prioritized, got %v", selected)
	}
}

func TestInterleaverRespectsChannelOrdering(t *testing.T) {
	first := ExecutionEvent{ExecutionID: "main", ContextID: "main", TraceID: "main#1", Order: 0, Function: "main", EventID: 1}
	second := ExecutionEvent{ExecutionID: "goroutine1", ContextID: "goroutine1", TraceID: "goroutine1#1", Order: 0, Function: "worker", EventID: 2}
	program := ProgramModel{
		ExecutionTraces: []ExecutionTrace{
			{ID: first.TraceID, ExecutionID: first.ExecutionID, Events: []ExecutionEvent{first}},
			{ID: second.TraceID, ExecutionID: second.ExecutionID, Events: []ExecutionEvent{second}},
		},
		Dependencies: []Dependency{{
			FromExecutionID: first.ExecutionID,
			FromContextID:   first.ContextID,
			FromTraceID:     first.TraceID,
			FromEventID:     first.EventID,
			ToExecutionID:   second.ExecutionID,
			ToContextID:     second.ContextID,
			ToTraceID:       second.TraceID,
			ToEventID:       second.EventID,
			Kind:            "CHANNEL_SYNCHRONIZATION",
		}},
	}

	result := exploreInterleavings(&program, 10)
	if result.SchedulesExplored != 1 {
		t.Fatalf("expected one dependency-respecting schedule, got %d", result.SchedulesExplored)
	}
	if result.Truncated {
		t.Fatal("small schedule should not be truncated")
	}
}

func TestInterleaverFindsOppositeLockOrderDeadlock(t *testing.T) {
	makeEvent := func(executionID, traceID string, order, id int, kind, resource string) ExecutionEvent {
		return ExecutionEvent{
			ExecutionID: executionID,
			ContextID:   executionID,
			TraceID:     traceID,
			Order:       order,
			Function:    executionID,
			EventID:     id,
		}
	}

	mainTrace := ExecutionTrace{ID: "main#1", ExecutionID: "main", Events: []ExecutionEvent{
		makeEvent("main", "main#1", 0, 1, "MUTEX_Lock", "lockA"),
		makeEvent("main", "main#1", 1, 2, "MUTEX_Lock", "lockB"),
		makeEvent("main", "main#1", 2, 3, "MUTEX_Unlock", "lockB"),
		makeEvent("main", "main#1", 3, 4, "MUTEX_Unlock", "lockA"),
	}}
	workerTrace := ExecutionTrace{ID: "worker#1", ExecutionID: "worker", Events: []ExecutionEvent{
		makeEvent("worker", "worker#1", 0, 5, "MUTEX_Lock", "lockB"),
		makeEvent("worker", "worker#1", 1, 6, "MUTEX_Lock", "lockA"),
		makeEvent("worker", "worker#1", 2, 7, "MUTEX_Unlock", "lockA"),
		makeEvent("worker", "worker#1", 3, 8, "MUTEX_Unlock", "lockB"),
	}}
	program := ProgramModel{
		Functions: []FunctionModel{
			{Name: "main", Events: []Event{
				{ID: 1, Kind: "MUTEX_Lock", Resource: "lockA"},
				{ID: 2, Kind: "MUTEX_Lock", Resource: "lockB"},
				{ID: 3, Kind: "MUTEX_Unlock", Resource: "lockB"},
				{ID: 4, Kind: "MUTEX_Unlock", Resource: "lockA"},
			}},
			{Name: "worker", Events: []Event{
				{ID: 5, Kind: "MUTEX_Lock", Resource: "lockB"},
				{ID: 6, Kind: "MUTEX_Lock", Resource: "lockA"},
				{ID: 7, Kind: "MUTEX_Unlock", Resource: "lockA"},
				{ID: 8, Kind: "MUTEX_Unlock", Resource: "lockB"},
			}},
		},
		ExecutionTraces: []ExecutionTrace{mainTrace, workerTrace},
	}

	result := exploreInterleavings(&program, 20)
	for _, counterexample := range result.Counterexamples {
		if counterexample.Kind == "DEADLOCK" {
			return
		}
	}
	t.Fatalf("expected a deadlock counterexample; explored %d schedules", result.SchedulesExplored)
}
