package main

import "testing"

func TestFormatGeneratedTestRejectsMissingPackageClause(t *testing.T) {
	_, err := formatGeneratedTest("I1", "func TestGenerated(t *testing.T) {}", "scenario")
	if err == nil {
		t.Fatal("expected a function-only fragment to be rejected")
	}
}

func TestFormatGeneratedTestAcceptsCompletePackageFile(t *testing.T) {
	code := "package scenario\n\nimport \"testing\"\n\nfunc TestGenerated(t *testing.T) {}\n"
	formatted, err := formatGeneratedTest("I1", code, "scenario")
	if err != nil {
		t.Fatalf("expected complete Go test file to pass: %v", err)
	}
	if len(formatted) == 0 {
		t.Fatal("expected formatted test code")
	}
}

func testScheduleModel() StaticAnalysisModel {
	return StaticAnalysisModel{
		ExecutionEvents: []StaticExecutionEvent{
			{ExecutionID: "main", TraceID: "main#trace1", EventID: 1, Order: 0},
			{ExecutionID: "main", TraceID: "main#trace1", EventID: 2, Order: 1},
			{ExecutionID: "worker", TraceID: "worker#trace1", EventID: 3, Order: 0},
		},
		Dependencies: []StaticDependency{
			{FromExecutionID: "main", FromTraceID: "main#trace1", FromEventID: 1, ToExecutionID: "main", ToTraceID: "main#trace1", ToEventID: 2, Kind: "PROGRAM_ORDER"},
			{FromExecutionID: "main", FromTraceID: "main#trace1", FromEventID: 2, ToExecutionID: "worker", ToTraceID: "worker#trace1", ToEventID: 3, Kind: "CHANNEL_SYNCHRONIZATION"},
		},
	}
}

func TestValidateInterleavingsAcceptsTwoExecutableParticipants(t *testing.T) {
	plan := InterleavingPlan{Interleavings: []InterleavingCandidate{{
		ID: "I1",
		Steps: []PlanStep{
			{Order: 1, ExecutionID: "main", TraceID: "main#trace1", EventID: 1},
			{Order: 2, ExecutionID: "main", TraceID: "main#trace1", EventID: 2},
			{Order: 3, ExecutionID: "worker", TraceID: "worker#trace1", EventID: 3},
		},
	}}}

	validateInterleavings(&plan, testScheduleModel())
	if len(plan.Interleavings) != 1 || len(plan.RejectedInterleavings) != 0 {
		t.Fatalf("expected feasible schedule with two executions; accepted=%d rejected=%v", len(plan.Interleavings), plan.RejectedInterleavings)
	}
}

func TestValidateInterleavingsRejectsSingleExecution(t *testing.T) {
	plan := InterleavingPlan{Interleavings: []InterleavingCandidate{{
		ID:    "I1",
		Steps: []PlanStep{{Order: 1, ExecutionID: "main", TraceID: "main#trace1", EventID: 1}, {Order: 2, ExecutionID: "main", TraceID: "main#trace1", EventID: 2}},
	}}}

	validateInterleavings(&plan, testScheduleModel())
	if len(plan.Interleavings) != 0 || len(plan.RejectedInterleavings) != 1 {
		t.Fatalf("expected single-execution schedule to be rejected; accepted=%d rejected=%v", len(plan.Interleavings), plan.RejectedInterleavings)
	}
}

func TestValidateInterleavingsAllowsMoreThanTwoExecutions(t *testing.T) {
	model := StaticAnalysisModel{ExecutionEvents: []StaticExecutionEvent{
		{ExecutionID: "main", TraceID: "main#trace1", EventID: 1, Order: 0},
		{ExecutionID: "worker1", TraceID: "worker1#trace1", EventID: 2, Order: 0},
		{ExecutionID: "worker2", TraceID: "worker2#trace1", EventID: 3, Order: 0},
	}}
	plan := InterleavingPlan{Interleavings: []InterleavingCandidate{{
		ID: "I1",
		Steps: []PlanStep{
			{Order: 1, ExecutionID: "main", TraceID: "main#trace1", EventID: 1},
			{Order: 2, ExecutionID: "worker1", TraceID: "worker1#trace1", EventID: 2},
			{Order: 3, ExecutionID: "worker2", TraceID: "worker2#trace1", EventID: 3},
		},
	}}}

	validateInterleavings(&plan, model)
	if len(plan.Interleavings) != 1 || len(plan.RejectedInterleavings) != 0 {
		t.Fatalf("expected schedule with three executions to be accepted; accepted=%d rejected=%v", len(plan.Interleavings), plan.RejectedInterleavings)
	}
}

