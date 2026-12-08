package runtime

import (
	"strings"
	"testing"
)

// A data question must never be classified as coding just because it uses
// coding vocabulary: coding tasks skip the grounding gate, so a misclassified
// lookup would be answered from the model's recollection instead of a tool.
func TestClassifyTaskType_LookupWithCodingVocabularyIsNotCoding(t *testing.T) {
	lookups := []string{
		"find the top algorithm repos on github",
		"which repos implement raft, rank by stars",
		"list open issues that mention debug logging in openai/whisper",
		"search github for unit test frameworks",
		"what is the most popular http handler library",
	}
	for _, q := range lookups {
		if got := classifyTaskType(q); got == "coding" {
			t.Errorf("%q classified as coding; a lookup must stay grounded", q)
		}
	}
}

// Explicit authoring intent stays coding even when the task also contains
// ranking words or many commas.
func TestClassifyTaskType_AuthoringIntentIsCoding(t *testing.T) {
	coding := []string{
		"write a function that returns the top k elements of a slice",
		"write a go function that reads a csv file, handles empty files, malformed rows, and returns structured errors",
		"implement a rate limiter",
		"debug this function: func add(a, b int) int { return a - b }",
		"refactor the parser to use a state machine",
		"create a function to find the best match in a list",
	}
	for _, q := range coding {
		if got := classifyTaskType(q); got != "coding" {
			t.Errorf("%q classified as %q, want coding", q, got)
		}
	}
}

// The Go auto-fixer and Go fulfillment checks must not run on other languages.
func TestVerify_NonGoCodeIsNotTreatedAsGo(t *testing.T) {
	py := "```python\nimport requests\n\ndef fetch(url):\n    return requests.get(url).json()\n```"
	res := VerifyResponse(py, "coding", "write a python function that fetches json from an http endpoint")

	if res.FixedCode != "" {
		t.Errorf("Go auto-fix must not rewrite Python code, got FixedCode=%q", res.FixedCode)
	}
	for _, issue := range res.Issues {
		if strings.Contains(issue, "net/http") || strings.Contains(issue, "encoding/json") {
			t.Errorf("Python code failed a Go-only requirement: %s", issue)
		}
	}
	if res.Report != nil {
		for _, c := range res.Report.Checks {
			if c.Name == "task_fulfillment" {
				t.Errorf("task_fulfillment is Go-only and must make no claim about Python (passed=%v)", c.Passed)
			}
		}
	}
}

func TestIsGoBlock(t *testing.T) {
	cases := []struct {
		block CodeBlock
		want  bool
	}{
		{CodeBlock{Language: "go", Code: "x := 1"}, true},
		{CodeBlock{Language: "unknown", Code: "func add(a, b int) int { return a + b }"}, true},
		{CodeBlock{Language: "unknown", Code: "print('hi')"}, false},
		{CodeBlock{Language: "python", Code: "def f(): pass"}, false},
		{CodeBlock{Language: "javascript", Code: "const f = () => 1"}, false},
	}
	for _, c := range cases {
		if got := isGoBlock(c.block); got != c.want {
			t.Errorf("isGoBlock(%q/%q) = %v, want %v", c.block.Language, c.block.Code, got, c.want)
		}
	}
}

// When verification replaces the output with fixed code, the block is labelled
// with the language that was verified.
func TestVerify_FixedCodeCarriesItsLanguage(t *testing.T) {
	broken := "```go\npackage main\n\nimport \"os\"\n\nfunc read(p string) ([]byte, error) {\n\tdata, err := os.ReadFile(p)\n\t}\n\treturn data, nil\n}\n```"
	res := VerifyResponse(broken, "coding")
	if res.FixedCode != "" && res.FixedLanguage != "go" {
		t.Errorf("fixed Go code must be labelled go, got %q", res.FixedLanguage)
	}
}
