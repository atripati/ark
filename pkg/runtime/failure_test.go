package runtime

import (
	"errors"
	"strings"
	"testing"
)

func TestClassifyFailure_Terminal(t *testing.T) {
	cases := []string{
		`GET https://api.github.com/search/repositories returned 401: {"message": "Bad credentials"}`,
		`unauthorized: token expired`,
		`GET https://api.github.com/repos/x/y returned 403: forbidden`,
		`no handler registered for tool foo`,
	}
	for _, msg := range cases {
		f := classifyFailure(errors.New(msg))
		if f.Kind != FailureTerminal {
			t.Errorf("classifyFailure(%q) = %v, want terminal", msg, f.Kind)
		}
		if f.Advice == "" {
			t.Errorf("terminal failure must carry actionable advice: %q", msg)
		}
	}
}

func TestClassifyFailure_Transient(t *testing.T) {
	cases := []string{
		`returned 500: internal server error`,
		`context deadline exceeded`,
		`connection reset by peer`,
		`returned 429: too many requests`,
		`returned 503: service unavailable`,
	}
	for _, msg := range cases {
		if f := classifyFailure(errors.New(msg)); f.Kind != FailureTransient {
			t.Errorf("classifyFailure(%q) = %v, want transient", msg, f.Kind)
		}
	}
}

// GitHub returns 403 for secondary rate limits, and those DO succeed on retry.
func TestClassifyFailure_RateLimited403IsTransient(t *testing.T) {
	f := classifyFailure(errors.New(`returned 403: You have exceeded a secondary rate limit`))
	if f.Kind != FailureTransient {
		t.Errorf("403 rate limit should be transient, got %v", f.Kind)
	}
}

func TestClassifyFailure_Input(t *testing.T) {
	for _, msg := range []string{`missing required params: query`, `returned 422: validation failed`} {
		if f := classifyFailure(errors.New(msg)); f.Kind != FailureInput {
			t.Errorf("classifyFailure(%q) = %v, want input", msg, f.Kind)
		}
	}
}

func TestClassifyFailure_NilError(t *testing.T) {
	f := classifyFailure(nil)
	if f.Kind != FailureTransient || f.Advice != "" {
		t.Errorf("nil error should be transient with no advice, got %v %q", f.Kind, f.Advice)
	}
}

// The advice must name the specific credential so the developer knows what to fix.
func TestCredentialAdviceNamesTheEnvVar(t *testing.T) {
	f := classifyFailure(errors.New(`GET https://api.github.com/x returned 401: Bad credentials`))
	if !strings.Contains(f.Advice, "GITHUB_TOKEN") {
		t.Errorf("GitHub 401 advice should name GITHUB_TOKEN, got: %q", f.Advice)
	}
	f = classifyFailure(errors.New(`openai api returned 401: invalid api key`))
	if !strings.Contains(f.Advice, "OPENAI_API_KEY") {
		t.Errorf("OpenAI 401 advice should name OPENAI_API_KEY, got: %q", f.Advice)
	}
}

// The provider must be identified so a block can be recorded against the exact
// credential that failed.
func TestClassifyFailure_IdentifiesProvider(t *testing.T) {
	cases := map[string]string{
		`GET https://api.github.com/x returned 401: Bad credentials`: "github",
		`openai returned 401: invalid api key`:                       "openai",
		`anthropic returned 401: bad key`:                            "anthropic",
	}
	for msg, want := range cases {
		if got := classifyFailure(errors.New(msg)).Provider; got != want {
			t.Errorf("provider for %q = %q, want %q", msg, got, want)
		}
	}
}

func TestFailureKindString(t *testing.T) {
	if FailureTerminal.String() != "terminal" ||
		FailureTransient.String() != "transient" ||
		FailureInput.String() != "input" {
		t.Error("FailureKind must stringify as terminal/transient/input")
	}
}
