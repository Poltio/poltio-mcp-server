package tools_test

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Poltio/poltio-mcp-server/tools"
)

type toolFunc = func(tools.ContentClient) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)

// The API answers 422 when any of its required fields is missing or has the
// wrong type, so each of these bodies must carry all of them.
func TestWriteTools_SendFieldsTheAPIRequires(t *testing.T) {
	tests := []struct {
		name   string
		tool   toolFunc
		args   map[string]any
		stored string // what the GET on the same path answers
		want   string
	}{
		{
			"update_lead_code", tools.UpdateLeadCode,
			map[string]any{"lead_id": "1", "lead_coupon_code_id": "2", "code": "X", "single_use": float64(1), "is_used": float64(0)},
			"", `{"code":"X","is_used":false,"single_use":true}`,
		},
		{
			"add_lead_codes defaults single_use", tools.AddLeadCodes,
			map[string]any{"lead_id": "1", "codes": "X"},
			"", `{"codes":"X","remove_existing":false,"single_use":false}`,
		},
		{
			"create_report sends base_id as a string", tools.CreateReport,
			map[string]any{"report": "voter-leads", "base_id": float64(7)},
			"", `{"base_id":"7","report":"voter-leads"}`,
		},
		{
			"update_lead", tools.UpdateLead,
			map[string]any{"lead_id": "1", "title": "New"},
			`{"id":1,"name":"Promo","type":"input","title":"Old"}`,
			`{"name":"Promo","title":"New","type":"input"}`,
		},
		{
			// The API turns the hook back on when is_active is missing.
			"update_sheet_hook keeps a paused hook paused", tools.UpdateSheetHook,
			map[string]any{"hook_id": float64(3), "name": "New"},
			`{"id":3,"name":"Old","sheet_id":"s1","public_id":"abc","is_active":0}`,
			`{"is_active":0,"name":"New","public_id":"abc","sheet_id":"s1"}`,
		},
		{
			"update_webhook", tools.UpdateWebhook,
			map[string]any{"hook_id": float64(4), "incomplete_delay": float64(90)},
			`{"id":4,"name":"Hook","url":"https://x.test","public_id":"abc","delay":10,"account_wide":false}`,
			`{"account_wide":false,"delay":10,"incomplete_delay":90,"name":"Hook","public_id":"abc","url":"https://x.test"}`,
		},
		{
			"update_webhook on an account-wide hook", tools.UpdateWebhook,
			map[string]any{"hook_id": float64(5), "is_active": float64(0)},
			`{"id":5,"name":"All","url":"https://x.test","public_id":null,"delay":0,"account_wide":true}`,
			`{"account_wide":true,"delay":0,"is_active":false,"name":"All","url":"https://x.test"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotBody any
			var getPath, sendPath string
			send := func(path string, body any) ([]byte, error) {
				sendPath, gotBody = path, body
				return []byte(`{}`), nil
			}
			mock := &mockClient{
				getFunc: func(path string, _ url.Values) ([]byte, error) {
					getPath = path
					return []byte(tt.stored), nil
				},
				postFunc: send,
				putFunc:  send,
			}
			if _, err := tt.tool(mock)(context.Background(), callRequest(tt.args)); err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(gotBody)
			if string(got) != tt.want {
				t.Fatalf("body = %s\nwant   %s", got, tt.want)
			}
			if tt.stored != "" && getPath != sendPath {
				t.Fatalf("read %q but updated %q", getPath, sendPath)
			}
		})
	}
}

// These have no endpoint to read one stored record, so the caller must pass
// every field; a guessed is_used could hand a spent coupon out again.
func TestUpdateTools_RejectMissingFields(t *testing.T) {
	mock := &mockClient{putFunc: func(string, any) ([]byte, error) {
		t.Fatal("must not call the API")
		return nil, nil
	}}
	tests := map[string]struct {
		tool toolFunc
		args map[string]any
	}{
		"lead code without is_used":    {tools.UpdateLeadCode, map[string]any{"lead_id": "1", "lead_coupon_code_id": "2", "code": "X", "single_use": float64(1)}},
		"lead code without single_use": {tools.UpdateLeadCode, map[string]any{"lead_id": "1", "lead_coupon_code_id": "2", "code": "X", "is_used": float64(0)}},
		"pixel code without code":      {tools.UpdatePixelCode, map[string]any{"pixel_code_id": float64(1), "name": "N"}},
		"pixel code without name":      {tools.UpdatePixelCode, map[string]any{"pixel_code_id": float64(1), "code": "<img>"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := tt.tool(mock)(context.Background(), callRequest(tt.args)); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}
