package runtime

import (
	"context"
	"strings"
)

// Minimizer produces a smaller, behavior-identical version of a piece of code.
//
// It is injected into the verification pipeline rather than called directly so
// that the verification layer stays decoupled from the model layer: verify.go
// depends only on this interface, never on a concrete model provider. If no
// Minimizer is wired in, verification behaves exactly as it did before — the
// minimization step is skipped entirely.
type Minimizer interface {
	// Minimize returns a smaller version of code that must preserve behavior.
	// lang is the source language ("go", "python", "javascript"). tests is the
	// auto-generated test source that the minimized code must still pass; it is
	// passed so the model understands exactly what behavior must be preserved.
	// Implementations should prefer the cheap/fast model — this is a mechanical
	// rewrite, not deep reasoning.
	Minimize(ctx context.Context, code, lang, tests string) (string, error)
}

// MinimizeResult records the outcome of a minimization attempt. It is surfaced
// on the verification result so callers get a measurable, auditable record:
// what the model first produced, what it was reduced to, and by how much. The
// OriginalCode field is also the seed of ARK's production-debuggability story —
// the developer can always recover exactly what was generated before reduction.
type MinimizeResult struct {
	Applied       bool    `json:"applied"`
	OriginalCode  string  `json:"original_code,omitempty"`
	MinimizedCode string  `json:"minimized_code,omitempty"`
	OriginalLines int     `json:"original_lines"`
	FinalLines    int     `json:"final_lines"`
	Reduction     float64 `json:"reduction_pct"`
}

// verifiedMinimize attempts to shrink already-verified code. It is safe by
// construction: the smaller candidate is adopted ONLY if it passes the exact
// same execution + test harness the original passed AND is genuinely smaller.
// On any doubt — model error, candidate fails re-verification, candidate not
// smaller — the original is kept unchanged. Minimization can never make the
// delivered code worse.
//
// This is only ever called from the branch where the original already reached
// TestsPassed, so a real test exists to protect behavior (the conservative
// policy: never minimize code we cannot prove behavior-identical).
func verifiedMinimize(m Minimizer, block CodeBlock, tests string) MinimizeResult {
	res := MinimizeResult{
		OriginalCode:  block.Code,
		OriginalLines: lineCount(block.Code),
		FinalLines:    lineCount(block.Code),
	}
	if m == nil {
		return res
	}

	// One cheap model call to produce a smaller candidate.
	candidate, err := m.Minimize(context.Background(), block.Code, block.Language, tests)
	if err != nil || strings.TrimSpace(candidate) == "" {
		return res // keep original on any error
	}
	candidate = stripCodeFences(candidate)

	// Must actually be smaller — otherwise there is nothing to gain.
	if lineCount(candidate) >= lineCount(block.Code) {
		return res
	}

	// Re-verify the candidate through the IDENTICAL harness. This is the safety
	// net: if minimization changed behavior in any way, the same auto-generated
	// tests that guarded the original will fail here and we discard the candidate.
	recheck := executeAndTest(CodeBlock{Language: block.Language, Code: candidate})
	if recheck == nil || !recheck.Compiled || !recheck.Ran || !recheck.TestsPassed {
		return res // candidate broke something — keep original
	}

	// Candidate is proven behavior-identical and smaller. Adopt it.
	res.Applied = true
	res.MinimizedCode = candidate
	res.FinalLines = lineCount(candidate)
	if res.OriginalLines > 0 {
		res.Reduction = float64(res.OriginalLines-res.FinalLines) / float64(res.OriginalLines) * 100
	}
	return res
}

func lineCount(code string) int {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "\n") + 1
}

// stripCodeFences removes surrounding ```lang ... ``` markers if the model
// wrapped its answer in a fenced block.
func stripCodeFences(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) < 2 {
		return s
	}
	// Drop first fence line
	lines = lines[1:]
	// Drop trailing fence line if present
	if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "```" {
		lines = lines[:len(lines)-1]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
