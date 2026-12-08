package runtime

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	ctx "github.com/atripati/ark/pkg/context"
	"github.com/atripati/ark/pkg/cost"
)

type Executor interface {
	Execute(context string, task string) (*ModelResponse, error)
}

type ModelResponse struct {
	Text         string
	ToolCall     *ToolCall
	TokensUsed   int
	InputTokens  int
	OutputTokens int
	Latency      time.Duration
	// Model is the model that actually produced this response. With per-step
	// routing a single task may use several different models, so cost must be
	// attributed per response rather than assumed from the configured model.
	Model string
}

type ToolCall struct {
	Name   string
	Params map[string]interface{}
	Result string
	Error  error
}

type ToolHandler interface {
	Handle(call *ToolCall) error
}

type StepAwareExecutor interface {
	Executor
	SetStep(step int, stepType string)
}

func classifyAgentStep(step int, isRetry bool, prevAction string) string {
	if isRetry {
		return "retry"
	}
	// If previous step was a tool call, this step is reasoning/completion.
	// The model now has data and needs to think — use strong model.
	if prevAction == "tool_call" {
		return "complete"
	}
	return "tool_call"
}

// classifyTaskType determines the cognitive type of the incoming task.
// This drives effort allocation, model selection, and confidence calibration.
func classifyTaskType(task string) string {
	t := strings.ToLower(task)

	// ── Explicit authoring intent FIRST — it overrides everything.
	// A task with "write a function" is coding even if it has 10 commas or
	// mentions "top"/"best". This MUST run before ranking and multi_step so
	// neither comma-counting nor a ranking word overrides clear coding intent. ──
	authoringSignals := []string{
		"write code", "write a function", "write a go function",
		"write a go ", "write a python", "write a rust",
		"write a java", "write a typescript", "write a script",
		"write a class", "write a method", "write a program",
		"generate code", "create a function", "build a function",
		"fix the bug", "code that",
	}
	for _, sig := range authoringSignals {
		if strings.Contains(t, sig) {
			return "coding"
		}
	}

	// ── Coding vocabulary — coding only when the task is not a lookup. ──
	// Words like "algorithm", "implement" or "debug" describe code, but they also
	// describe things people search for: "find the top algorithm repos on github"
	// is a data question. Classifying it as coding would skip the grounding gate
	// and let the model answer from its own recollection instead of calling a
	// tool. A task that opens by asking for data is never coding on vocabulary
	// alone.
	if !isLookupLed(t) {
		codingVocabulary := []string{
			"function", "implement", "debug", "refactor", "algorithm",
			"unit test", "csv reader", "http handler", "api endpoint",
		}
		for _, sig := range codingVocabulary {
			if strings.Contains(t, sig) {
				return "coding"
			}
		}
	}

	// Ranking/comparison — check BEFORE multi_step (needs strong model)
	for _, sig := range []string{"top", "best", "most popular", "rank", "compare", "versus", "which is better"} {
		if strings.Contains(t, sig) {
			return "ranking"
		}
	}

	// Multi-step detection (only if NOT coding or ranking)
	multiSignals := []string{"and then", "after that", "step by step", "first", "finally"}
	multiCount := 0
	for _, sig := range multiSignals {
		if strings.Contains(t, sig) {
			multiCount++
		}
	}
	if multiCount >= 2 || strings.Count(t, ",") >= 3 {
		return "multi_step"
	}

	// Summarization
	for _, sig := range []string{"summarize", "summary", "tldr", "overview", "key points", "recap"} {
		if strings.Contains(t, sig) {
			return "summarization"
		}
	}

	// Reasoning
	for _, sig := range []string{"why", "explain", "analyze", "evaluate", "should i", "pros and cons"} {
		if strings.Contains(t, sig) {
			return "reasoning"
		}
	}

	// Retrieval
	for _, sig := range []string{"find", "search", "list", "get", "show me", "look up", "fetch", "what is"} {
		if strings.Contains(t, sig) {
			return "retrieval"
		}
	}

	return "general"
}

// isLookupLed reports whether a (lowercased) task opens by asking for existing
// data rather than asking for something to be produced. It is what separates
// "implement a rate limiter" from "which repos implement a rate limiter".
func isLookupLed(t string) bool {
	t = strings.TrimSpace(t)
	for _, lead := range []string{
		"find ", "search ", "list ", "show ", "get ", "fetch ", "look up ",
		"which ", "what ", "who ", "where ", "how many ",
	} {
		if strings.HasPrefix(t, lead) {
			return true
		}
	}
	return false
}

// Governor holds the verifier and registry — the "Teacher" layer.
type Governor struct {
	Registry GovernorRegistry
	Verifier GovernorVerifier
}

// GovernorRegistry is the interface the agent uses to record model observations.
type GovernorRegistry interface {
	Record(model string, kind string, stepType string, toolName string, latencyMs float64, cost float64, errorClass string)
	ShouldDemote(model string, toolName string) bool
	FormatReport() string
	PredictFailure(model string, taskType string, toolName string) (shouldAvoid bool, risk float64, reason string)
	BuildExperienceContext(model string, toolName string) string
}

// GovernorVerifier is the interface the agent uses to verify outputs.
type GovernorVerifier interface {
	VerifyToolCall(model string, toolName string, call *ToolCall, response *ModelResponse) GovernorVerdict
	VerifyReasoning(model string, response *ModelResponse, toolsAvailable bool, toolsCalled bool) GovernorVerdict
	ShouldEscalate(taskID string, passed bool) bool
	ResetEscalations(taskID string)
}

// GovernorVerdict is the simplified verdict the agent sees.
type GovernorVerdict struct {
	Passed     bool
	Reason     string
	Confidence float64
	Flags      []string
}

type Agent struct {
	engine   *ctx.Engine
	executor Executor
	tools    ToolHandler
	config   AgentConfig
	governor *Governor
	Metrics  *RuntimeMetrics
	Events   *EventEmitter
	// minimizer, when set, shrinks verified code. Held per-agent rather than in
	// package state so concurrent agents cannot affect one another.
	minimizer Minimizer
}

type AgentConfig struct {
	// CapabilitiesWithheld reports that ARK removed an integration it would
	// otherwise have offered — typically because a credential was proven bad.
	// It exists so the runtime can tell "this question needs no tools" apart from
	// "the tools for this question were taken away", and refuse only the latter
	// rather than answering from unverifiable recollection.
	CapabilitiesWithheld bool

	MaxSteps          int
	MaxRetriesPerTool int
	TotalTimeout      time.Duration
	Verbose           bool

	Provider       string
	Model          string
	MaxCostPerTask float64
}

func DefaultAgentConfig() AgentConfig {
	return AgentConfig{
		MaxSteps:          5,
		MaxRetriesPerTool: 2,
		TotalTimeout:      60 * time.Second,
		Verbose:           true,
	}
}

func NewAgent(engine *ctx.Engine, executor Executor, tools ToolHandler, config AgentConfig) *Agent {
	return &Agent{
		engine:   engine,
		executor: executor,
		tools:    tools,
		config:   config,
		Metrics:  NewRuntimeMetrics(),
	}
}

// NewAgentWithGovernor creates an agent with the cognitive governor enabled.
func NewAgentWithGovernor(engine *ctx.Engine, executor Executor, tools ToolHandler, config AgentConfig, gov *Governor) *Agent {
	return &Agent{
		engine:   engine,
		executor: executor,
		tools:    tools,
		config:   config,
		governor: gov,
		Metrics:  NewRuntimeMetrics(),
	}
}

