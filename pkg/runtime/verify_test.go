package runtime

import (
	"strings"
	"testing"
)

func TestExtractCodeBlocks(t *testing.T) {
	input := "Here:\n```go\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n```\nDone."
	blocks := extractCodeBlocks(input)
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}
	if blocks[0].Language != "go" {
		t.Errorf("expected go, got %s", blocks[0].Language)
	}
}

func TestExtractCodeBlocksMultiple(t *testing.T) {
	input := "```python\ndef hello(): pass\n```\n\n```go\nfunc main() {}\n```"
	blocks := extractCodeBlocks(input)
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(blocks))
	}
}

func TestExtractCodeBlocksAutoDetect(t *testing.T) {
	input := "```\npackage main\nfunc main() {}\n```"
	blocks := extractCodeBlocks(input)
	if len(blocks) != 1 || blocks[0].Language != "go" {
		t.Error("expected auto-detect go")
	}
}

func TestDetectCodeLanguage(t *testing.T) {
	cases := map[string]string{
		"package main\nfunc main() {}":      "go",
		"def hello():\n    print('hi')":     "python",
		"import os\nprint(os.getcwd())":     "python",
		"const x = 42\nlet y = x + 1":       "javascript",
		"#include <stdio.h>\nint main() {}": "c",
		"public class Main {}":              "java",
		"fn main() { println!(\"hi\"); }":   "rust",
	}
	for code, expected := range cases {
		if result := detectCodeLanguage(code); result != expected {
			t.Errorf("detectCodeLanguage(%q...) = %q, want %q", code[:15], result, expected)
		}
	}
}

func TestStructuralLintBalanced(t *testing.T) {
	block := CodeBlock{Language: "go", Code: "func main() {\n\tfmt.Println(\"hi\")\n}"}
	if issues := structuralLint(block); len(issues) != 0 {
		t.Errorf("expected no issues, got: %v", issues)
	}
}

func TestStructuralLintUnbalanced(t *testing.T) {
	block := CodeBlock{Language: "go", Code: "func main() {\n\tfmt.Println(\"hi\")\n"}
	issues := structuralLint(block)
	found := false
	for _, i := range issues {
		if strings.Contains(i, "unbalanced") {
			found = true
		}
	}
	if !found {
		t.Error("expected unbalanced braces")
	}
}

func TestStructuralLintTODO(t *testing.T) {
	block := CodeBlock{Language: "go", Code: "func main() {\n\t// TODO: implement\n}"}
	issues := structuralLint(block)
	found := false
	for _, i := range issues {
		if strings.Contains(i, "placeholder") {
			found = true
		}
	}
	if !found {
		t.Error("expected placeholder issue")
	}
}

func TestStructuralLintMixedIndent(t *testing.T) {
	block := CodeBlock{Language: "python", Code: "def f():\n\tprint('tab')\n    print('space')"}
	issues := structuralLint(block)
	found := false
	for _, i := range issues {
		if strings.Contains(i, "mixed") {
			found = true
		}
	}
	if !found {
		t.Error("expected mixed indent issue")
	}
}

func TestEnforceConstraintsOverCommented(t *testing.T) {
	code := "// This function does X\n// This function takes Y\n// This function returns Z\nfunc main() {\n\tfmt.Println(\"hi\")\n}"
	issues := enforceConstraints(CodeBlock{Language: "go", Code: code})
	found := false
	for _, i := range issues {
		if strings.Contains(i, "filler comments") {
			found = true
		}
	}
	if !found {
		t.Error("expected filler comment detection")
	}
}

func TestEnforceConstraintsClean(t *testing.T) {
	code := "func main() {\n\tfmt.Println(\"hi\")\n}"
	issues := enforceConstraints(CodeBlock{Language: "go", Code: code})
	if len(issues) != 0 {
		t.Errorf("expected no issues for clean code, got: %v", issues)
	}
}

func TestVerifyCodeResponseNoCode(t *testing.T) {
	result := verifyCodeResponse(nil, "Just text.", "")
	if result.Passed {
		t.Error("should not pass without code")
	}
	if result.Report == nil {
		t.Error("should have report")
	}
}

func TestVerifyCodeResponseWithCode(t *testing.T) {
	input := "```go\npackage main\n\nfunc main() {}\n```"
	result := verifyCodeResponse(nil, input, "")
	if result.Score < 0.5 {
		t.Errorf("expected decent score, got %.2f", result.Score)
	}
	if result.Report == nil {
		t.Error("should have report")
	}
}

