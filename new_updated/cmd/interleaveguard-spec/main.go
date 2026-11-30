package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Temperature float64   `json:"temperature"`
}

type ChatResponse struct {
	Choices []struct {
		Message Message `json:"message"`
	} `json:"choices"`
}

type InterleavingPlan struct { //This tells Go which parts of Gemini's JSON we need to extract.
	Specifications        []CandidateSpecification `json:"specifications"`
	Interleavings         []InterleavingCandidate  `json:"interleavings"`
	RejectedInterleavings []string                 `json:"rejected_interleavings,omitempty"`
}

type InterleavingCandidate struct {
	ID                  string     `json:"id"`
	BugCategory         string     `json:"bug_category"`
	TargetFunctions     []string   `json:"target_functions"`
	SharedResources     []string   `json:"shared_resources"`
	Steps               []PlanStep `json:"steps"`
	OrderingConstraints []string   `json:"ordering_constraints"`
	Explanation         string     `json:"explanation"`
	TestPlan            struct {
		TestFileName            string   `json:"test_file_name"`
		InstrumentationRequired bool     `json:"instrumentation_required"`
		InstrumentationPoints   []string `json:"instrumentation_points"`
		TestCode                string   `json:"test_code"`
		TestType                string   `json:"test_type"`
		ExpectedResult          string   `json:"expected_result"`
		ValidationCommand       string   `json:"validation_command"`
	} `json:"test_plan"`
	Limitations []string `json:"limitations"`
}

type PlanStep struct {
	Order              int    `json:"order"`
	Goroutine          string `json:"goroutine"`
	ExecutionID        string `json:"execution_id"`
	TraceID            string `json:"trace_id"`
	Function           string `json:"function"`
	Operation          string `json:"operation"`
	Resource           string `json:"resource"`
	EventID            int    `json:"event_id"`
	DerivedFromEventID int    `json:"derived_from_event_id,omitempty"`
	SourceLine         int    `json:"source_line"`
}

type generatedTestFile struct {
	Name   string
	Source []byte
}

type StaticAnalysisModel struct {
	ExecutionEvents []StaticExecutionEvent `json:"execution_events"`
	Dependencies    []StaticDependency     `json:"dependencies"`
	Functions       []StaticFunction       `json:"functions"`
}

type StaticFunction struct {
	Events []StaticEvent `json:"events"`
}

type StaticEvent struct {
	ID   int    `json:"id"`
	Kind string `json:"kind"`
}

type StaticExecutionEvent struct {
	ExecutionID string `json:"execution_id"`
	TraceID     string `json:"trace_id"`
	EventID     int    `json:"event_id"`
	Order       int    `json:"order"`
}

type StaticDependency struct {
	FromExecutionID string `json:"from_execution_id"`
	FromTraceID     string `json:"from_trace_id"`
	FromEventID     int    `json:"from_event_id"`
	ToExecutionID   string `json:"to_execution_id"`
	ToTraceID       string `json:"to_trace_id"`
	ToEventID       int    `json:"to_event_id"`
	Kind            string `json:"kind"`
}

type planOccurrence struct {
	ExecutionID string
	TraceID     string
	EventID     int
}

const (
	maxInterleavingExecutions = 4
	maxInterleavingSteps      = 16
	maxProposedInterleavings  = 8
)

type CandidateSpecification struct {
	Function                    string   `json:"function"`
	Preconditions               []string `json:"preconditions"`
	Postconditions              []string `json:"postconditions"`
	SharedStateInvariants       []string `json:"shared_state_invariants"`
	SynchronizationRequirements []string `json:"synchronization_requirements"`
	AtomicityExpectations       []string `json:"atomicity_expectations"`
	Evidence                    []string `json:"evidence"`
	Uncertainties               []string `json:"uncertainties"`
}