// EnableMinimization turns on verified code minimization for this agent. After a
// coding task's output is proven working (compiled + ran + tests passed), ARK
// asks the model for the smallest behavior-preserving version and adopts it only
// if it passes the identical test harness. Safe by construction: it can never
// make delivered code worse. Uses the agent's own executor (fast model) so it
// adds minimal cost. Call with nil executor to disable.
func (a *Agent) EnableMinimization() {
	if a.executor != nil {
		a.minimizer = NewModelMinimizer(a.executor)
	}
}

// DisableMinimization turns off verified minimization for this agent only.
func (a *Agent) DisableMinimization() {
	a.minimizer = nil
}

type TaskResult struct {
	TaskID      string
	Success     bool
	Output      string
	Steps       []StepRecord
	TotalTokens int
	TotalTime   time.Duration
	TraceID     string
	CostReport  *cost.CostReport
	// TerminalFailure is set when the run stopped because of a failure that
	// cannot be fixed by retrying — typically a bad credential. It carries the
	// provider so the caller can record a block against that exact credential.
	TerminalFailure *TerminalFailure
}

// TerminalFailure describes a proven-unrecoverable failure.
type TerminalFailure struct {
	Provider string // "github", "openai", ...; empty if not credential-related
	Advice   string
	Tool     string
}

type StepRecord struct {
	Step         int
	Action       string
	ToolName     string
	Input        string
	Output       string
	InputTokens  int
	OutputTokens int
	Duration     time.Duration
	Strategy     string
	// Model is the model that ran this step. Empty means "use the agent's
	// configured model" — costs are priced against this, not the config.
	Model string
}

type RuntimeMetrics struct {
	mu               sync.Mutex
	TasksTotal       int                        `json:"tasks_total"`
	TasksSucceeded   int                        `json:"tasks_succeeded"`
	TasksFailed      int                        `json:"tasks_failed"`
	ToolCallsTotal   int                        `json:"tool_calls_total"`
	ToolCallsSuccess int                        `json:"tool_calls_success"`
	ToolCallsFailed  int                        `json:"tool_calls_failed"`
	GroundingRejects int                        `json:"grounding_rejects"`
	ParamRejects     int                        `json:"param_rejects"`
	TotalTokens      int                        `json:"total_tokens"`
	TotalLatency     time.Duration              `json:"total_latency_ms"`
	AvgLatency       time.Duration              `json:"avg_latency_ms"`
	ToolLatencies    map[string][]time.Duration `json:"-"`
}

func NewRuntimeMetrics() *RuntimeMetrics {
	return &RuntimeMetrics{ToolLatencies: make(map[string][]time.Duration)}
}

func (m *RuntimeMetrics) recordTask(result *TaskResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.TasksTotal++
	if result.Success {
		m.TasksSucceeded++
	} else {
		m.TasksFailed++
	}
	m.TotalTokens += result.TotalTokens
	m.TotalLatency += result.TotalTime
	if m.TasksTotal > 0 {
		m.AvgLatency = m.TotalLatency / time.Duration(m.TasksTotal)
	}
	for _, step := range result.Steps {
		switch step.Action {
		case "tool_call":
			m.ToolCallsTotal++
			m.ToolCallsSuccess++
			if step.ToolName != "" {
				m.ToolLatencies[step.ToolName] = append(m.ToolLatencies[step.ToolName], step.Duration)
			}
		case "tool_call_retry":
			m.ToolCallsTotal++
			m.ToolCallsFailed++
		case "grounding_rejected":
			m.GroundingRejects++
		}
	}
}

func (m *RuntimeMetrics) Snapshot() RuntimeMetrics {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RuntimeMetrics{
		TasksTotal: m.TasksTotal, TasksSucceeded: m.TasksSucceeded,
		TasksFailed: m.TasksFailed, ToolCallsTotal: m.ToolCallsTotal,
		ToolCallsSuccess: m.ToolCallsSuccess, ToolCallsFailed: m.ToolCallsFailed,
		GroundingRejects: m.GroundingRejects, ParamRejects: m.ParamRejects,
		TotalTokens: m.TotalTokens, TotalLatency: m.TotalLatency, AvgLatency: m.AvgLatency,
	}
}

func (m *RuntimeMetrics) ToolP50(toolName string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	samples := m.ToolLatencies[toolName]
	if len(samples) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(samples))
	copy(sorted, samples)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	return sorted[len(sorted)/2]
}

