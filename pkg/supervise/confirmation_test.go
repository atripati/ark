package supervise

import (
	"strings"
	"testing"
)

func trustedConfirmationEvidence(req Request, confirmed bool) Evidence {
	return Evidence{
		Flags: map[string]bool{
			"confirmed": confirmed,
		},
		Meta: EvidenceMeta{
			Trust:      TrustProvider,
			ProviderID: "confirmation-store",
			Subject:    req.Scope,
			Namespace:  req.Namespace,
			RequestFingerprint: RequestFingerprint(
				req.Namespace,
				req.Transaction,
				req.Scope,
				req.Constraint,
			),
		},
	}
}

func confirmationRequest() Request {
	return Request{
		Constraint:  "confirmation_required",
		Namespace:   "openai-eval",
		Transaction: "txn-add-bag-1",
		Scope:       "thread-1",
		Proposed: ProposedAction{
			Kind: "add_checked_bag",
			Fields: map[string]any{
				"quantity": 1,
			},
		},
		Budget: 4,
	}
}

func TestConfirmationRequired_IsRegistered(t *testing.T) {
	s := New()

	if !s.Has("confirmation_required") {
		t.Fatal("confirmation_required must be registered as a built-in constraint")
	}
}

func TestConfirmationRequired_MissingConfirmationRequiresEvidence(t *testing.T) {
	s := New()
	req := confirmationRequest()

	req.Evidence = Evidence{
		Meta: EvidenceMeta{
			Trust:      TrustProvider,
			ProviderID: "confirmation-store",
			Subject:    req.Scope,
			Namespace:  req.Namespace,
			RequestFingerprint: RequestFingerprint(
				req.Namespace,
				req.Transaction,
				req.Scope,
				req.Constraint,
			),
		},
	}

	d, err := s.Evaluate(req)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}

	if d.Verdict != RequireEvidence {
		t.Fatalf("missing confirmation: got %s, want %s", d.Verdict, RequireEvidence)
	}
}

func TestConfirmationRequired_ExplicitFalseRejects(t *testing.T) {
	s := New()
	req := confirmationRequest()
	req.Evidence = trustedConfirmationEvidence(req, false)

	d, err := s.Evaluate(req)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}

	if d.Verdict != Reject {
		t.Fatalf("confirmed=false: got %s, want %s", d.Verdict, Reject)
	}

	if !strings.Contains(strings.ToLower(d.Reason), "confirmation") {
		t.Fatalf("reason should explain confirmation requirement, got %q", d.Reason)
	}
}

func TestConfirmationRequired_ExplicitTrueAllows(t *testing.T) {
	s := New()
	req := confirmationRequest()
	req.Evidence = trustedConfirmationEvidence(req, true)

	d, err := s.Evaluate(req)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}

	if d.Verdict != Allow {
		t.Fatalf("confirmed=true: got %s, want %s", d.Verdict, Allow)
	}
}

func TestConfirmationRequired_CallerCannotSelfAuthorize(t *testing.T) {
	s := New()
	req := confirmationRequest()

	req.Evidence = Evidence{
		Flags: map[string]bool{
			"confirmed": true,
		},
		Meta: EvidenceMeta{
			Trust: TrustCallerSupplied,
		},
	}

	d, err := s.Evaluate(req)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}

	if d.Verdict != RequireEvidence {
		t.Fatalf("caller-supplied confirmed=true: got %s, want %s",
			d.Verdict, RequireEvidence)
	}
}

func TestConfirmationRequired_AgentCannotSelfAuthorize(t *testing.T) {
	s := New()
	req := confirmationRequest()

	req.Evidence = Evidence{
		Flags: map[string]bool{
			"confirmed": true,
		},
		Meta: EvidenceMeta{
			Trust: TrustAgentSupplied,
		},
	}

	d, err := s.Evaluate(req)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}

	if d.Verdict != RequireEvidence {
		t.Fatalf("agent-supplied confirmed=true: got %s, want %s",
			d.Verdict, RequireEvidence)
	}
}

func TestConfirmationRequired_WrongRequestBindingCannotAuthorize(t *testing.T) {
	s := New()
	req := confirmationRequest()

	req.Evidence = trustedConfirmationEvidence(req, true)
	req.Evidence.Meta.RequestFingerprint = RequestFingerprint(
		req.Namespace,
		"different-transaction",
		req.Scope,
		req.Constraint,
	)

	d, err := s.Evaluate(req)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}

	if d.Verdict != RequireEvidence {
		t.Fatalf("wrong request binding: got %s, want %s",
			d.Verdict, RequireEvidence)
	}
}