func validateInterleavings(plan *InterleavingPlan, model StaticAnalysisModel) {
	validOccurrences := make(map[planOccurrence]int)
	for _, occurrence := range model.ExecutionEvents {
		validOccurrences[planOccurrence{occurrence.ExecutionID, occurrence.TraceID, occurrence.EventID}] = occurrence.Order
	}
	eventKinds := make(map[int]string)
	for _, function := range model.Functions {
		for _, event := range function.Events {
			eventKinds[event.ID] = event.Kind
		}
	}

	accepted := make([]InterleavingCandidate, 0, len(plan.Interleavings))
	var rejected []string
	for candidateIndex, candidate := range plan.Interleavings {
		reason := ""
		if len(candidate.Steps) < 2 {
			reason = "fewer than two scheduled events"
		} else if len(candidate.Steps) > maxInterleavingSteps {
			reason = fmt.Sprintf("schedule exceeds the %d-event bound", maxInterleavingSteps)
		} else if candidateIndex >= maxProposedInterleavings {
			reason = fmt.Sprintf("proposal exceeds the %d-schedule bound", maxProposedInterleavings)
		}

		steps := append([]PlanStep(nil), candidate.Steps...)
		sort.SliceStable(steps, func(i, j int) bool { return steps[i].Order < steps[j].Order })
		participants := make(map[string]bool)
		firstPositions := make(map[planOccurrence]int)
		lastPositions := make(map[planOccurrence]int)
		lastTraceStep := make(map[string]PlanStep)
		lastTraceOrder := make(map[string]int)
		for index, step := range steps {
			if reason != "" {
				break
			}
			if index > 0 && step.Order <= steps[index-1].Order {
				reason = "steps do not have a unique increasing schedule order"
				break
			}
			if step.ExecutionID == "" || step.TraceID == "" || step.EventID == 0 {
				reason = "a step is missing execution_id, trace_id, or event_id"
				break
			}
			occurrence := planOccurrence{step.ExecutionID, step.TraceID, step.EventID}
			traceOrder, exists := validOccurrences[occurrence]
			if !exists {
				reason = fmt.Sprintf("event %d is not present in execution %q trace %q", step.EventID, step.ExecutionID, step.TraceID)
				break
			}
			traceKey := step.ExecutionID + "|" + step.TraceID
			if previous, exists := lastTraceOrder[traceKey]; exists {
				if traceOrder < previous {
					reason = "steps reverse program order within an execution trace"
					break
				}
				if traceOrder == previous {
					previousStep := lastTraceStep[traceKey]
					isInferredReadWrite := eventKinds[step.EventID] == "READ_WRITE" &&
						previousStep.EventID == step.EventID &&
						previousStep.DerivedFromEventID == step.EventID &&
						step.DerivedFromEventID == step.EventID &&
						previousStep.Operation == "READ" && step.Operation == "WRITE"
					if !isInferredReadWrite {
						reason = "steps reuse an extracted event without a valid inferred READ_WRITE split"
						break
					}
				}
			}
			lastTraceOrder[traceKey] = traceOrder
			lastTraceStep[traceKey] = step
			participants[step.ExecutionID] = true
			if _, exists := firstPositions[occurrence]; !exists {
				firstPositions[occurrence] = index
			}
			lastPositions[occurrence] = index
		}
		if reason == "" && len(participants) < 2 {
			reason = "the schedule does not contain two distinct modeled executions"
		} else if reason == "" && len(participants) > maxInterleavingExecutions {
			reason = fmt.Sprintf("schedule exceeds the %d-execution bound", maxInterleavingExecutions)
		}
		if reason == "" {
			for _, dependency := range model.Dependencies {
				if dependency.Kind != "PROGRAM_ORDER" && dependency.Kind != "CHANNEL_SYNCHRONIZATION" && dependency.Kind != "WAITGROUP_SYNCHRONIZATION" {
					continue
				}
				from := planOccurrence{dependency.FromExecutionID, dependency.FromTraceID, dependency.FromEventID}
				to := planOccurrence{dependency.ToExecutionID, dependency.ToTraceID, dependency.ToEventID}
				fromPosition, fromPresent := lastPositions[from]
				toPosition, toPresent := firstPositions[to]
				if fromPresent && toPresent && fromPosition >= toPosition {
					reason = "the schedule reverses a program-order or synchronization dependency"
					break
				}
			}
		}
		if reason != "" {
			rejected = append(rejected, candidate.ID+": "+reason)
			continue
		}
		accepted = append(accepted, candidate)
	}
	plan.Interleavings = accepted
	plan.RejectedInterleavings = rejected
}