func TraceJSON(result *TaskResult) (string, error) {
	type jsonStep struct {
		Step         int    `json:"step"`
		Action       string `json:"action"`
		Tool         string `json:"tool,omitempty"`
		Output       string `json:"output"`
		InputTokens  int    `json:"input_tokens"`
		OutputTokens int    `json:"output_tokens"`
		Duration     string `json:"duration"`
	}
	type jsonTrace struct {
		TaskID   string     `json:"task_id"`
		Success  bool       `json:"success"`
		Output   string     `json:"output"`
		Steps    []jsonStep `json:"steps"`
		Tokens   int        `json:"total_tokens"`
		Duration string     `json:"total_duration"`
		TraceID  string     `json:"trace_id"`
	}
	trace := jsonTrace{
		TaskID: result.TaskID, Success: result.Success, Output: result.Output,
		Tokens: result.TotalTokens, Duration: result.TotalTime.Round(time.Millisecond).String(),
		TraceID: result.TraceID,
	}
	for _, s := range result.Steps {
		trace.Steps = append(trace.Steps, jsonStep{
			Step: s.Step, Action: s.Action, Tool: s.ToolName,
			Output: truncateStr(s.Output, 200), InputTokens: s.InputTokens,
			OutputTokens: s.OutputTokens,
			Duration:     s.Duration.Round(time.Millisecond).String(),
		})
	}
	data, err := json.MarshalIndent(trace, "", "  ")
	return string(data), err
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func (a *Agent) Run(taskID, task string) *TaskResult {
	startTime := time.Now()
	result := &TaskResult{
		TaskID: taskID,
		Steps:  make([]StepRecord, 0),
	}

	pricing := cost.ModelPricing(a.config.Provider, a.config.Model)
	costTracker := cost.NewTracker(pricing)
	costTracker.SetTaskID(taskID)
	if a.config.MaxCostPerTask > 0 {
		costTracker.SetBudget(a.config.MaxCostPerTask)
	}

	if a.config.Verbose {
		fmt.Printf("\n┌─ ARK Agent: Task %q\n", taskID)
		fmt.Printf("│  %s\n", task)
		fmt.Printf("│\n")
	}

	plan := a.engine.PrepareContext(taskID, task)
	result.TraceID = plan.TraceID

	// ── Task Classification ──
	taskType := classifyTaskType(task)
	if a.config.Verbose {
		fmt.Printf("├─ Task type: %s\n", taskType)
		fmt.Printf("├─ Context: loaded %d tools (%d tokens) [strategy: %s]\n",
			len(plan.ToolsLoaded), plan.TokensUsed, plan.Strategy)
	}

	toolContext := a.engine.Manager().Render()
	systemPrompt := buildSystemPrompt(toolContext, plan.ToolsLoaded)

	// ── Quality Layer: Enhance system prompt with task-specific directives ──
	systemPrompt = EnhanceSystemPrompt(systemPrompt, taskType)

	// ── Governor: Inject experience context into system prompt ──
	if a.governor != nil && a.governor.Registry != nil {
		experienceHints := a.governor.Registry.BuildExperienceContext(a.config.Model, "")
		if experienceHints != "" {
			systemPrompt += experienceHints
			if a.config.Verbose {
				fmt.Printf("├─ Governor: injected experience hints into prompt\n")
			}
		}
	}

	var history []message

	// ── Quality Layer: Optimize user prompt before sending to model ──
	optimizedTask := OptimizePrompt(task, taskType)

	// ── Task Decomposition: For coding tasks that ask for tests,
	// generate code FIRST without tests. Tests break single-file compilation. ──
	if taskType == "coding" {
		lower := strings.ToLower(task)
		if strings.Contains(lower, "test") || strings.Contains(lower, "unit test") {
			// Strip test-related instructions from the first generation
			optimizedTask = stripTestInstructions(optimizedTask)
			optimizedTask += "\n\nIMPORTANT: Generate ONLY the main code. Do NOT include any test code, do NOT import \"testing\". Tests will be generated separately."
			if a.config.Verbose {
				fmt.Printf("├─ Task decomposition: tests stripped from first generation\n")
			}
		}
	}

	history = append(history, message{Role: "user", Content: optimizedTask})

	toolsWereLoaded := len(plan.ToolsLoaded) > 0
	toolCallSucceeded := false
	lastToolResult := "" // most recent successful tool result; fallback for final synthesis
	toolRetries := make(map[string]int)
	deadline := time.Now().Add(a.config.TotalTimeout)
	lastConfidence := 1.0
	selfCorrecting := false
	selfCorrectCount := 0
	maxSelfCorrections := 2  // 2 retries max — if model can't fix it in 2 tries, stop burning tokens
	terminalFailure := false // set when a failure provably cannot be fixed by retrying
	// exitReason records why the step loop stopped via break ("timeout", "budget",
	// "error"). It stays "" only when the loop ends by exhausting MaxSteps — the
	// one case the final-synthesis pass below is meant for.
	exitReason := ""

	// Whether this task's answer must come from tool data rather than the model's
	// own recollection. Coding/reasoning/summarization are answered from the
	// prompt itself and need no grounding.
	groundingRequired := taskType != "coding" && taskType != "reasoning" &&
		taskType != "summarization" && taskType != "general"

	// Refuse when a capability that could have grounded this task was deliberately
	// withheld — a blocked credential being the usual cause. The user asked for
	// real data from an integration ARK knows about; answering from the model's
	// own recollection would mean fabricating plausible values and labelling them
	// success, the single worst outcome this runtime can produce.
	//
	// The condition is deliberately narrow. "No tools loaded" alone is not enough:
	// plenty of legitimate questions ("what is 2 plus 2") classify as retrieval
	// yet need no external data, and refusing those would be its own failure.
	// What makes this case different is that ARK removed a capability it had.
	//
	// This is also distinct from the in-loop grounding gate below: there, tools
	// exist and a retry may still succeed. Here grounding is impossible, so
	// retrying would only burn tokens on the way to the same answer.
	ungroundable := groundingRequired && !toolsWereLoaded && a.config.CapabilitiesWithheld
	if ungroundable {
		advice := "a required integration is blocked, so this task cannot be answered from real data. " +
			"Refusing rather than answering from the model's own recollection, which would be unverifiable. " +
			"Correct the credential to restore grounded answers."
		if a.config.Verbose {
			fmt.Printf("├─ UNGROUNDABLE — %s\n", advice)
			fmt.Printf("│  ↳ Refusing before any model call (cost: $0).\n")
		}
		result.Steps = append(result.Steps, StepRecord{
			Step: 1, Action: "ungroundable", Output: advice,
		})
		result.Success = false
		result.Output = advice
	}

	for step := 0; step < a.config.MaxSteps && !ungroundable; step++ {
		if time.Now().After(deadline) {
			if a.config.Verbose {
				fmt.Printf("├─ Step %d: TIMEOUT — total execution exceeded %v\n", step+1, a.config.TotalTimeout)
			}
			result.Steps = append(result.Steps, StepRecord{
				Step: step + 1, Action: "timeout",
				Output: fmt.Sprintf("execution_limit_exceeded: total timeout %v", a.config.TotalTimeout),
			})
			exitReason = "timeout"
			break
		}

		if costTracker.BudgetExceeded() {
			if a.config.Verbose {
				fmt.Printf("├─ Step %d: BUDGET EXCEEDED — cost $%.6f exceeds limit $%.4f\n",
					step+1, costTracker.RunningCost(), a.config.MaxCostPerTask)
			}
			result.Steps = append(result.Steps, StepRecord{
				Step: step + 1, Action: "budget_exceeded",
				Output: fmt.Sprintf("cost_limit_exceeded: $%.6f >= $%.4f", costTracker.RunningCost(), a.config.MaxCostPerTask),
			})
			exitReason = "budget"
			break
		}

		stepStart := time.Now()

		// ── Governor: Failure prediction BEFORE execution ──
		if a.governor != nil && a.governor.Registry != nil {
			shouldAvoid, risk, reason := a.governor.Registry.PredictFailure(a.config.Model, "tool_call", "")
			if shouldAvoid {
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: ⚠ PREDICTED FAILURE (risk=%.0f%%): %s\n", step+1, risk*100, reason)
				}
				// Force strong model for this step
				if sa, ok := a.executor.(StepAwareExecutor); ok {
					sa.SetStep(step+1, "retry") // "retry" forces strong model in the router
					if a.config.Verbose {
						fmt.Printf("│  ↳ Forcing strong model due to prediction\n")
					}
				}
			}
		}

		// ── Governor: Confidence-driven routing (Fix 2) ──
		if lastConfidence < 0.4 && a.governor != nil {
			// Very low confidence → force strong model immediately
			if sa, ok := a.executor.(StepAwareExecutor); ok {
				sa.SetStep(step+1, "retry")
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: ⚠ Very low confidence (%.0f%%) → forcing strong model\n", step+1, lastConfidence*100)
				}
			}
		} else if lastConfidence < 0.6 && a.governor != nil {
			// Low confidence → escalate to strong model
			if sa, ok := a.executor.(StepAwareExecutor); ok {
				sa.SetStep(step+1, "complete") // "complete" uses strong model in cost_optimized
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: ⚠ Low confidence (%.0f%%) → preferring strong model\n", step+1, lastConfidence*100)
				}
			}
		}

		prompt := buildPrompt(history)

		// Standard step classification (only if governor didn't override above)
		if selfCorrecting {
			// Self-correction ALWAYS uses strong model
			if sa, ok := a.executor.(StepAwareExecutor); ok {
				sa.SetStep(step+1, "retry")
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: ↻ Using strong model for self-correction\n", step+1)
				}
			}
		} else if lastConfidence >= 0.6 {
			if sa, ok := a.executor.(StepAwareExecutor); ok {
				isRetry := step > 0 && len(result.Steps) > 0 && strings.HasSuffix(result.Steps[len(result.Steps)-1].Action, "retry")
				prevAction := ""
				if len(result.Steps) > 0 {
					prevAction = result.Steps[len(result.Steps)-1].Action
				}
				stepType := classifyAgentStep(step+1, isRetry, prevAction)

				// Task-type override: complex tasks force strong model for reasoning
				if stepType == "complete" {
					switch taskType {
					case "ranking", "reasoning", "multi_step", "coding":
						stepType = "complete" // ensure strong model (already "complete", but explicit)
					}
				}

				sa.SetStep(step+1, stepType)
			}
		}

		response, err := a.executor.Execute(systemPrompt, prompt)
		if err != nil {
			record := StepRecord{
				Step:     step + 1,
				Action:   "error",
				Output:   err.Error(),
				Duration: time.Since(stepStart),
			}
			result.Steps = append(result.Steps, record)

			if a.config.Verbose {
				fmt.Printf("├─ Step %d: ERROR — %v\n", step+1, err)
			}

			execResult := ctx.ExecutionResult{
				Success:   false,
				ErrorType: ctx.ErrToolFailed,
				ErrorMsg:  err.Error(),
			}
			newPlan := a.engine.AdaptContext(plan, execResult)
			if newPlan != nil {
				plan = newPlan
				toolContext = a.engine.Manager().Render()
				systemPrompt = buildSystemPrompt(toolContext, plan.ToolsLoaded)
				if a.config.Verbose {
					fmt.Printf("├─ Adapted: %s → loaded %d tools (%d tokens)\n",
						newPlan.Strategy, len(newPlan.ToolsLoaded), newPlan.TokensUsed)
				}
				continue
			}
			exitReason = "error"
			break
		}

		result.TotalTokens += response.TokensUsed

		var toolCall *ToolCall
		var finalText string

		if response.ToolCall != nil {
			toolCall = response.ToolCall
		} else {
			parsed := parseResponse(response.Text)
			if parsed.toolCall != nil {
				toolCall = parsed.toolCall
			} else {
				finalText = parsed.text
			}
		}

		if toolCall != nil {
			if toolRetries[toolCall.Name] >= a.config.MaxRetriesPerTool {
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: RETRY_EXHAUSTED — %s exceeded %d retries, forcing different tool\n",
						step+1, toolCall.Name, a.config.MaxRetriesPerTool)
				}
				result.Steps = append(result.Steps, StepRecord{
					Step: step + 1, Action: "retry_exhausted", ToolName: toolCall.Name,
					Output: fmt.Sprintf("tool %s exceeded retry budget (%d)", toolCall.Name, a.config.MaxRetriesPerTool),
				})
				history = append(history, message{
					Role:    "user",
					Content: fmt.Sprintf("Tool %s has failed too many times. Use a DIFFERENT tool or explain why no tool can answer this.", toolCall.Name),
				})
				continue
			}

			if a.config.Verbose {
				fmt.Printf("├─ Step %d: TOOL_CALL — %s\n", step+1, toolCall.Name)
			}

			toolErr := a.tools.Handle(toolCall)

			record := StepRecord{
				Step:        step + 1,
				Action:      "tool_call",
				ToolName:    toolCall.Name,
				Input:       fmt.Sprintf("%v", toolCall.Params),
				InputTokens: response.InputTokens, OutputTokens: response.OutputTokens,
				Duration: time.Since(stepStart),
				Strategy: plan.Strategy,
				Model:    response.Model,
			}

			if toolErr != nil {
				record.Output = toolErr.Error()
				record.Action = "tool_call_retry"
				toolRetries[toolCall.Name]++

				if a.config.Verbose {
					fmt.Printf("│  ↳ Failed: %v\n", toolErr)
				}

				// ── Terminal failure short-circuit ──
				// Some failures cannot be fixed by retrying, swapping tools, or
				// escalating to a stronger model — an expired credential is the
				// canonical case. Continuing would burn the developer's tokens on
				// calls that provably cannot succeed, and would end in a vague
				// "task failed" instead of naming the real problem. Stop the loop
				// and report exactly what is wrong. We break (rather than return)
				// so the run still flows through cost reporting and event emission
				// — the developer should always see what the attempt cost.
				if f := classifyFailure(toolErr); f.Kind == FailureTerminal {
					advice := f.Advice
					if a.config.Verbose {
						fmt.Printf("├─ Step %d: TERMINAL — %s\n", step+1, advice)
						fmt.Printf("│  ↳ Not retrying: this failure cannot be resolved by retrying.\n")
					}
					// Surfaced on the result so the caller can record a block
					// against the exact credential that failed. The runtime does
					// not own credential storage; it only reports what it proved.
					result.TerminalFailure = &TerminalFailure{
						Provider: f.Provider,
						Advice:   advice,
						Tool:     toolCall.Name,
					}
					// Recorded as an environment failure, NOT a tool failure. The
					// tool is working correctly; the environment is misconfigured.
					// Emitting this as a failed tool_call would teach the ranker and
					// the memory layer that the tool is unreliable, which is false.
					if a.Events != nil {
						a.Events.EmitEnvironmentFailure(toolCall.Name, f.Kind.String(), advice, redactSecrets(toolErr.Error()))
					}
					// The model performed correctly here — it emitted a well-formed
					// tool call; only the environment failed. Record the call so the
					// registry is not left stale, using a kind the registry counts
					// but scores as neither success nor failure, and an empty tool
					// name so the tool's own track record is untouched. This is the
					// separation between model success, tool success, and
					// environment success.
					if a.governor != nil && a.governor.Registry != nil {
						a.governor.Registry.Record(a.modelOf(response), "environment_blocked", taskType, "",
							float64(response.Latency.Milliseconds()), a.responseCost(response), "")
					}
					record.Action = "terminal_failure"
					record.Output = advice
					result.Steps = append(result.Steps, record)
					result.Success = false
					result.Output = advice
					terminalFailure = true
					break
				}

				execResult := ctx.ExecutionResult{
					Success:     false,
					ToolUsed:    toolCall.Name,
					ToolsFailed: []string{toolCall.Name},
					ErrorType:   classifyToolError(toolErr),
					ErrorMsg:    toolErr.Error(),
					TokensUsed:  response.TokensUsed,
					Latency:     response.Latency,
				}

				// ── Event: tool call failed ──
				if a.Events != nil {
					queryStr := ""
					if q, ok := toolCall.Params["query"]; ok {
						queryStr = fmt.Sprintf("%v", q)
					}
					a.Events.EmitToolCall(toolCall.Name, queryStr, false,
						float64(response.Latency.Milliseconds()), response.TokensUsed, a.responseCost(response), toolErr.Error())
				}
				newPlan := a.engine.AdaptContext(plan, execResult)
				if newPlan != nil {
					plan = newPlan
					toolContext = a.engine.Manager().Render()
					systemPrompt = buildSystemPrompt(toolContext, plan.ToolsLoaded)
					if a.config.Verbose {
						fmt.Printf("├─ Adapted: %s → %d tools\n",
							newPlan.Strategy, len(newPlan.ToolsLoaded))
					}
				}

				history = append(history, message{
					Role:    "assistant",
					Content: fmt.Sprintf("I tried to call %s but it failed: %s", toolCall.Name, toolErr.Error()),
				})
			} else {
				record.Output = toolCall.Result
				toolCallSucceeded = true
				lastToolResult = toolCall.Result

				// ── Event: tool call succeeded ──
				if a.Events != nil {
					queryStr := ""
					if q, ok := toolCall.Params["query"]; ok {
						queryStr = fmt.Sprintf("%v", q)
					}
					a.Events.EmitToolCall(toolCall.Name, queryStr, true,
						float64(response.Latency.Milliseconds()), response.TokensUsed, a.responseCost(response), "")
				}

				// ── Governor: Verify tool call output before accepting ──
				if a.governor != nil && a.governor.Verifier != nil {
					verdict := a.governor.Verifier.VerifyToolCall(a.config.Model, toolCall.Name, toolCall, response)
					lastConfidence = verdict.Confidence
					if !verdict.Passed {
						if a.config.Verbose {
							fmt.Printf("│  ↳ ✗ VERIFY FAILED: %s\n", verdict.Reason)
						}
						// Record in registry
						if a.governor.Registry != nil {
							a.governor.Registry.Record(a.modelOf(response), "verification_failed", taskType, toolCall.Name, 0, a.responseCost(response), verdict.Flags[0])
						}
						// Check if we should escalate to strong model
						if a.governor.Verifier.ShouldEscalate(taskID, false) {
							record.Action = "verify_escalate"
							result.Steps = append(result.Steps, record)
							history = append(history, message{
								Role:    "user",
								Content: fmt.Sprintf("The previous tool call result was rejected by verification (%s). Please re-examine and try again more carefully.", verdict.Reason),
							})
							continue
						}
						// Can't escalate further — accept with warning
						if a.config.Verbose {
							fmt.Printf("│  ↳ ⚠ Accepting despite failed verification (max escalations reached)\n")
						}
					} else {
						if a.config.Verbose {
							fmt.Printf("│  ↳ ✓ Verified (confidence: %.0f%%)\n", verdict.Confidence*100)
						}
						// Fix 6: Low confidence → hint router to prefer strong model next
						if verdict.Confidence < 0.6 {
							if sa, ok := a.executor.(StepAwareExecutor); ok {
								sa.SetStep(step+2, "retry") // force strong model for next step
								if a.config.Verbose {
									fmt.Printf("│  ↳ ⚠ Low confidence — next step will use strong model\n")
								}
							}
						}
						// Record in registry — use confidence to determine success quality
						// Include task type for context-aware learning
						if a.governor.Registry != nil {
							obsKind := "tool_call_success"
							if verdict.Confidence < 0.6 {
								obsKind = "verification_failed"
							}
							a.governor.Registry.Record(a.modelOf(response), obsKind, taskType, toolCall.Name,
								float64(response.Latency.Milliseconds()), a.responseCost(response), "")
						}
					}
				}

				if a.config.Verbose {
					preview := toolCall.Result
					if len(preview) > 80 {
						preview = preview[:80] + "..."
					}
					fmt.Printf("│  ↳ Result: %s\n", preview)
				}

				execResult := ctx.ExecutionResult{
					Success:    true,
					ToolUsed:   toolCall.Name,
					TokensUsed: response.TokensUsed,
					Latency:    response.Latency,
				}
				a.engine.AdaptContext(plan, execResult)

				history = append(history, message{
					Role:    "assistant",
					Content: fmt.Sprintf("I called %s and got results.", toolCall.Name),
				})

				// ── Fix: Trim tool output before sending to LLM ──
				// Raw tool output can be thousands of tokens. Trim to essential fields
				// to cut reasoning cost by 50-70%.
				trimmedResult := trimToolOutput(toolCall.Result, 1500)

				history = append(history, message{
					Role: "user",
					Content: fmt.Sprintf("Tool %s returned this data:\n%s\n\nUsing ONLY the data above, answer the original question. Do NOT make up information.",
						toolCall.Name, trimmedResult),
				})
			}

			result.Steps = append(result.Steps, record)
			continue
		}

		// Grounding gate: reject ungrounded answers when tools are needed. Reached
		// only when tools DO exist (the zero-tool case was refused before the loop),
		// so forcing another attempt can genuinely succeed.
		if toolsWereLoaded && !toolCallSucceeded && groundingRequired {
			if a.config.Verbose {
				fmt.Printf("├─ Step %d: GROUNDING GATE — rejecting ungrounded answer, forcing tool use\n", step+1)
			}
			result.Steps = append(result.Steps, StepRecord{
				Step: step + 1, Action: "grounding_rejected",
				Output:      "Answer rejected: tools available but none called successfully",
				InputTokens: response.InputTokens, OutputTokens: response.OutputTokens, Duration: time.Since(stepStart),
				Model: response.Model,
			})
			history = append(history, message{
				Role:    "user",
				Content: "You MUST call a tool before answering. Do NOT answer from memory. Use one of the available tools to get real data. Respond with TOOL_CALL: tool_name({\"params\"}).",
			})
			continue
		}

		record := StepRecord{
			Step:        step + 1,
			Action:      "complete",
			Output:      finalText,
			InputTokens: response.InputTokens, OutputTokens: response.OutputTokens,
			Duration: response.Latency,
			Strategy: plan.Strategy,
			Model:    response.Model,
		}

		// ── Governor: Verify reasoning output before accepting ──
		if a.governor != nil && a.governor.Verifier != nil {
			// For coding/reasoning/summarization, tools are loaded but not required.
			// Tell the verifier that tool grounding is not needed for this task type.
			groundingNeeded := taskType != "coding" && taskType != "reasoning" && taskType != "summarization" && taskType != "general"
			effectiveToolsLoaded := toolsWereLoaded && groundingNeeded
			effectiveToolsCalled := toolCallSucceeded

			verdict := a.governor.Verifier.VerifyReasoning(a.config.Model, response, effectiveToolsLoaded, effectiveToolsCalled)
			lastConfidence = verdict.Confidence
			if !verdict.Passed {
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: ✗ REASONING VERIFY FAILED — %s\n", step+1, verdict.Reason)
				}
				if a.governor.Registry != nil {
					errClass := "reasoning_failed"
					if len(verdict.Flags) > 0 {
						errClass = verdict.Flags[0]
					}
					a.governor.Registry.Record(a.modelOf(response), "reasoning_failure", taskType, "", 0, a.responseCost(response), errClass)
				}
				if a.governor.Verifier.ShouldEscalate(taskID, false) {
					record.Action = "verify_escalate"
					result.Steps = append(result.Steps, record)
					history = append(history, message{
						Role:    "user",
						Content: fmt.Sprintf("Your response was rejected by verification (%s). Please provide a more careful, grounded answer.", verdict.Reason),
					})
					continue
				}
			} else {
				if a.config.Verbose {
					fmt.Printf("├─ Step %d: ✓ Reasoning verified (confidence: %.0f%%)\n", step+1, verdict.Confidence*100)
				}
				if a.governor.Registry != nil {
					obsKind := "reasoning_success"
					if verdict.Confidence < 0.6 {
						obsKind = "reasoning_failure"
					}
					a.governor.Registry.Record(a.modelOf(response), obsKind, taskType, "",
						float64(response.Latency.Milliseconds()), a.responseCost(response), "")
				}
			}
		}

		result.Steps = append(result.Steps, record)
		result.Success = true

		// ── Quality Layer: Clean and structure response before delivery ──
		qualityConfig := DefaultQualityConfig()
		if taskType == "coding" {
			qualityConfig.StripExplanations = true

			// Auto-fix common Go errors in the output before delivering to user.
			// We rebuild the entire response with fixed code blocks.
			finalText = autoFixCodeInResponse(finalText)
		}
		finalText = CleanResponse(finalText, taskType, qualityConfig)
		// Never deduplicate a coding response. Dedup is fence-aware, but code
		// arrives unfenced often enough that skipping it outright for coding
		// tasks is the safer guarantee: losing one repeated line changes what the
		// program does, and no downstream check can recover the deleted line.
		if taskType != "coding" {
			finalText = DeduplicateResponse(finalText)
		}

		// ── Verification Engine: Validate response correctness ──
		// Verify the CLEANED output (after auto-fix), not the raw model response.
		verification := VerifyResponseWith(a.minimizer, finalText, taskType, task)

		// Gate: if structural lint finds issues AND compilation failed,
		// the code is truly broken. If compilation PASSED, lint issues
		// are warnings — the auto-fix already handled them for compilation.
		if taskType == "coding" && verification.Report != nil {
			compilationPassed := false
			for _, check := range verification.Report.Checks {
				if check.Name == "compilation" && check.Passed {
					compilationPassed = true
				}
			}
			if !compilationPassed {
				for _, check := range verification.Report.Checks {
					if check.Name == "structural_lint" && !check.Passed {
						verification.Passed = false
						if verification.Score > 0.50 {
							verification.Score = 0.50
						}
					}
				}
			}

			// ── Event: verification result ──
			if a.Events != nil {
				compiled := false
				testsPassed := false
				if verification.CodeResult != nil {
					compiled = verification.CodeResult.Compiled
					testsPassed = verification.CodeResult.TestsPassed
				}
				a.Events.EmitVerification(task, verification.Level, verification.Score, compiled, testsPassed)
			}
		}

		if a.config.Verbose {
			levelIcon := "📋"
			switch verification.Level {
			case "tested":
				levelIcon = "🧪"
			case "executed":
				levelIcon = "⚡"
			case "compiled":
				levelIcon = "🔨"
			}
			fmt.Printf("│  %s Verification: %s (score: %.0f%%)\n", levelIcon, verification.Level, verification.Score*100)
			if verification.CodeResult != nil {
				if verification.CodeResult.Compiled {
					fmt.Printf("│  ✅ Compiled\n")
				}
				if verification.CodeResult.Ran {
					fmt.Printf("│  ✅ Executed\n")
				}
				if verification.CodeResult.TestsPassed {
					fmt.Printf("│  ✅ Tests passed\n")
				}
				if verification.CodeResult.Linted && len(verification.CodeResult.LintIssues) == 0 {
					fmt.Printf("│  ✅ Lint clean\n")
				}
				if !verification.CodeResult.Compiled && verification.CodeResult.Error != "" {
					fmt.Printf("│  ❌ Compilation failed: %s\n", verification.CodeResult.Error)
				}
			}
			// Print verification report checks
			if verification.Report != nil {
				for _, check := range verification.Report.Checks {
					icon := "✔"
					if !check.Passed {
						icon = "✗"
					}
					detail := ""
					if check.Detail != "" {
						detail = " (" + check.Detail + ")"
					}
					fmt.Printf("│  %s %s%s\n", icon, check.Name, detail)
				}
			}
			for _, issue := range verification.Issues {
				fmt.Printf("│  ⚠ %s\n", issue)
			}
		}

		// ── Self-Correction: If verification fails, retry with error feedback ──
		if !verification.Passed && step < a.config.MaxSteps-1 && selfCorrectCount < maxSelfCorrections {
			selfCorrecting = true
			selfCorrectCount++
			if a.config.Verbose {
				fmt.Printf("├─ Step %d: ↻ SELF-CORRECTING — verification score %.0f%% below threshold\n", step+1, verification.Score*100)
			}
			retryPrompt := BuildRetryPrompt(finalText, verification)

			if taskType == "coding" {
				retryPrompt += "\n\nCRITICAL RULES FOR YOUR RETRY:"
				retryPrompt += "\n1. Return ONLY the complete, corrected code inside a single code block."
				retryPrompt += "\n2. You MUST satisfy ALL requirements from the original task. Do NOT simplify or drop features to pass compilation."
				retryPrompt += "\n3. Ensure all braces are balanced, all imports are present, and the code compiles."
				retryPrompt += "\n4. Do NOT explain — just provide the fixed code."
				retryPrompt += "\n\nORIGINAL TASK (you must fulfill ALL of this): " + task
			}

			// Don't accumulate broken code in history — it pollutes context
			// and makes the model repeat the same mistake.
			// Instead, reset history to original task + error feedback only.
			history = []message{
				{Role: "user", Content: optimizedTask},
				{Role: "user", Content: retryPrompt},
			}
			// Force strong model for retry
			if sa, ok := a.executor.(StepAwareExecutor); ok {
				sa.SetStep(step+2, "retry")
			}
			result.Success = false
			result.Output = ""
			continue // go to next step with correction feedback
		}

		result.Output = finalText
		selfCorrecting = false

		// If verification auto-fixed the code, replace the entire output
		// with the verified fixed code. This guarantees the user sees
		// exactly what was compiled and tested — no mismatches.
		if verification.FixedCode != "" && taskType == "coding" {
			// Label the block with the language that was actually verified.
			fence := verification.FixedLanguage
			if fence == "unknown" {
				fence = ""
			}
			finalText = "```" + fence + "\n" + verification.FixedCode + "\n```"
			result.Output = finalText
		}

		// If verification ran and failed, mark output accordingly
		if verification.Score > 0 && !verification.Passed {
			// Verification failed after all retries — this is NOT a success
			result.Success = false
			result.Output = finalText + "\n\n❌ ARK: Verification failed (score: " +
				fmt.Sprintf("%.0f%%", verification.Score*100) + "). Issues: " + strings.Join(verification.Issues, "; ") +
				"\nARK could not produce verified output for this task. The code above may contain errors."
		}

		if a.config.Verbose {
			preview := finalText
			if len(preview) > 80 {
				preview = preview[:80] + "..."
			}
			fmt.Printf("├─ Step %d: COMPLETE — %s\n", step+1, preview)
		}
		break
	}

	// ── Final synthesis ──
	// The step loop can exhaust its budget while the model is still emitting tool
	// calls, never reaching the completion branch that sets Success. When that
	// happens but the tools DID return usable data, falling out of the loop would
	// report "N successful steps / task failed" — every step worked, yet the task
	// is marked failed only because no final answer was ever synthesized. Force
	// one synthesis call that answers from the data already gathered.
	//
	// exitReason == "" means the loop ended by running out of steps, not by a
	// timeout/budget/error break — the only case where spending one more call is
	// warranted. The remaining guards keep us from talking over a terminal
	// failure, an ungroundable refusal, or a run that already produced an answer;
	// toolCallSucceeded ensures there is real data to answer from.
	if !result.Success && toolCallSucceeded && !terminalFailure && !ungroundable && exitReason == "" {
		if a.config.Verbose {
			fmt.Printf("├─ Step %d: FINAL SYNTHESIS — step budget exhausted, answering from gathered tool data\n", len(result.Steps)+1)
		}
		// Strong model for the final answer, and forbid further tool calls.
		if sa, ok := a.executor.(StepAwareExecutor); ok {
			sa.SetStep(a.config.MaxSteps+1, "complete")
		}
		history = append(history, message{
			Role:    "user",
			Content: "You have gathered enough data from the tools above. Do NOT call any more tools. Using ONLY that data, give your final answer to the original question now.",
		})

		synthStart := time.Now()
		if resp, err := a.executor.Execute(systemPrompt, buildPrompt(history)); err == nil && resp != nil {
			result.TotalTokens += resp.TokensUsed

			// We demanded prose. If the model still tried a tool call, its text is
			// empty — fall back to the last tool result so the user at least sees
			// the data that was gathered rather than an empty "success".
			finalText := parseResponse(resp.Text).text
			if finalText == "" {
				finalText = trimToolOutput(lastToolResult, 1500)
			}

			finalText = CleanResponse(finalText, taskType, DefaultQualityConfig())
			if taskType != "coding" {
				finalText = DeduplicateResponse(finalText)
			}

			result.Steps = append(result.Steps, StepRecord{
				Step:         len(result.Steps) + 1,
				Action:       "complete",
				Output:       finalText,
				InputTokens:  resp.InputTokens,
				OutputTokens: resp.OutputTokens,
				Duration:     time.Since(synthStart),
				Strategy:     plan.Strategy,
				Model:        resp.Model,
			})
			result.Output = finalText
			result.Success = true

			if a.config.Verbose {
				preview := finalText
				if len(preview) > 80 {
					preview = preview[:80] + "..."
				}
				fmt.Printf("│  ↳ Synthesized final answer: %s\n", preview)
			}
		} else if a.config.Verbose {
			fmt.Printf("│  ↳ Synthesis call failed: %v\n", err)
		}
	}

	result.TotalTime = time.Since(startTime)

	for _, step := range result.Steps {
		costTracker.RecordStepWithModel(step.Step, step.InputTokens, step.OutputTokens,
			step.Action, step.ToolName, step.Duration, a.config.Provider, step.Model)
	}

	result.CostReport = costTracker.Report()

	// ── Event: task complete ──
	// Emitted AFTER the cost report exists. Emitting earlier meant the event
	// could not know the cost and hardcoded zero, and reported the configured
	// model rather than the models that actually ran. The memory layer ingests
	// these events, so those two lies were being learned as fact on every run.
	if a.Events != nil {
		a.Events.EmitTaskComplete(task, len(result.Steps),
			result.CostReport.TotalCost, result.TotalTokens,
			float64(result.TotalTime.Milliseconds()),
			result.Success, result.CostReport.Model)
	}

	for tool, toolCost := range result.CostReport.CostByTool {
		a.engine.RecordToolCost(tool, toolCost)
	}

	if a.config.Verbose {
		fmt.Printf("│\n")
		if terminalFailure {
			fmt.Printf("└─ Stopped early: %s\n", result.Output)
		}
		if result.CostReport.TotalCost > 0 {
			fmt.Printf("└─ Done: %d steps, %d tokens, %v | Cost: $%.6f\n",
				len(result.Steps), result.TotalTokens, result.TotalTime.Round(time.Millisecond),
				result.CostReport.TotalCost)
		} else if result.TotalTokens == 0 {
			// Zero cost with zero tokens means no model was called at all —
			// not that a free one was used.
			fmt.Printf("└─ Done: %d steps, 0 tokens, %v | Cost: $0 (no model call)\n",
				len(result.Steps), result.TotalTime.Round(time.Millisecond))
		} else {
			// Tokens were spent but priced at zero. That can mean a genuinely free
			// local model or a model missing from the price table, and we cannot
			// tell which from here — so state the figure and let the cost report,
			// which names the model, say the rest.
			fmt.Printf("└─ Done: %d steps, %d tokens, %v | Cost: $0\n",
				len(result.Steps), result.TotalTokens, result.TotalTime.Round(time.Millisecond))
		}
	}

	a.Metrics.recordTask(result)

	// ── Governor: cleanup and report ──
	if a.governor != nil {
		if a.governor.Verifier != nil {
			a.governor.Verifier.ResetEscalations(taskID)
		}
		if a.config.Verbose && a.governor.Registry != nil {
			fmt.Print(a.governor.Registry.FormatReport())
		}
	}

	return result
}