func TestVerifyRankingGood(t *testing.T) {
	good := "1. Express - 68,951 stars https://github.com/expressjs/express\n2. NestJS - 75,256 stars https://github.com/nestjs/nest"
	result := verifyRankingResponse(good)
	if !result.Passed {
		t.Errorf("expected pass, score: %.2f, issues: %v", result.Score, result.Issues)
	}
	if result.Report == nil {
		t.Error("should have report")
	}
}

func TestVerifyRankingBad(t *testing.T) {
	bad := "Express is popular and NestJS is also good."
	result := verifyRankingResponse(bad)
	if result.Score > 0.7 {
		t.Errorf("expected lower score, got %.2f", result.Score)
	}
}

func TestVerifyReasoningGood(t *testing.T) {
	good := "Go is better because it handles 50,000 requests/second versus 5,000 for Python. The benchmark data confirms this across multiple tests."
	result := verifyReasoningResponse(good)
	if !result.Passed {
		t.Errorf("expected pass, score: %.2f", result.Score)
	}
}

func TestVerifyReasoningHedgy(t *testing.T) {
	hedgy := "Well it might work, perhaps it could be good, but it's hard to say, possibly depends on factors, could be relevant."
	result := verifyReasoningResponse(hedgy)
	if result.Score > 0.7 {
		t.Errorf("expected lower score for hedgy, got %.2f", result.Score)
	}
}

func TestVerifySummaryGood(t *testing.T) {
	result := verifySummaryResponse("ARK reduces costs by 80%. Key: per-step routing and verification.")
	if !result.Passed {
		t.Errorf("expected pass, score: %.2f", result.Score)
	}
}

func TestVerifyGeneralEmpty(t *testing.T) {
	result := verifyGeneralResponse("")
	if result.Passed || result.Score != 0.0 {
		t.Error("empty should fail with 0 score")
	}
}

func TestBuildRetryPrompt(t *testing.T) {
	v := VerificationResult{
		Issues:     []string{"unbalanced braces"},
		Suggestion: "Fix the braces.",
		CodeResult: &CodeExecResult{Error: "main.go:5: syntax error"},
	}
	prompt := BuildRetryPrompt("code", v)
	if !strings.Contains(prompt, "unbalanced braces") {
		t.Error("should mention issues")
	}
	if !strings.Contains(prompt, "syntax error") {
		t.Error("should include compiler error")
	}
}

func TestVerifyReportExists(t *testing.T) {
	input := "```go\npackage main\nfunc main() {}\n```"
	result := verifyCodeResponse(nil, input, "")
	if result.Report == nil {
		t.Fatal("report should exist")
	}
	if len(result.Report.Checks) == 0 {
		t.Error("report should have checks")
	}

	names := make(map[string]bool)
	for _, c := range result.Report.Checks {
		names[c.Name] = true
	}
	if !names["code_extraction"] {
		t.Error("missing code_extraction check")
	}
	if !names["structural_lint"] {
		t.Error("missing structural_lint check")
	}
	if !names["constraints"] {
		t.Error("missing constraints check")
	}
}

func TestExtractFuncSignatures(t *testing.T) {
	code := "package main\n\nfunc readCSV(filePath string) ([][]string, error) {\n\treturn nil, nil\n}\n\nfunc main() {}"
	funcs := extractFuncSignatures(code)
	if len(funcs) != 2 {
		t.Fatalf("expected 2 functions, got %d", len(funcs))
	}
	if funcs[0].Name != "readCSV" {
		t.Errorf("expected readCSV, got %s", funcs[0].Name)
	}
	if len(funcs[0].Params) != 1 {
		t.Fatalf("expected 1 param, got %d", len(funcs[0].Params))
	}
	if funcs[0].Params[0].Type != "string" {
		t.Errorf("expected string param, got %s", funcs[0].Params[0].Type)
	}
}

func TestIsFilePathParam(t *testing.T) {
	cases := map[string]bool{
		"filePath": true,
		"file":     true,
		"path":     true,
		"filename": true,
		"fp":       true,
		"src":      true,
		"name":     false,
		"count":    false,
		"x":        false,
	}
	for name, expected := range cases {
		if result := isFilePathParam(name); result != expected {
			t.Errorf("isFilePathParam(%q) = %v, want %v", name, result, expected)
		}
	}
}

