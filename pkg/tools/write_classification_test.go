package tools

import (
	"testing"

	"github.com/atripati/ark/pkg/runtime"
)

// IsWriteTool must read the same Metadata["type"] the router enforces against
// AllowWrite, so there is one source of truth for what counts as a mutation.
func TestIsWriteTool(t *testing.T) {
	r := NewRouterWithExecutor(&mockExecutor{})

	r.RegisterTool(Tool{
		Name:     "thing_read",
		Handler:  func(map[string]interface{}) (string, error) { return "", nil },
		Metadata: map[string]interface{}{"type": "read"},
	})
	r.RegisterTool(Tool{
		Name:     "thing_write",
		Handler:  func(map[string]interface{}) (string, error) { return "", nil },
		Metadata: map[string]interface{}{"type": "write"},
	})
	r.RegisterTool(Tool{
		Name:    "thing_untyped",
		Handler: func(map[string]interface{}) (string, error) { return "", nil },
	})

	if !r.IsWriteTool("thing_write") {
		t.Error("a tool typed write must be reported as a write tool")
	}
	if r.IsWriteTool("thing_read") {
		t.Error("a read tool must not be reported as a write tool")
	}
	if r.IsWriteTool("thing_untyped") {
		t.Error("an untyped tool must default to non-write")
	}
	if r.IsWriteTool("does_not_exist") {
		t.Error("an unregistered tool must not be reported as a write tool")
	}
}

// The classification must agree with the router's own enforcement: anything
// IsWriteTool reports true for is exactly what gets blocked when AllowWrite is
// false. If these ever disagree, the ranker and the executor are working from
// different rules — the ranker would offer the model a tool the executor will
// refuse.
func TestIsWriteToolAgreesWithEnforcement(t *testing.T) {
	r := NewRouterWithExecutor(&mockExecutor{})
	r.AllowWrite = false
	r.RegisterTool(Tool{
		Name:     "mutator",
		Handler:  func(map[string]interface{}) (string, error) { return "ok", nil },
		Metadata: map[string]interface{}{"type": "write"},
	})

	if !r.IsWriteTool("mutator") {
		t.Fatal("expected mutator to be classified as a write tool")
	}

	call := &runtime.ToolCall{Name: "mutator", Params: map[string]interface{}{}}
	if err := r.Handle(call); err == nil {
		t.Error("a write tool must be blocked when AllowWrite is false")
	}
}