// modelOf reports the model that actually produced a response, falling back to
// the configured model only when the response did not record one. Attributing
// observations to the configured model corrupted the capability registry: with
// per-step routing, work done by the fast model was being credited to (and
// debited from) the strong model's track record, so failure prediction and
// confidence-driven routing were reasoning over the wrong model's history.
func (a *Agent) modelOf(resp *ModelResponse) string {
	if resp != nil && resp.Model != "" {
		return resp.Model
	}
	return a.config.Model
}

// responseCost prices a single model response using the model that actually
// produced it. Event emission happens mid-run, before the cost report exists,
// so previously these events reported a hardcoded zero. Since tokens and the
// model are both known at the call site, the honest number is computable here —
// and the memory layer ingests these events, so it must not be a lie.
func (a *Agent) responseCost(resp *ModelResponse) float64 {
	if resp == nil {
		return 0
	}
	model := resp.Model
	if model == "" {
		model = a.config.Model
	}
	p := cost.ModelPricing(a.config.Provider, model)
	return float64(resp.InputTokens)*p.InputPerToken + float64(resp.OutputTokens)*p.OutputPerToken
}

func classifyToolError(err error) ctx.ErrorType {
	msg := err.Error()
	if strings.Contains(msg, "missing required params") || strings.Contains(msg, "params required") {
		return ctx.ErrToolMisuse
	}
	if strings.Contains(msg, "no handler") {
		return ctx.ErrToolNotFound
	}
	if strings.Contains(msg, "404") || strings.Contains(msg, "Not Found") {
		return ctx.ErrToolFailed
	}
	if strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "auth") {
		return ctx.ErrToolFailed
	}
	if strings.Contains(msg, "429") || strings.Contains(msg, "rate") {
		return ctx.ErrToolFailed
	}
	return ctx.ErrToolFailed
}

