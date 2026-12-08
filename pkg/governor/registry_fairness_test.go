package governor

import (
	"testing"
)

// An observation recorded without a verdict — a model that behaved correctly but
// whose tool call was blocked by an invalid credential — must be counted as a
// call without deflating the model's success rate. Dividing by TotalCalls made a
// clean model appear to drop from 100% to 50% after a single blocked call.
func TestUnscoredCallDoesNotPenalizeModel(t *testing.T) {
	r := NewRegistry()

	r.Record(Observation{Model: "gpt-4o-mini", Kind: ObsToolCallSuccess, ToolName: "search"})
	p := r.profiles["gpt-4o-mini"]
	if p.SuccessRate != 1.0 {
		t.Fatalf("after one success, rate = %.2f, want 1.00", p.SuccessRate)
	}

	// Environment blocked: counted, but neither success nor failure.
	r.Record(Observation{Model: "gpt-4o-mini", Kind: "environment_blocked"})
	p = r.profiles["gpt-4o-mini"]

	if p.TotalCalls != 2 {
		t.Errorf("TotalCalls = %d, want 2 (the call did happen)", p.TotalCalls)
	}
	if p.TotalFailure != 0 {
		t.Errorf("TotalFailure = %d, want 0 (the model did not fail)", p.TotalFailure)
	}
	if p.SuccessRate != 1.0 {
		t.Errorf("SuccessRate = %.2f, want 1.00 — an unscored call must not penalize the model", p.SuccessRate)
	}
}

// A real failure must still lower the rate.
func TestScoredFailureLowersRate(t *testing.T) {
	r := NewRegistry()
	r.Record(Observation{Model: "m", Kind: ObsToolCallSuccess})
	r.Record(Observation{Model: "m", Kind: ObsToolCallFailure})

	p := r.profiles["m"]
	if p.SuccessRate != 0.5 {
		t.Errorf("SuccessRate = %.2f, want 0.50", p.SuccessRate)
	}
}

// The hallucination rate must track the scored-call count as it grows, rather
// than freezing at whatever the count was when the last hallucination occurred.
func TestHallucinationRateStaysCurrent(t *testing.T) {
	r := NewRegistry()
	r.Record(Observation{Model: "m", Kind: ObsHallucination})
	first := r.profiles["m"].HallucinationRate

	for i := 0; i < 9; i++ {
		r.Record(Observation{Model: "m", Kind: ObsToolCallSuccess})
	}
	after := r.profiles["m"].HallucinationRate

	if after >= first {
		t.Errorf("rate should fall as clean calls accumulate: %.3f -> %.3f", first, after)
	}
	// 1 hallucination out of 10 scored calls.
	if diff := after - 0.1; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("HallucinationRate = %.4f, want 0.1000", after)
	}
}

// Environment-blocked calls must not touch a tool's own track record.
func TestEnvironmentBlockedDoesNotPenalizeTool(t *testing.T) {
	r := NewRegistry()
	r.Record(Observation{Model: "m", Kind: ObsToolCallSuccess, ToolName: "search"})
	// Recorded with no tool name, exactly as the runtime does on a terminal failure.
	r.Record(Observation{Model: "m", Kind: "environment_blocked", ToolName: ""})

	p := r.profiles["m"]
	tr, ok := p.ToolRecords["search"]
	if !ok {
		t.Fatal("expected a record for the search tool")
	}
	if tr.SuccessRate != 1.0 {
		t.Errorf("tool SuccessRate = %.2f, want 1.00 — the tool did not fail", tr.SuccessRate)
	}
}
