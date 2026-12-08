package runtime

import (
	"strings"
	"testing"
	"time"

	ctx "github.com/atripati/ark/pkg/context"
)

// newToollessAgent builds an agent whose context engine has no tools at all.
// withheld reports whether ARK removed a capability it would otherwise have
// offered (a blocked credential) — as opposed to simply never having had one.
func newToollessAgent(exec Executor, withheld bool) *Agent {
	mgr := ctx.NewManager(ctx.DefaultBudget(200000))
	engine := ctx.NewEngine(mgr, ctx.DefaultEngineConfig())
	return NewAgent(engine, exec, &MockToolHandler{}, AgentConfig{
		MaxSteps: 5, MaxRetriesPerTool: 3, TotalTimeout: 30 * time.Second,
		Provider: "openai", Model: "gpt-4o",
		CapabilitiesWithheld: withheld,
	})
}

// The failure this guards against, observed in a real run: a blocked credential
// left zero tools registered, the grounding gate (which only fired when tools
// WERE loaded) was skipped, and the model answered a data question from its own
// recollection. ARK printed fabricated GitHub star counts and reported
// "Task completed successfully".
//
// Producing confident wrong data and calling it success is the worst outcome
// this runtime can have — strictly worse than wasted retries or an honest error.
func TestWithheldCapabilityRefusesInsteadOfFabricating(t *testing.T) {
	agent := newToollessAgent(&MockExecutor{
		Responses: []MockResponse{
			{Text: "1. Django - 89.1k stars\n2. Flask - 66.7k stars\n3. FastAPI - 60.4k stars"},
		},
	}, true)

	result := agent.Run("test", "find the top 3 most popular Python web frameworks on GitHub")

	if result.Success {
		t.Error("a task whose grounding capability was withheld must NOT be reported as successful")
	}
	if strings.Contains(result.Output, "Django") {
		t.Error("the model's ungrounded recollection must not be returned as the answer")
	}
	found := false
	for _, s := range result.Steps {
		if s.Action == "ungroundable" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an 'ungroundable' step, got %+v", result.Steps)
	}
}

// Refusing must cost nothing: the check happens before the loop, so no model
// call is made at all.
func TestWithheldCapabilitySpendsNothing(t *testing.T) {
	agent := newToollessAgent(&MockExecutor{
		Responses: []MockResponse{{Text: "fabricated answer"}},
	}, true)

	result := agent.Run("test", "find the top 3 most popular Python web frameworks on GitHub")

	if result.TotalTokens != 0 {
		t.Errorf("a refused task must not spend tokens, got %d", result.TotalTokens)
	}
	if result.CostReport != nil && result.CostReport.TotalCost != 0 {
		t.Errorf("a refused task must cost $0, got $%.6f", result.CostReport.TotalCost)
	}
}

// The counterweight, and the reason the refusal must be narrow: an agent that
// simply has no tools configured is a plain model, and plenty of legitimate
// questions ("what is 2 plus 2") classify as retrieval while needing no external
// data at all. Refusing those would be its own failure. Nothing was withheld
// here, so the task must proceed.
func TestNoToolsButNothingWithheldStillAnswers(t *testing.T) {
	agent := newToollessAgent(&MockExecutor{
		Responses: []MockResponse{{Text: "The answer is 4."}},
	}, false)

	result := agent.Run("test", "what is 2 plus 2")

	if !result.Success {
		t.Error("a toolless agent with nothing withheld must still answer questions that need no tools")
	}
	for _, s := range result.Steps {
		if s.Action == "ungroundable" {
			t.Fatal("must not refuse when no capability was withheld")
		}
	}
}

// Tasks answered from the prompt itself need no tools and must run even when a
// capability was withheld — a blocked GitHub token has no bearing on whether the
// model can write a function.
func TestCodingTaskRunsDespiteWithheldCapability(t *testing.T) {
	agent := newToollessAgent(&MockExecutor{
		Responses: []MockResponse{{Text: "func add(a, b int) int { return a + b }"}},
	}, true)

	result := agent.Run("test", "write a Go function that adds two integers")

	for _, s := range result.Steps {
		if s.Action == "ungroundable" {
			t.Fatal("a coding task needs no tool grounding and must not be refused")
		}
	}
}