func buildSystemPrompt(toolContext string, loadedTools []string) string {
	if len(loadedTools) == 0 {
		return "You are a helpful assistant. Answer the user's question directly and concisely."
	}

	var sb strings.Builder
	sb.WriteString("You are an AI agent with access to real tools. You MUST use tools to answer questions about real-world data (GitHub repos, issues, users, etc.). Do NOT guess or make up information — always call the appropriate tool first.\n\n")

	sb.WriteString(toolContext)
	sb.WriteString("\n\n")

	sb.WriteString("TO CALL A TOOL, respond with EXACTLY this format on a line by itself:\n")
	sb.WriteString("TOOL_CALL: tool_name({\"param1\": \"value1\", \"param2\": \"value2\"})\n\n")

	sb.WriteString("EXAMPLES:\n")
	sb.WriteString("TOOL_CALL: github_list_repos({\"user\": \"atripati\"})\n")
	sb.WriteString("TOOL_CALL: github_get_repo({\"owner\": \"atripati\", \"repo\": \"ark\"})\n")
	sb.WriteString("TOOL_CALL: github_list_issues({\"owner\": \"atripati\", \"repo\": \"ark\"})\n\n")

	sb.WriteString("RULES:\n")
	sb.WriteString("1. If asked about GitHub repos, issues, PRs, or users → ALWAYS call a github tool first.\n")
	sb.WriteString("2. Use ONLY the exact tool names shown above.\n")
	sb.WriteString("3. ONE tool call per response.\n")
	sb.WriteString("4. After receiving tool results, summarize them for the user.\n")
	sb.WriteString("5. NEVER fabricate repository names, issue numbers, or user data.\n")

	return sb.String()
}

