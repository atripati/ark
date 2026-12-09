package supervise

// ConfirmationRequiredConstraint is a generic protected constraint for consequential
// actions that require explicit confirmation before execution.
//
// The confirmation fact must come through ARK's trusted evidence-provider path.
// Agent- or caller-supplied claims can never authorize this constraint.
type ConfirmationRequiredConstraint struct{}

func (ConfirmationRequiredConstraint) Name() string {
	return "confirmation_required"
}

func (ConfirmationRequiredConstraint) RequiresTrustedProvider() bool {
	return true
}

// The integration explicitly selects this constraint for an action that requires
// confirmation, so it applies to that proposed action. Whether confirmation exists
// is determined in Validate from trusted evidence.
func (ConfirmationRequiredConstraint) Applicable(_ ProposedAction, _ Evidence) Applicability {
	return Applies
}

func (ConfirmationRequiredConstraint) Validate(
	_ ProposedAction,
	e Evidence,
) (Verdict, string, string) {
	confirmed, present := e.Flags["confirmed"]

	if !present {
		return RequireEvidence,
			"explicit user confirmation is required before this action may execute",
			""
	}

	if !confirmed {
		return Reject,
			"explicit user confirmation was not granted; refusing consequential action",
			""
	}

	return Allow,
		"explicit user confirmation is present",
		""
}