func TestDefaultValue(t *testing.T) {
	cases := map[string]string{
		"string":         `""`,
		"int":            "0",
		"float64":        "0.0",
		"bool":           "false",
		"[]string":       `[]string{"a", "b", "c"}`, // non-empty so functions exercise real logic
		"*http.Request":  "nil",
		"map[string]int": "map[string]int{}",
	}
	for typ, expected := range cases {
		if result := defaultValue(typ); result != expected {
			t.Errorf("defaultValue(%q) = %q, want %q", typ, result, expected)
		}
	}
}

func TestGenerateFuncTestFileParam(t *testing.T) {
	fn := FuncSignature{
		Name:    "readCSV",
		Params:  []FuncParam{{Name: "filePath", Type: "string"}},
		Returns: "([][]string, error)",
	}
	test := generateFuncTest(fn)
	if !strings.Contains(test, "CreateTemp") {
		t.Error("should create temp file for file path param")
	}
	if !strings.Contains(test, "readCSV(") {
		t.Error("should call readCSV")
	}
	if !strings.Contains(test, "Alice") {
		t.Error("should write test data")
	}
}

func TestGenerateFuncTestNonFile(t *testing.T) {
	fn := FuncSignature{
		Name:    "add",
		Params:  []FuncParam{{Name: "a", Type: "int"}, {Name: "b", Type: "int"}},
		Returns: "int",
	}
	test := generateFuncTest(fn)
	if !strings.Contains(test, "add(0, 0)") {
		t.Error("should call with default int values")
	}
}

func TestCheckTaskFulfillmentCSV(t *testing.T) {
	task := "write a Go function that reads CSV"
	goodCode := `package main
import "encoding/csv"
func readCSV() { csv.NewReader(nil) }`
	badCode := `package main
import "os"
func main() { os.Open("file.txt") }`

	issues := checkTaskFulfillment(task, goodCode)
	if len(issues) != 0 {
		t.Errorf("expected no issues for good CSV code, got: %v", issues)
	}

	issues = checkTaskFulfillment(task, badCode)
	if len(issues) == 0 {
		t.Error("expected issues for code missing CSV import")
	}
}

func TestCheckTaskFulfillmentStructuredError(t *testing.T) {
	task := "write a function that returns structured error"
	goodCode := `type CSVError struct { Line int; Err error }
func (e CSVError) Error() string { return e.Err.Error() }`
	badCode := `func main() { fmt.Println("hello") }`

	issues := checkTaskFulfillment(task, goodCode)
	if len(issues) != 0 {
		t.Errorf("expected no issues for structured error code, got: %v", issues)
	}

	issues = checkTaskFulfillment(task, badCode)
	if len(issues) == 0 {
		t.Error("expected issues for code missing structured error type")
	}
}

func TestCheckTaskFulfillmentEmpty(t *testing.T) {
	issues := checkTaskFulfillment("", "any code")
	if len(issues) != 0 {
		t.Error("empty task should have no fulfillment requirements")
	}
}

func TestVerifyCodeWithFulfillment(t *testing.T) {
	task := "write a Go function that reads CSV"
	badInput := "```go\npackage main\n\nimport \"os\"\n\nfunc main() { os.Open(\"x\") }\n```"
	result := verifyCodeResponse(nil, badInput, task)
	if result.Score > 0.5 {
		t.Errorf("expected low score for code that does not fulfill CSV task, got %.2f", result.Score)
	}
}

func TestCountReturns(t *testing.T) {
	cases := []struct {
		in      string
		wantN   int
		wantErr bool
	}{
		{"", 0, false},
		{"int", 1, false},
		{"error", 1, true},
		{"(bool, error)", 2, true},
		{"(int, int, int, error)", 4, true},
		{"([]string, error)", 2, true},
		{"*ListNode", 1, false},
		{"(int, int, int)", 3, false},
		{"map[string]int", 1, false},
	}
	for _, c := range cases {
		n, hasErr := countReturns(c.in)
		if n != c.wantN || hasErr != c.wantErr {
			t.Errorf("countReturns(%q) = (%d, %v), want (%d, %v)", c.in, n, hasErr, c.wantN, c.wantErr)
		}
	}
}

