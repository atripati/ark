package runtime

import (
	"strings"
	"testing"
)

// The bug this guards against, reproduced exactly.
//
// DeduplicateResponse dropped any line it had already seen. In a correct
// primality check `return false` appears twice — once for n < 2, once inside the
// loop — and is 12 characters, so it missed the short-line exemption. The second
// was deleted, leaving `if n%i == 0 { }`, and the function reported every number
// as prime.
//
// ARK then verified the code it had just corrupted, failed it, retried with the
// stronger model, and corrupted the retry identically. The self-correction loop
// could never win, because the damage happened after the model every time.
func TestDeduplicateDoesNotDestroyRepeatedCodeLines(t *testing.T) {
	response := "```go\nfunc isPrime(n int) bool {\n\tif n < 2 {\n\t\treturn false\n\t}\n\tfor i := 2; i*i <= n; i++ {\n\t\tif n%i == 0 {\n\t\t\treturn false\n\t\t}\n\t}\n\treturn true\n}\n```"

	got := DeduplicateResponse(response)

	if strings.Count(got, "return false") != 2 {
		t.Errorf("both `return false` statements must survive; got:\n%s", got)
	}
	if got != response {
		t.Errorf("code inside a fence must pass through untouched\n--- BEFORE ---\n%s\n--- AFTER ---\n%s", response, got)
	}
}

// Repetition is normal and meaningful in code.
func TestDeduplicatePreservesRepeatedReturnNil(t *testing.T) {
	response := "```go\nfunc f(a, b int) error {\n\tif a > 0 {\n\t\treturn nil\n\t}\n\tif b > 0 {\n\t\treturn nil\n\t}\n\treturn errors.New(\"neither\")\n}\n```"

	if got := DeduplicateResponse(response); got != response {
		t.Errorf("repeated statements inside code must be preserved:\n%s", got)
	}
}

// The feature still does its job outside code: genuinely repeated prose is
// collapsed.
func TestDeduplicateStillRemovesRepeatedProse(t *testing.T) {
	text := "This sentence is long enough to dedupe.\nThis sentence is long enough to dedupe.\nSomething else entirely here."

	got := DeduplicateResponse(text)
	if strings.Count(got, "This sentence is long enough to dedupe.") != 1 {
		t.Errorf("repeated prose should still be collapsed, got:\n%s", got)
	}
	if !strings.Contains(got, "Something else entirely here.") {
		t.Errorf("distinct prose must be kept, got:\n%s", got)
	}
}

// A response mixing prose and code must dedupe only the prose half.
func TestDeduplicateHandlesMixedProseAndCode(t *testing.T) {
	text := "Here is the explanation line one.\nHere is the explanation line one.\n```go\nif a {\n\treturn nil\n}\nif b {\n\treturn nil\n}\n```"

	got := DeduplicateResponse(text)
	if strings.Count(got, "Here is the explanation line one.") != 1 {
		t.Errorf("prose should be deduplicated, got:\n%s", got)
	}
	if strings.Count(got, "return nil") != 2 {
		t.Errorf("code inside the fence must be untouched, got:\n%s", got)
	}
}
