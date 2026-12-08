package runtime

import "testing"

// Diagnostic and regression guard.
//
// Across many runs, ARK delivered isPrime with an empty guard body — `if n%i == 0 { }` —
// and, on the first attempt, an "errors imported and not used" compile error. An
// unused import together with an empty block is the signature of a statement
// having been REMOVED: the model imported errors because it used it, and the
// usage is gone.
//
// The auto-fix pass rewrites code before verification, so it is the prime
// suspect. Whatever else it does, it must never alter code that is already
// correct. If these fail, the corruption is in autofix; if they pass, autofix is
// exonerated and the defect originates upstream.
func TestAutoFixLeavesCorrectCodeWithErrorUnchanged(t *testing.T) {
	correct := `package main

import "errors"

func isPrime(n int) (bool, error) {
	if n < 2 {
		return false, errors.New("number must be greater than 1")
	}
	for i := 2; i*i <= n; i++ {
		if n%i == 0 {
			return false, nil
		}
	}
	return true, nil
}`

	got := AutoFixGoCode(correct)
	if got != correct {
		t.Errorf("auto-fix modified correct code\n--- BEFORE ---\n%s\n--- AFTER ---\n%s", correct, got)
	}
}

func TestAutoFixLeavesSimpleCorrectCodeUnchanged(t *testing.T) {
	correct := `package main

func isPrime(n int) bool {
	if n < 2 {
		return false
	}
	for i := 2; i*i <= n; i++ {
		if n%i == 0 {
			return false
		}
	}
	return true
}`

	got := AutoFixGoCode(correct)
	if got != correct {
		t.Errorf("auto-fix modified correct code\n--- BEFORE ---\n%s\n--- AFTER ---\n%s", correct, got)
	}
}

// Code that genuinely uses err must keep its error handling intact.
func TestAutoFixPreservesRealErrorHandling(t *testing.T) {
	correct := `package main

import "os"

func readIt(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return data, nil
}`

	got := AutoFixGoCode(correct)
	if got != correct {
		t.Errorf("auto-fix modified correct code\n--- BEFORE ---\n%s\n--- AFTER ---\n%s", correct, got)
	}
}