func TestSplitTopLevel(t *testing.T) {
	got := splitTopLevel("int, map[string]int, error")
	want := []string{"int", "map[string]int", "error"}
	if len(got) != len(want) {
		t.Fatalf("splitTopLevel len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("splitTopLevel[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestDefaultValueSlices(t *testing.T) {
	cases := map[string]string{
		"[]int":     "[]int{1, 2, 3}",
		"[]string":  `[]string{"a", "b", "c"}`,
		"[]float64": "[]float64{1.0, 2.0, 3.0}",
		"int":       "0",
		"string":    `""`,
	}
	for typ, want := range cases {
		if got := defaultValue(typ); got != want {
			t.Errorf("defaultValue(%q) = %q, want %q", typ, got, want)
		}
	}
}

// An auto-generated test supplies an invented argument, so it must not assert
// that the function accepts it. isPrime(0) correctly returns an error; asserting
// "no error" marked that correct code down from tested (100%) to executed (90%),
// penalising precisely the input validation we want code to have.
func TestGeneratedTestDoesNotAssertOnError(t *testing.T) {
	src := generateFuncTest(FuncSignature{
		Name:    "isPrime",
		Params:  []FuncParam{{Name: "n", Type: "int"}},
		Returns: "(bool, error)",
	})

	if strings.Contains(src, "t.Fatalf") || strings.Contains(src, "t.Errorf") {
		t.Errorf("generated test must not assert on the error of an invented input:\n%s", src)
	}
	if !strings.Contains(src, "_ = err") {
		t.Errorf("generated test should capture and discard err:\n%s", src)
	}
	// The call itself must still be well-formed: two returns, so two targets.
	if !strings.Contains(src, "_, err := isPrime(") {
		t.Errorf("generated call has wrong assignment targets:\n%s", src)
	}
}

// Multi-return functions must still get the right number of targets.
func TestGeneratedTestMatchesReturnCount(t *testing.T) {
	src := generateFuncTest(FuncSignature{
		Name:    "sumMinMax",
		Params:  []FuncParam{{Name: "nums", Type: "[]int"}},
		Returns: "(int, int, int, error)",
	})
	if !strings.Contains(src, "_, _, _, err := sumMinMax(") {
		t.Errorf("expected four assignment targets:\n%s", src)
	}
	if !strings.Contains(src, "[]int{1, 2, 3}") {
		t.Errorf("expected a non-empty slice argument so the body is exercised:\n%s", src)
	}
}

// The defect that slipped through as "tested (100%)": an empty guard body.
// It compiles, it runs, and a smoke test passes — but isPrime then reports every
// number as prime. The compiler cannot catch this, so structural lint must.
func TestStructuralLintCatchesEmptyBlock(t *testing.T) {
	broken := CodeBlock{Language: "go", Code: `func isPrime(n int) (bool, error) {
	if n <= 1 {
		return false, nil
	}
	for i := 2; i*i <= n; i++ {
		if n%i == 0 {
		}
	}
	return true, nil
}`}
	issues := structuralLint(broken)
	found := false
	for _, is := range issues {
		if strings.Contains(is, "empty block body") {
			found = true
		}
	}
	if !found {
		t.Errorf("an empty guard body must be reported, got %v", issues)
	}
}

// Correct code with the same shape must stay clean — this check has to be
// precise, not another heuristic that fires on valid code.
func TestStructuralLintAllowsNonEmptyBlocks(t *testing.T) {
	good := CodeBlock{Language: "go", Code: `func isPrime(n int) (bool, error) {
	if n < 2 {
		return false, errors.New("too small")
	}
	for i := 2; i*i <= n; i++ {
		if n%i == 0 {
			return false, nil
		}
	}
	return true, nil
}`}
	for _, is := range structuralLint(good) {
		if strings.Contains(is, "empty block body") {
			t.Errorf("correct code must not be flagged: %v", structuralLint(good))
		}
	}
}

// Detection must have a consequence. ARK previously found the empty guard body,
// printed a warning, scored the code 90%, and still reported the task as a
// success — shipping a primality check that calls every number prime. A precise
// structural defect must fail verification so the self-correction loop retries.
func TestStructuralDefectFailsVerification(t *testing.T) {
	broken := "```go\nfunc isPrime(n int) bool {\n\tif n < 2 {\n\t\treturn false\n\t}\n\tfor i := 2; i*i <= n; i++ {\n\t\tif n%i == 0 {\n\t\t}\n\t}\n\treturn true\n}\n```"

	res := verifyCodeResponse(nil, broken, "")

	if res.Passed {
		t.Error("code with a detected structural defect must not pass verification")
	}
	if res.Score > 0.5 {
		t.Errorf("score = %.2f, want <= 0.50 so self-correction is triggered", res.Score)
	}
	if res.Suggestion == "" {
		t.Error("a failing verdict must explain what to fix")
	}
}
