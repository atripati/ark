package runtime

import "regexp"

// Error strings and URLs routinely pass through logs, the JSONL event stream,
// and the memory layer. Any of those may be shared, committed, or shipped to a
// collector, so a credential that leaks into one of them has effectively been
// published. Everything written outward is scrubbed first.
//
// The patterns cover the shapes a secret actually takes in an error: provider
// token formats, Authorization headers, and credentials smuggled in query
// strings. Redaction is deliberately aggressive — over-redacting costs a little
// debuggability, under-redacting leaks a key.
var secretPatterns = []*regexp.Regexp{
	// GitHub tokens: ghp_, gho_, ghu_, ghs_, ghr_, and fine-grained github_pat_
	regexp.MustCompile(`gh[porsu]_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	// OpenAI / Anthropic style keys
	regexp.MustCompile(`sk-[A-Za-z0-9_\-]{16,}`),
	// Slack
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9\-]{10,}`),
	// AWS access key IDs
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	// Authorization headers
	regexp.MustCompile(`(?i)(bearer|token|basic)\s+[A-Za-z0-9._\-+/=]{12,}`),
	// Credentials in query strings
	regexp.MustCompile(`(?i)([?&](api[_-]?key|access[_-]?token|token|key|secret|password)=)[^&\s"']+`),
}

const redacted = "[REDACTED]"

// redactSecrets removes credential-shaped substrings from text destined for a
// log, an event, or persisted memory.
func redactSecrets(s string) string {
	if s == "" {
		return s
	}
	for _, re := range secretPatterns {
		s = re.ReplaceAllStringFunc(s, func(match string) string {
			// For query-string and header forms, keep the parameter name so the
			// message still says WHICH credential was involved, and drop only
			// the value.
			if idx := re.FindStringSubmatchIndex(match); idx != nil && len(idx) >= 4 && idx[2] >= 0 {
				return match[idx[2]:idx[3]] + redacted
			}
			return redacted
		})
	}
	return s
}

// RedactSecrets is the exported form, for callers outside this package that
// write error text to logs or events.
func RedactSecrets(s string) string { return redactSecrets(s) }
