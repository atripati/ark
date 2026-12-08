package runtime

import (
	"context"
	"fmt"
)

// ModelMinimizer is the model-backed implementation of the Minimizer interface.
// It wraps an Executor (the same abstraction the agent uses to call a model) and
// asks it to produce the smallest behavior-preserving version of a piece of code.
//
// It lives in the runtime layer, where the model provider already exists, and is
// passed into the verification layer by the agent that owns it. This keeps verify.go
// free of any model dependency.
type ModelMinimizer struct {
	exec Executor
}

// NewModelMinimizer builds a minimizer backed by the given Executor. Pass the
// fast/cheap executor — minimization is a mechanical rewrite, not deep reasoning,
// so it should not cost strong-model tokens.
func NewModelMinimizer(exec Executor) *ModelMinimizer {
	return &ModelMinimizer{exec: exec}
}

const minimizeSystemPrompt = `You are a code minimizer. You are given a piece of working code that already passes its tests. Rewrite it to be as small and clean as possible WITHOUT changing its behavior.

Rules:
- Preserve every function signature and exported name exactly — callers depend on them.
- Preserve behavior exactly. The rewritten code must pass the same tests.
- Prefer standard-library functions over hand-written equivalents.
- Remove dead code, redundant variables, and needless intermediate steps.
- Keep it readable. Do NOT golf, do NOT sacrifice clarity for character count.
- Do NOT add comments, explanations, or markdown. Output ONLY the raw code.

If the code is already minimal, output it unchanged.`

// Minimize implements the Minimizer interface. It returns the model's smaller
// candidate as raw code (the caller re-verifies it before trusting it, so this
// method does not need to guarantee correctness — only to attempt reduction).
func (m *ModelMinimizer) Minimize(ctx context.Context, code, lang, tests string) (string, error) {
	if m.exec == nil {
		return "", fmt.Errorf("minimizer: no executor")
	}

	prompt := fmt.Sprintf(
		"Language: %s\n\nWorking code to minimize:\n```%s\n%s\n```\n\nThe code must continue to pass these tests:\n```\n%s\n```\n\nOutput ONLY the minimized code, no fences, no commentary.",
		lang, lang, code, tests,
	)

	resp, err := m.exec.Execute(minimizeSystemPrompt, prompt)
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", fmt.Errorf("minimizer: empty response")
	}
	return resp.Text, nil
}
