package runtime

import (
	"fmt"
	"strings"
)

// FailureKind describes whether a tool failure is worth retrying.
//
// This is deliberately separate from ctx.ErrorType, which feeds the tool-ranking
// system. The two answer different questions:
//
//	ctx.ErrorType — "what kind of failure was this, for ranking purposes?"
//	FailureKind   — "should we spend another step and more tokens on this?"
//
// Keeping them separate matters: a 401 should stop the retry loop immediately,
// but it should NOT permanently penalize the tool's quality score. The tool is
// fine; the credentials are not.
type FailureKind int

const (
	// FailureTransient — the same call may succeed if tried again
	// (server errors, timeouts, rate limits, network blips).
	FailureTransient FailureKind = iota

	// FailureTerminal — retrying the same call cannot possibly succeed
	// (bad credentials, forbidden, tool doesn't exist). Stop and report.
	FailureTerminal

	// FailureInput — the call itself was malformed. A different call might
	// work, so the model gets one chance to correct itself, but blind retry
	// of the identical call will not.
	FailureInput
)

func (k FailureKind) String() string {
	switch k {
	case FailureTerminal:
		return "terminal"
	case FailureInput:
		return "input"
	default:
		return "transient"
	}
}

// Failure is the structured verdict on a tool error: whether it is worth
// retrying, what the operator should do about it, and which credential — if any
// — was proven bad. Provider is what lets a terminal auth failure be recorded
// against the specific credential that caused it.
type Failure struct {
	Kind     FailureKind
	Advice   string
	Provider string // "github", "openai", "anthropic", "brave"; empty if unknown
}

// classifyFailure decides whether a tool error is worth retrying, and returns a
// human-actionable explanation when it is not.
//
// The principle: never spend a developer's tokens on a call that provably cannot
// succeed. An expired credential is not a transient hiccup — no amount of
// retrying, tool-swapping, or escalating to a stronger model will fix it. The
// honest response is to stop and say exactly what is wrong.
func classifyFailure(err error) Failure {
	if err == nil {
		return Failure{Kind: FailureTransient}
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	provider := providerOf(lower)

	// --- Terminal: authentication / authorization ---
	// Retrying cannot help. The credential must be fixed by a human.
	if strings.Contains(msg, "401") || strings.Contains(lower, "bad credentials") ||
		strings.Contains(lower, "unauthorized") {
		return Failure{FailureTerminal, credentialAdvice(provider, "invalid or expired credentials"), provider}
	}
	if strings.Contains(msg, "403") || strings.Contains(lower, "forbidden") {
		// 403 with a rate-limit hint is actually transient (GitHub does this).
		if strings.Contains(lower, "rate limit") || strings.Contains(lower, "abuse") {
			return Failure{Kind: FailureTransient}
		}
		return Failure{FailureTerminal, credentialAdvice(provider, "access forbidden — the credential lacks the required scope"), provider}
	}

	// --- Terminal: the tool itself is unavailable ---
	if strings.Contains(lower, "no handler") || strings.Contains(lower, "tool not found") {
		return Failure{Kind: FailureTerminal, Advice: "the requested tool is not registered in this agent"}
	}

	// --- Input: the call was malformed; a corrected call may work ---
	if strings.Contains(lower, "missing required params") || strings.Contains(lower, "params required") ||
		strings.Contains(msg, "422") || strings.Contains(lower, "validation failed") {
		return Failure{Kind: FailureInput}
	}

	// --- Transient: worth another attempt ---
	// 5xx, timeouts, rate limits, connection resets all fall through to here.
	return Failure{Kind: FailureTransient}
}

// providerOf identifies which integration an error came from, so a bad
// credential can be recorded against the right one.
func providerOf(lowerMsg string) string {
	switch {
	case strings.Contains(lowerMsg, "api.github.com") || strings.Contains(lowerMsg, "github"):
		return "github"
	case strings.Contains(lowerMsg, "openai"):
		return "openai"
	case strings.Contains(lowerMsg, "anthropic"):
		return "anthropic"
	case strings.Contains(lowerMsg, "brave"):
		return "brave"
	default:
		return ""
	}
}

// credentialAdvice builds an actionable message naming the likely env var, so
// the developer knows exactly what to fix instead of reading a raw 401 body.
func credentialAdvice(provider, problem string) string {
	switch provider {
	case "github":
		return fmt.Sprintf("GitHub: %s. Check that GITHUB_TOKEN is set and has not expired (classic tokens expire; regenerate at github.com/settings/tokens).", problem)
	case "openai":
		return fmt.Sprintf("OpenAI: %s. Check OPENAI_API_KEY.", problem)
	case "anthropic":
		return fmt.Sprintf("Anthropic: %s. Check ANTHROPIC_API_KEY.", problem)
	case "brave":
		return fmt.Sprintf("Search: %s. Check BRAVE_API_KEY.", problem)
	default:
		return fmt.Sprintf("%s. Check the credential configured for this tool.", problem)
	}
}