func loadSource(directory string) (string, error) {
	var source strings.Builder

	err := filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if path != directory &&
				(entry.Name() == ".git" ||
					entry.Name() == "vendor" ||
					strings.HasPrefix(entry.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}

		if !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		if strings.HasPrefix(entry.Name(), "interleaveguard_generated") {
			return nil
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		relative, _ := filepath.Rel(directory, path)

		source.WriteString("\n\n// File: " + relative + "\n")
		source.Write(content)

		return nil
	})

	return source.String(), err
}

func sourcePackageName(directory string) (string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasPrefix(entry.Name(), "interleaveguard_generated") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(directory, entry.Name()), nil, parser.PackageClauseOnly)
		if err != nil {
			return "", err
		}
		return file.Name.Name, nil
	}
	return "", fmt.Errorf("no Go source package found in %s", directory)
}

func compileGeneratedTests(sourceDir string, generated []generatedTestFile) error {
	compileDir, err := os.MkdirTemp(sourceDir, ".interleaveguard-compile-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(compileDir)

	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasPrefix(entry.Name(), "interleaveguard_generated") {
			continue
		}
		source, err := os.ReadFile(filepath.Join(sourceDir, entry.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(compileDir, entry.Name()), source, 0644); err != nil {
			return err
		}
	}
	for _, testFile := range generated {
		if err := os.WriteFile(filepath.Join(compileDir, testFile.Name), testFile.Source, 0644); err != nil {
			return err
		}
	}

	compileContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	compile := exec.CommandContext(compileContext, "go", "test", "-run", "^$")
	compile.Dir = compileDir
	output, err := compile.CombinedOutput()
	if err != nil {
		return fmt.Errorf("generated test compilation failed (tests were not run): %w\n%s", err, output)
	}
	return nil
}

func formatGeneratedTest(interleavingID, testCode, packageName string) ([]byte, error) {
	parsedTest, err := parser.ParseFile(token.NewFileSet(), "generated_test.go", testCode, parser.AllErrors)
	if err != nil {
		return nil, fmt.Errorf("generated test for %s is not a complete Go file: %w", interleavingID, err)
	}
	if parsedTest.Name.Name != packageName {
		return nil, fmt.Errorf("generated test for %s uses package %q; source package is %q", interleavingID, parsedTest.Name.Name, packageName)
	}
	formattedTest, err := format.Source([]byte(testCode))
	if err != nil {
		return nil, fmt.Errorf("generated test for %s is not valid Go code: %w", interleavingID, err)
	}
	return formattedTest, nil
}

func generateSpecifications(modelPath, sourceDir string) error {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	if apiKey == "" {
		return fmt.Errorf("GEMINI_API_KEY or OPENAI_API_KEY is not set")
	}

	baseURL := os.Getenv("OPENAI_BASE_URL")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com/v1beta/openai/"
	}

	model := os.Getenv("OPENAI_MODEL")
	if model == "" {
		model = "gemini-3.5-flash-lite"
	}

	modelData, err := os.ReadFile(modelPath)
	if err != nil {
		return err
	}

	source, err := loadSource(sourceDir)
	if err != nil {
		return err
	}
	packageName, err := sourcePackageName(sourceDir)
	if err != nil {
		return err
	}

	prompt := `You are a concurrency bug analysis and deterministic test generation assistant.

Analyze the supplied Go source code and static-analysis model.

Your tasks are to write concurrency-aware candidate specifications for the analyzed functions, identify potentially buggy interleavings, and generate Go test programs that explicitly enforce the required operation ordering.

For each analyzed function, include a candidate specification with preconditions, postconditions, shared-state invariants, synchronization requirements, atomicity expectations, source evidence, and uncertainties. Treat intended concurrency behavior as a candidate inference: separate facts visible in code from assumptions about caller intent. Do not claim an invariant unless the supplied code, comments, or benchmark description supports it.

For each suspicious interleaving:

1. Identify the goroutines and functions that can actually execute concurrently.
2. Identify the shared resources they access.
3. Describe the operation ordering step by step.
4. Classify the bug as DATA_RACE, ATOMICITY_VIOLATION, DEADLOCK, or OTHER.
5. Explain why the ordering could cause the bug.
6. Design a Go test that attempts to reproduce the ordering.

STRICT ANALYSIS RULES:

- Base your analysis on the supplied source code and static-analysis facts.
- Every proposed interleaving must contain events from at least two distinct execution_id values that exist in the static model. Two calls to the same function count only when they have distinct modeled execution IDs.
- Every step must copy its execution_id, trace_id, and event_id from an occurrence in the static model. Do not invent a second goroutine label without a second modeled execution.
- Preserve all program-order, channel-synchronization, and WaitGroup-synchronization dependencies present between events in the proposed schedule. If the static model has no feasible two-execution schedule for a finding, omit that interleaving.
- Propose only high-risk schedules: rank shared-resource conflicts, read-modify-write operations, lock-order inversions, and check-then-act sequences first. Return at most 8 schedules, with at most 4 executions and 16 event steps per schedule. Do not enumerate permutations that add no new bug-relevant ordering.
- Refer to event IDs and source lines wherever possible.
- Do not invent functions, variables, or synchronization primitives.
- Check synchronization and happens-before relationships before claiming two accesses can race.
- Do not describe accesses as concurrent if one necessarily happens after a WaitGroup.Wait, channel receive, lock acquisition, or another synchronization operation that orders them.
- Distinguish data races from atomicity violations and lost updates.
- A READ_WRITE event represents a combined operation in the static model. If the source statement is a read-modify-write operation (such as x++), split it into inferred READ and WRITE steps. Give both steps the same derived_from_event_id. Explicitly state that these are inferred substeps, not separately extracted static events.
- Do not invent an ordering between operations that the source and test do not enforce.

STRICT TEST GENERATION RULES:

- The test must explicitly enforce the proposed ordering using barriers, channels, hooks, or other suitable instrumentation.
- The test must involve at least two concurrent participants corresponding to the two modeled executions. A test goroutine plus a goroutine started inside the function under test counts only when the supplied code shows that launch and the schedule describes both participants.
- If those two participants cannot be created or controlled through the original API, set instrumentation_required to true and use a clearly labeled instrumented reproduction.
- The test must assert the predicted failure or invariant violation; logging an observed failure is not a passing reproduction. For deadlock tests, use a completion signal and a bounded timeout, and clean up or isolate blocked goroutines so the test cannot pass solely because the timeout elapsed.
- State when go test -race is required to observe a data race. A lost update or other atomicity violation must also have a deterministic result assertion; the race detector alone is insufficient.
- Simply starting goroutines simultaneously does NOT enforce a particular interleaving.
- If the original function does not expose the necessary operation boundaries, set instrumentation_required to true.
- In that case, explain exactly where instrumentation is needed.
- Do not silently replace the original function with a helper and claim that the original function was tested.
- If a test uses an instrumented copy of an operation, clearly label it as an instrumented reproduction, not a direct test of the original function.
- Do not introduce synchronization between conflicting accesses that removes the race being tested.
- A test must not claim deterministic reproduction unless its synchronization actually enforces the stated ordering.
- For a read-modify-write operation such as c.Value++, if the proposed schedule requires both goroutines to read before either writes, generate an INSTRUMENTED_REPRODUCTION unless the original function already provides suitable hooks.
- The instrumented reproduction for a read-modify-write operation must save the initial read into a local variable before the barrier, then write the computed result after the barrier. For example: value := c.Value; signal read completion; wait for write release; c.Value = value + 1. Do not use c.Value++ after the barrier because that performs another read.
- Every goroutine must use its own readDone signal. Release writes only after all required readDone signals have been received.
- The expected final value and race-detector result must be stated separately. A lost update is a logical outcome; a data race is an unsynchronized memory-access condition.
- The two writes must remain unordered relative to each other. Do not claim that G1 writes before G2 unless the test actually enforces that order.
- State clearly that an instrumented reproduction demonstrates the operation's interleaving pattern, but does not directly test the original function.
- For a direct test of the original function, use DIRECT_ORIGINAL_FUNCTION only when the test actually calls it. Do not claim that a start barrier enforces a particular instruction-level schedule.
- Generate a complete Go test file only when the package name and required types/functions can be determined from the supplied source. Otherwise explain what information is missing.
- The test_code must be a complete Go file: it must begin with a package clause naming the supplied source package and include every required import. Do not return only a function body or declaration fragment.
- Use a unique test function name beginning with TestInterleaveGuard_.
- Do not overwrite or duplicate existing test functions.
- Prefer small, understandable tests.

For each step, include:
- goroutine
- function
- operation (READ, WRITE, LOCK, UNLOCK, SEND, RECEIVE, WAIT, or other relevant operation)
- resource
- event_id, if available
- derived_from_event_id, only for inferred substeps
- source_line

If no valid suspicious interleaving can be identified, return an empty interleavings array.

Return valid JSON only, without Markdown code fences.

Use this structure:

{
  "specifications": [
    {
      "function": "function name",
      "preconditions": [],
      "postconditions": [],
      "shared_state_invariants": [],
      "synchronization_requirements": [],
      "atomicity_expectations": [],
      "evidence": [],
      "uncertainties": []
    }
  ],
  "interleavings": [
    {
      "id": "I1",
      "bug_category": "DATA_RACE",
      "target_functions": [],
      "shared_resources": [],
      "steps": [
        {
          "order": 1,
          "goroutine": "G1",
          "execution_id": "main",
          "trace_id": "main#trace1",
          "function": "function name",
          "operation": "READ",
          "resource": "shared variable",
          "event_id": 1,
          "derived_from_event_id": 1,
          "source_line": 10
        }
      ],
      "ordering_constraints": [],
      "explanation": "",
      "test_plan": {
        "test_file_name": "interleaveguard_generated_test.go",
        "instrumentation_required": false,
        "instrumentation_points": [],
        "test_code": "",
        "test_type": "DIRECT_ORIGINAL_FUNCTION",
        "expected_result": "",
        "validation_command": ""
      },
      "limitations": []
    }
  ]
}

For test_type, use one of:
- DIRECT_ORIGINAL_FUNCTION
- INSTRUMENTED_ORIGINAL_FUNCTION
- INSTRUMENTED_REPRODUCTION

Do not use DIRECT_ORIGINAL_FUNCTION if the test does not actually invoke the original function.


STATIC ANALYSIS MODEL:
` + string(modelData) + `

ORIGINAL GO SOURCE:
` + source

	requestBody := ChatRequest{
		Model: model,
		Messages: []Message{
			{Role: "user", Content: prompt},
		},
		Temperature: 0.2,
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		return err
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/chat/completions"

	request, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Timeout: 120 * time.Second}

	fmt.Println("Sending specification request to Gemini...")

	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Gemini API returned %s: %s",
			response.Status, string(responseBody))
	}

	var result ChatResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return fmt.Errorf("could not parse Gemini response: %w", err)
	}

	if len(result.Choices) == 0 {
		return fmt.Errorf("Gemini returned no response choices")
	}

	output := strings.TrimSpace(result.Choices[0].Message.Content)
	output = strings.TrimPrefix(output, "```json")
	output = strings.TrimPrefix(output, "```")
	output = strings.TrimSuffix(output, "```")
	output = strings.TrimSpace(output)

	if !json.Valid([]byte(output)) {
		return fmt.Errorf("Gemini response was not valid JSON:\n%s", output)
	}

	var formatted json.RawMessage
	if err := json.Unmarshal([]byte(output), &formatted); err != nil {
		return err
	}
	var plan InterleavingPlan
	if err := json.Unmarshal(formatted, &plan); err != nil {
		return fmt.Errorf("could not read generated plan: %w", err)
	}
	var staticModel StaticAnalysisModel
	if err := json.Unmarshal(modelData, &staticModel); err != nil {
		return fmt.Errorf("could not read static analysis model: %w", err)
	}
	validateInterleavings(&plan, staticModel)
	formatted, err = json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}

	outputPath := filepath.Join(filepath.Dir(modelPath), "interleaving_plan.json")
	if len(plan.Specifications) > 0 {
		specificationData, err := json.MarshalIndent(struct {
			Specifications []CandidateSpecification `json:"specifications"`
		}{Specifications: plan.Specifications}, "", "  ")
		if err != nil {
			return err
		}
		specificationPath := filepath.Join(filepath.Dir(modelPath), "concurrency_specifications.json")
		if err := os.WriteFile(specificationPath, specificationData, 0644); err != nil {
			return err
		}
		fmt.Println("Candidate specifications saved to:", specificationPath)
	}

	if err := os.WriteFile(outputPath, formatted, 0644); err != nil {
		return err
	}

	fmt.Println("Interleaving plan saved to:", outputPath)
	for _, rejected := range plan.RejectedInterleavings {
		fmt.Println("Rejected interleaving:", rejected)
	}

	if len(plan.Interleavings) == 0 {
		fmt.Println("No suspicious interleavings found. No test files generated.")
		return nil
	}

	// Generate one Go test file for each interleaving.
	generatedTests := make([]generatedTestFile, 0, len(plan.Interleavings))
	for i, interleaving := range plan.Interleavings {
		testCode := strings.TrimSpace(interleaving.TestPlan.TestCode)

		if testCode == "" {
			fmt.Printf("Skipping %s: no test code generated.\n", interleaving.ID)
			continue
		}

		// Reject code fragments and tests for a different package before writing.
		formattedTest, err := formatGeneratedTest(interleaving.ID, testCode, packageName)
		if err != nil {
			return err
		}

		// Use our own filenames rather than trusting model-generated paths.
		testFileName := "interleaveguard_generated_test.go"
		if i > 0 {
			testFileName = fmt.Sprintf("interleaveguard_generated_%d_test.go", i+1)
		}

		generatedTests = append(generatedTests, generatedTestFile{Name: testFileName, Source: formattedTest})
	}
	if len(generatedTests) > 0 {
		if err := compileGeneratedTests(sourceDir, generatedTests); err != nil {
			return err
		}
		for _, testFile := range generatedTests {
			testPath := filepath.Join(filepath.Dir(modelPath), testFile.Name)
			if err := os.WriteFile(testPath, testFile.Source, 0644); err != nil {
				return fmt.Errorf("could not write generated test: %w", err)
			}
			fmt.Println("Generated Go test:", testPath)
		}
		fmt.Println("Generated tests compile successfully (not executed).")
	}

	return nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: go run ./cmd/interleaveguard-spec <model.json> [source-directory]")
		os.Exit(1)
	}

	modelPath := os.Args[1]

	sourceDir := ""
	if len(os.Args) >= 3 {
		sourceDir = os.Args[2]
	} else {
		var model struct {
			File string `json:"file"`
		}

		data, err := os.ReadFile(modelPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		if err := json.Unmarshal(data, &model); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		sourceDir = model.File
	}

	if err := generateSpecifications(modelPath, sourceDir); err != nil {
		fmt.Fprintln(os.Stderr, "Specification generation failed:", err)
		os.Exit(1)
	}
}
