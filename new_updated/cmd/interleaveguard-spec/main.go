package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/format"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	Interleavings []struct {
		ID       string `json:"id"`
		TestPlan struct {
			TestFileName string `json:"test_file_name"`
			TestCode     string `json:"test_code"`
		} `json:"test_plan"`
	} `json:"interleavings"`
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

	prompt := `You are a concurrency bug analysis and deterministic test generation assistant.

Analyze the supplied Go source code and static-analysis model.

Your main task is to identify potentially buggy interleavings and generate Go test programs that explicitly enforce the required operation ordering.

For each suspicious interleaving:

1. Identify the goroutines and functions that can actually execute concurrently.
2. Identify the shared resources they access.
3. Describe the operation ordering step by step.
4. Classify the bug as DATA_RACE, ATOMICITY_VIOLATION, DEADLOCK, or OTHER.
5. Explain why the ordering could cause the bug.
6. Design a Go test that attempts to reproduce the ordering.

STRICT ANALYSIS RULES:

- Base your analysis on the supplied source code and static-analysis facts.
- Refer to event IDs and source lines wherever possible.
- Do not invent functions, variables, or synchronization primitives.
- Check synchronization and happens-before relationships before claiming two accesses can race.
- Do not describe accesses as concurrent if one necessarily happens after a WaitGroup.Wait, channel receive, lock acquisition, or another synchronization operation that orders them.
- Distinguish data races from atomicity violations and lost updates.
- A READ_WRITE event represents a combined operation in the static model. If the source statement is a read-modify-write operation (such as x++), split it into inferred READ and WRITE steps. Give both steps the same derived_from_event_id. Explicitly state that these are inferred substeps, not separately extracted static events.
- Do not invent an ordering between operations that the source and test do not enforce.

STRICT TEST GENERATION RULES:

- The test must explicitly enforce the proposed ordering using barriers, channels, hooks, or other suitable instrumentation.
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

	outputPath := filepath.Join(filepath.Dir(modelPath), "interleaving_plan.json")

	if err := os.WriteFile(outputPath, formatted, 0644); err != nil {
		return err
	}

	fmt.Println("Interleaving plan saved to:", outputPath)

	// Extract generated test code from the plan.
	var plan InterleavingPlan
	if err := json.Unmarshal(formatted, &plan); err != nil {
		return fmt.Errorf("could not read interleaving plan: %w", err)
	}

	if len(plan.Interleavings) == 0 {
		fmt.Println("No suspicious interleavings found. No test files generated.")
		return nil
	}

	// Generate one Go test file for each interleaving.
	for i, interleaving := range plan.Interleavings {
		testCode := strings.TrimSpace(interleaving.TestPlan.TestCode)

		if testCode == "" {
			fmt.Printf("Skipping %s: no test code generated.\n", interleaving.ID)
			continue
		}

		// Check and format the generated Go source.
		formattedTest, err := format.Source([]byte(testCode))
		if err != nil {
			return fmt.Errorf(
				"generated test for %s is not valid Go code: %w",
				interleaving.ID, err,
			)
		}

		// Use our own filenames rather than trusting model-generated paths.
		testFileName := "interleaveguard_generated_test.go"
		if i > 0 {
			testFileName = fmt.Sprintf("interleaveguard_generated_%d_test.go", i+1)
		}

		testPath := filepath.Join(filepath.Dir(modelPath), testFileName)

		if err := os.WriteFile(testPath, formattedTest, 0644); err != nil {
			return fmt.Errorf("could not write generated test: %w", err)
		}

		fmt.Println("Generated Go test:", testPath)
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