func TestValidateInterleavingsAllowsInferredReadWriteSubsteps(t *testing.T) {
	model := StaticAnalysisModel{
		ExecutionEvents: []StaticExecutionEvent{
			{ExecutionID: "main", TraceID: "main#trace1", EventID: 1, Order: 0},
			{ExecutionID: "worker", TraceID: "worker#trace1", EventID: 2, Order: 0},
		},
		Functions: []StaticFunction{{Events: []StaticEvent{
			{ID: 1, Kind: "READ_WRITE"},
			{ID: 2, Kind: "READ"},
		}}},
	}
	plan := InterleavingPlan{Interleavings: []InterleavingCandidate{{
		ID: "I1",
		Steps: []PlanStep{
			{Order: 1, ExecutionID: "main", TraceID: "main#trace1", EventID: 1, DerivedFromEventID: 1, Operation: "READ"},
			{Order: 2, ExecutionID: "worker", TraceID: "worker#trace1", EventID: 2, Operation: "READ"},
			{Order: 3, ExecutionID: "main", TraceID: "main#trace1", EventID: 1, DerivedFromEventID: 1, Operation: "WRITE"},
		},
	}}}

	validateInterleavings(&plan, model)
	if len(plan.Interleavings) != 1 || len(plan.RejectedInterleavings) != 0 {
		t.Fatalf("expected inferred READ then WRITE substeps to be accepted; accepted=%d rejected=%v", len(plan.Interleavings), plan.RejectedInterleavings)
	}
}

func TestValidateInterleavingsRejectsReversedReadWriteSubsteps(t *testing.T) {
	model := StaticAnalysisModel{
		ExecutionEvents: []StaticExecutionEvent{
			{ExecutionID: "main", TraceID: "main#trace1", EventID: 1, Order: 0},
			{ExecutionID: "worker", TraceID: "worker#trace1", EventID: 2, Order: 0},
		},
		Functions: []StaticFunction{{Events: []StaticEvent{{ID: 1, Kind: "READ_WRITE"}, {ID: 2, Kind: "READ"}}}},
	}
	plan := InterleavingPlan{Interleavings: []InterleavingCandidate{{
		ID: "I1",
		Steps: []PlanStep{
			{Order: 1, ExecutionID: "main", TraceID: "main#trace1", EventID: 1, DerivedFromEventID: 1, Operation: "WRITE"},
			{Order: 2, ExecutionID: "main", TraceID: "main#trace1", EventID: 1, DerivedFromEventID: 1, Operation: "READ"},
			{Order: 3, ExecutionID: "worker", TraceID: "worker#trace1", EventID: 2, Operation: "READ"},
		},
	}}}

	validateInterleavings(&plan, model)
	if len(plan.Interleavings) != 0 || len(plan.RejectedInterleavings) != 1 {
		t.Fatalf("expected inferred WRITE then READ substeps to be rejected; accepted=%d rejected=%v", len(plan.Interleavings), plan.RejectedInterleavings)
	}
}

func TestValidateInterleavingsRejectsReversedSynchronization(t *testing.T) {
	plan := InterleavingPlan{Interleavings: []InterleavingCandidate{{
		ID: "I1",
		Steps: []PlanStep{
			{Order: 1, ExecutionID: "main", TraceID: "main#trace1", EventID: 1},
			{Order: 2, ExecutionID: "worker", TraceID: "worker#trace1", EventID: 3},
			{Order: 3, ExecutionID: "main", TraceID: "main#trace1", EventID: 2},
		},
	}}}

	validateInterleavings(&plan, testScheduleModel())
	if len(plan.Interleavings) != 0 || len(plan.RejectedInterleavings) != 1 {
		t.Fatalf("expected schedule violating channel order to be rejected; accepted=%d rejected=%v", len(plan.Interleavings), plan.RejectedInterleavings)
	}
}
