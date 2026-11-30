package main

import (
	"go/token"
	"testing"
)

func TestWaitGroupOrderingRequiresAddBeforeLaunch(t *testing.T) {
	tests := []struct {
		name        string
		addInCaller bool
		wantBarrier bool
	}{
		{name: "add before launch", addInCaller: true, wantBarrier: true},
		{name: "add inside launched goroutine", addInCaller: false, wantBarrier: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			callerEvents := []Event{{
				ID: 2, Function: "Run", Kind: "WAITGROUP_Wait", Resource: "wg", pos: 30,
			}}
			rootTraceEvents := []ExecutionEvent{{
				ExecutionID: "entry_Run", ContextID: "entry_Run", TraceID: "root", Order: 0, Function: "Run", EventID: 2,
			}}
			workerEvents := []Event{{
				ID: 3, Function: "Worker", Kind: "WAITGROUP_Done", Resource: "wg", SyncDelta: -1, SyncDeltaKnown: true, pos: 40,
			}}
			workerTraceEvents := []ExecutionEvent{{
				ExecutionID: "goroutine1", ContextID: "goroutine1@10", TraceID: "worker", Order: 0, Function: "Worker", EventID: 3,
			}}

			if test.addInCaller {
				callerEvents = append(callerEvents, Event{
					ID: 1, Function: "Run", Kind: "WAITGROUP_Add", Resource: "wg", SyncDelta: 1, SyncDeltaKnown: true, pos: 5,
				})
				rootTraceEvents = append([]ExecutionEvent{{
					ExecutionID: "entry_Run", ContextID: "entry_Run", TraceID: "root", Order: 0, Function: "Run", EventID: 1,
				}}, rootTraceEvents...)
				rootTraceEvents[1].Order = 1
			} else {
				workerEvents = append(workerEvents, Event{
					ID: 1, Function: "Worker", Kind: "WAITGROUP_Add", Resource: "wg", SyncDelta: 1, SyncDeltaKnown: true, pos: 20,
				})
				workerTraceEvents = append([]ExecutionEvent{{
					ExecutionID: "goroutine1", ContextID: "goroutine1@10", TraceID: "worker", Order: 0, Function: "Worker", EventID: 1,
				}}, workerTraceEvents...)
				workerTraceEvents[1].Order = 1
			}

			program := ProgramModel{
				Functions: []FunctionModel{
					{Name: "Run", Events: callerEvents},
					{Name: "Worker", Events: workerEvents},
				},
				GoroutineLaunches:   []GoroutineLaunch{{Caller: "Run", Target: "Worker", CallSite: 10}},
				GoroutineExecutions: []GoroutineExecution{{ID: "goroutine1", Kind: "GOROUTINE", Caller: "Run", Entry: "Worker", CallSite: 10}},
				ExecutionTraces: []ExecutionTrace{
					{ID: "root", ExecutionID: "entry_Run", Events: rootTraceEvents},
					{ID: "worker", ExecutionID: "goroutine1", Events: workerTraceEvents},
				},
				ExecutionEvents: append(rootTraceEvents, workerTraceEvents...),
			}

			// Keep positions explicit in this synthetic model, matching source positions.
			program.Functions[0].Events[0].pos = token.Pos(30)
			analyzeDependencies(&program)

			foundBarrier := false
			for _, dependency := range program.Dependencies {
				if dependency.Kind == "WAITGROUP_SYNCHRONIZATION" {
					foundBarrier = true
				}
			}
			if foundBarrier != test.wantBarrier {
				t.Fatalf("WAITGROUP_SYNCHRONIZATION present = %v, want %v; dependencies: %+v", foundBarrier, test.wantBarrier, program.Dependencies)
			}
		})
	}
}
