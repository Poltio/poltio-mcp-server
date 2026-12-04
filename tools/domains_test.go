package tools_test

import (
	"context"
	"testing"

	"github.com/Poltio/poltio-mcp-server/tools"
)

// is_default is the only field update_domain sends; a call without it would
// change nothing, so it is refused instead of sent empty.
func TestUpdateDomain_RequiresIsDefault(t *testing.T) {
	var body any
	mock := &mockClient{putFunc: func(_ string, b any) ([]byte, error) { body = b; return []byte(`[]`), nil }}
	if _, err := tools.UpdateDomain(mock)(context.Background(), callRequest(map[string]any{"domain_id": float64(5)})); err == nil {
		t.Fatal("want an error without is_default")
	}
	if _, err := tools.UpdateDomain(mock)(context.Background(), callRequest(map[string]any{"domain_id": float64(5), "is_default": float64(0)})); err != nil {
		t.Fatal(err)
	}
	if m := body.(map[string]any); m["is_default"] != false || len(m) != 1 {
		t.Fatalf("body wrong: %v", m)
	}
}
