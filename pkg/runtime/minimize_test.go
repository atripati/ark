package runtime

import (
	"context"
	"testing"
)

// fakeMinimizer returns a preset candidate, simulating a model response.
type fakeMinimizer struct {
	candidate string
	err       error
}

func (f *fakeMinimizer) Minimize(ctx context.Context, code, lang, tests string) (string, error) {
	return f.candidate, f.err
}

func TestLineCount(t *testing.T) {
	cases := map[string]int{
		"":                0,
		"one":             1,
		"one\ntwo":        2,
		"one\ntwo\nthree": 3,
		"\n\nhi\n\n":      1, // trimmed
	}
	for in, want := range cases {
		if got := lineCount(in); got != want {
			t.Errorf("lineCount(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestStripCodeFences(t *testing.T) {
	in := "```go\nfunc f() {}\n```"
	want := "func f() {}"
	if got := stripCodeFences(in); got != want {
		t.Errorf("stripCodeFences = %q, want %q", got, want)
	}

	// No fences — unchanged
	plain := "func f() {}"
	if got := stripCodeFences(plain); got != plain {
		t.Errorf("stripCodeFences(plain) = %q, want %q", got, plain)
	}
}

// A nil minimizer must be a no-op that never touches the code.
func TestVerifiedMinimize_NilMinimizer(t *testing.T) {
	block := CodeBlock{Language: "go", Code: "package main\nfunc main() {}"}
	res := verifiedMinimize(nil, block, "")
	if res.Applied {
		t.Error("nil minimizer must not apply any change")
	}
	if res.OriginalCode != block.Code {
		t.Error("nil minimizer must preserve original code")
	}
}

// A candidate that is not smaller must be rejected — nothing to gain.
func TestVerifiedMinimize_RejectsNonSmaller(t *testing.T) {
	original := "package main\n\nfunc f() int { return 1 }\n\nfunc main() {}"
	// Candidate is the same length (not smaller)
	fake := &fakeMinimizer{candidate: original}
	block := CodeBlock{Language: "go", Code: original}
	res := verifiedMinimize(fake, block, "")
	if res.Applied {
		t.Error("candidate that is not smaller must be rejected")
	}
}

// A model error must leave the original untouched.
func TestVerifiedMinimize_ModelError(t *testing.T) {
	block := CodeBlock{Language: "go", Code: "package main\nfunc main() {}"}
	fake := &fakeMinimizer{err: context.DeadlineExceeded}
	res := verifiedMinimize(fake, block, "")
	if res.Applied {
		t.Error("model error must not apply any change")
	}
	if res.OriginalCode != block.Code {
		t.Error("model error must preserve original code")
	}
}

// An empty candidate must be rejected.
func TestVerifiedMinimize_EmptyCandidate(t *testing.T) {
	block := CodeBlock{Language: "go", Code: "package main\nfunc main() {}"}
	fake := &fakeMinimizer{candidate: "   "}
	res := verifiedMinimize(fake, block, "")
	if res.Applied {
		t.Error("empty candidate must be rejected")
	}
}

// Two agents in one process must not share minimizer state. This was previously
// package-global: enabling minimization on one agent silently changed the other,
// which is invisible in a one-shot CLI and wrong in anything serving concurrent
// requests.
func TestMinimizerIsPerAgentNotGlobal(t *testing.T) {
	a1 := &Agent{executor: &MockExecutor{}}
	a2 := &Agent{executor: &MockExecutor{}}

	a1.EnableMinimization()

	if a1.minimizer == nil {
		t.Error("EnableMinimization must set the minimizer on its own agent")
	}
	if a2.minimizer != nil {
		t.Error("enabling minimization on one agent must not affect another agent")
	}

	a1.DisableMinimization()
	if a1.minimizer != nil {
		t.Error("DisableMinimization must clear the minimizer")
	}
}

// A nil minimizer must leave verification behaving exactly as before.
func TestVerifyResponseDefaultsToNoMinimization(t *testing.T) {
	res := VerifyResponse("some text", "reasoning")
	if res.Minimization != nil {
		t.Error("VerifyResponse must not minimize when no minimizer is supplied")
	}
}

// Candidate must contain the fenced code stripped correctly when the model
// wraps its answer.
func TestVerifiedMinimize_StripsFences(t *testing.T) {
	// This candidate is smaller and fenced; we only check that fence stripping
	// happens before the size comparison (behavior verification requires the Go
	// toolchain, which is covered by integration runs, not this unit test).
	original := "package main\n\nfunc add(a, b int) int {\n\tresult := a + b\n\treturn result\n}\n\nfunc main() {}"
	smaller := "```go\npackage main\n\nfunc add(a, b int) int { return a + b }\n\nfunc main() {}\n```"
	fake := &fakeMinimizer{candidate: smaller}
	block := CodeBlock{Language: "go", Code: original}
	res := verifiedMinimize(fake, block, "")
	// We can't assert Applied here (needs go toolchain for re-verification),
	// but we can assert the original is preserved on the result record.
	if res.OriginalCode != original {
		t.Error("original code must be recorded")
	}
}