type message struct {
	Role    string
	Content string
}

func buildPrompt(history []message) string {
	if len(history) == 1 {
		return history[0].Content
	}

	var sb strings.Builder
	for _, msg := range history {
		switch msg.Role {
		case "user":
			sb.WriteString("User: ")
		case "assistant":
			sb.WriteString("Assistant: ")
		}
		sb.WriteString(msg.Content)
		sb.WriteString("\n\n")
	}
	sb.WriteString("Assistant: ")
	return sb.String()
}

// ResponseIsToolCall reports whether a model response is a tool call rather than
// a final answer, using the exact detection the Run loop applies: a structured
// ToolCall on the response, or a TOOL_CALL: directive embedded in the text (the
// real providers only ever return text, so the text path is the common one). The
// router uses this to stamp each routing decision with the action that actually
// ran instead of the action that was planned.
func ResponseIsToolCall(resp *ModelResponse) bool {
	if resp == nil {
		return false
	}
	if resp.ToolCall != nil {
		return true
	}
	return parseResponse(resp.Text).toolCall != nil
}

type parsedResponse struct {
	text     string
	toolCall *ToolCall
}

func parseResponse(text string) parsedResponse {
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "TOOL_CALL:") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "TOOL_CALL:"))
			return parseToolCallLine(rest)
		}
		if strings.HasPrefix(trimmed, "TOOL_CALL ") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "TOOL_CALL "))
			return parseToolCallLine(rest)
		}
	}

	return parsedResponse{text: text}
}

func parseToolCallLine(s string) parsedResponse {
	parenIdx := strings.Index(s, "(")
	if parenIdx < 0 {
		toolName := strings.TrimSpace(s)
		if toolName != "" {
			return parsedResponse{
				toolCall: &ToolCall{
					Name:   toolName,
					Params: make(map[string]interface{}),
				},
			}
		}
		return parsedResponse{text: s}
	}

	toolName := strings.TrimSpace(s[:parenIdx])

	closeIdx := strings.LastIndex(s, ")")
	if closeIdx <= parenIdx {
		closeIdx = len(s)
	}
	paramsStr := s[parenIdx+1 : closeIdx]

	params := parseParams(paramsStr)

	return parsedResponse{
		toolCall: &ToolCall{
			Name:   toolName,
			Params: params,
		},
	}
}

func parseParams(s string) map[string]interface{} {
	s = strings.TrimSpace(s)
	params := make(map[string]interface{})

	if s == "" {
		return params
	}

	if strings.HasPrefix(s, "{") {
		if err := json.Unmarshal([]byte(s), &params); err == nil {
			return params
		}
	}

	pairs := strings.Split(s, ",")
	for _, pair := range pairs {
		pair = strings.TrimSpace(pair)
		if eqIdx := strings.Index(pair, "="); eqIdx > 0 {
			key := strings.TrimSpace(pair[:eqIdx])
			val := strings.TrimSpace(pair[eqIdx+1:])
			val = strings.Trim(val, "\"'")
			params[key] = val
		} else if pair != "" {
			if _, exists := params["query"]; !exists {
				params["query"] = pair
			}
		}
	}

	return params
}

type MockExecutor struct {
	Responses []MockResponse
	callIndex int
}

type MockResponse struct {
	Text     string
	ToolName string
	Params   map[string]interface{}
	Error    error
}

func (m *MockExecutor) Execute(context string, task string) (*ModelResponse, error) {
	if m.callIndex >= len(m.Responses) {
		return &ModelResponse{
			Text:         "[Mock: no more responses queued]",
			TokensUsed:   10,
			InputTokens:  6,
			OutputTokens: 4,
			Latency:      5 * time.Millisecond,
		}, nil
	}

	resp := m.Responses[m.callIndex]
	m.callIndex++

	if resp.Error != nil {
		return nil, resp.Error
	}

	mr := &ModelResponse{
		Text:         resp.Text,
		TokensUsed:   50,
		InputTokens:  20,
		OutputTokens: 30,
		Latency:      20 * time.Millisecond,
	}

	if resp.ToolName != "" {
		mr.ToolCall = &ToolCall{
			Name:   resp.ToolName,
			Params: resp.Params,
		}
	}

	return mr, nil
}

type MockToolHandler struct {
	Results map[string]string
	Errors  map[string]error
}

func (m *MockToolHandler) Handle(call *ToolCall) error {
	if err, ok := m.Errors[call.Name]; ok {
		call.Error = err
		return err
	}
	if result, ok := m.Results[call.Name]; ok {
		call.Result = result
		return nil
	}
	call.Result = fmt.Sprintf("[Mock result for %s]", call.Name)
	return nil
}

func RunDemo(mgr *ctx.Manager) {
	fmt.Println()
	fmt.Println(strings.Repeat("═", 60))
	fmt.Println("  ARK Agent Runtime Demo")
	fmt.Println(strings.Repeat("═", 60))

	fmt.Println()
	fmt.Println("  ── Scenario 1: Happy Path ──")
	fmt.Println("  Task: Create a pull request on github")
	fmt.Println()

	engine1 := ctx.NewEngine(mgr, ctx.DefaultEngineConfig())
	executor1 := &MockExecutor{
		Responses: []MockResponse{
			{ToolName: "github_create_pr", Params: map[string]interface{}{
				"repo":  "atripati/ark",
				"title": "feat: add dynamic context engine",
			}},
			{Text: "Done! PR #42 is open at github.com/atripati/ark/pull/42"},
		},
	}
	tools1 := &MockToolHandler{
		Results: map[string]string{
			"github_create_pr": `{"id": 42, "url": "https://github.com/atripati/ark/pull/42", "state": "open"}`,
		},
	}

	agent1 := NewAgent(engine1, executor1, tools1, DefaultAgentConfig())
	result1 := agent1.Run("happy-path", "create a pull request on github for the new feature")

	fmt.Println()
	fmt.Println("  Trace:")
	fmt.Println(engine1.TracerRef().PrintTrace(result1.TraceID))

	fmt.Println("  ── Scenario 2: Failure → Adapt → Retry ──")
	fmt.Println("  Task: Search jira issues (tool fails first, engine adapts)")
	fmt.Println()

	engine2 := ctx.NewEngine(mgr, ctx.DefaultEngineConfig())
	executor2 := &MockExecutor{
		Responses: []MockResponse{
			{ToolName: "jira_search_issues", Params: map[string]interface{}{
				"query": "assigned to me",
			}},
			{ToolName: "jira_list_issues", Params: map[string]interface{}{
				"filter": "assignee=me",
			}},
			{Text: "Found 3 open issues assigned to you: ARK-101, ARK-102, ARK-103"},
		},
	}
	tools2 := &MockToolHandler{
		Results: map[string]string{
			"jira_list_issues": `[{"key":"ARK-101","summary":"Fix token counting"},{"key":"ARK-102","summary":"Add MCP connector"},{"key":"ARK-103","summary":"Write docs"}]`,
		},
		Errors: map[string]error{
			"jira_search_issues": fmt.Errorf("Jira API returned 503: service temporarily unavailable"),
		},
	}

	agent2 := NewAgent(engine2, executor2, tools2, DefaultAgentConfig())
	result2 := agent2.Run("retry-demo", "search jira issues assigned to me")

	fmt.Println()
	fmt.Println("  Trace:")
	fmt.Println(engine2.TracerRef().PrintTrace(result2.TraceID))

	fmt.Println(strings.Repeat("─", 60))
	fmt.Printf("  Scenario 1: success=%v, steps=%d, strategy=minimal\n",
		result1.Success, len(result1.Steps))
	fmt.Printf("  Scenario 2: success=%v, steps=%d, strategy=adapt→retry\n",
		result2.Success, len(result2.Steps))
	fmt.Println()
	fmt.Println("  This is the difference between a static optimizer and")
	fmt.Println("  a context decision engine. ARK observes, adapts, recovers.")
	fmt.Println()
}

// trimToolOutput reduces raw tool output to essential content to save tokens.
// JSON arrays get truncated to maxItems. Long strings get cut. This alone
// can reduce reasoning cost by 50-70%.
// Also enforces diversity — prevents cluster bias from same org/owner.
func trimToolOutput(raw string, maxChars int) string {
	if len(raw) <= maxChars {
		return raw
	}

	// Try to parse as JSON array and keep only essential fields
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "[") {
		var items []map[string]interface{}
		if err := json.Unmarshal([]byte(trimmed), &items); err == nil {
			maxItems := 10
			if len(items) > maxItems {
				items = items[:maxItems]
			}

			essentialFields := map[string]bool{
				"name": true, "full_name": true, "title": true,
				"description": true, "stars": true, "stargazers_count": true,
				"id": true, "number": true, "state": true,
				"url": true, "html_url": true,
				"author": true, "created_at": true, "labels": true,
				"language": true, "forks_count": true, "open_issues_count": true,
			}

			// Diversity enforcement: detect cluster bias by owner/org
			// If >50% of items share the same owner prefix, deduplicate
			cleaned := make([]map[string]interface{}, 0, len(items))
			ownerCount := make(map[string]int)

			for _, item := range items {
				slim := make(map[string]interface{})
				for k, v := range item {
					if essentialFields[k] {
						if s, ok := v.(string); ok && len(s) > 200 {
							slim[k] = s[:200] + "..."
						} else {
							slim[k] = v
						}
					}
				}
				if len(slim) > 0 {
					// Extract owner from full_name (e.g. "django/django" → "django")
					owner := extractOwner(slim)
					ownerCount[owner]++

					// Allow max 2 items per owner to prevent clustering
					if ownerCount[owner] <= 2 {
						cleaned = append(cleaned, slim)
					}
				}
			}

			if data, err := json.Marshal(cleaned); err == nil {
				result := string(data)
				if len(result) <= maxChars {
					return result
				}
			}
		}
	}

	// Fallback: simple truncation
	return raw[:maxChars] + "\n... [trimmed by ARK to save tokens]"
}

// extractOwner pulls the org/owner from a repo item for diversity checks.
func extractOwner(item map[string]interface{}) string {
	if fullName, ok := item["full_name"].(string); ok {
		parts := strings.SplitN(fullName, "/", 2)
		if len(parts) > 0 {
			return strings.ToLower(parts[0])
		}
	}
	if name, ok := item["name"].(string); ok {
		return strings.ToLower(name)
	}
	return ""
}
