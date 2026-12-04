package tools_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Poltio/poltio-mcp-server/tools"
)

// mockClient implements tools.ContentClient for testing.
type mockClient struct {
	getFunc    func(path string, query url.Values) ([]byte, error)
	postFunc   func(path string, body any) ([]byte, error)
	putFunc    func(path string, body any) ([]byte, error)
	deleteFunc func(path string) ([]byte, error)
}

func (m *mockClient) Get(path string, query url.Values) ([]byte, error) {
	return m.getFunc(path, query)
}

func (m *mockClient) Post(path string, body any) ([]byte, error) {
	return m.postFunc(path, body)
}

func (m *mockClient) Put(path string, body any) ([]byte, error) {
	if m.putFunc != nil {
		return m.putFunc(path, body)
	}
	return nil, nil
}

func (m *mockClient) Delete(path string) ([]byte, error) {
	if m.deleteFunc != nil {
		return m.deleteFunc(path)
	}
	return nil, nil
}

func callRequest(args map[string]any) mcp.CallToolRequest {
	var req mcp.CallToolRequest
	req.Params.Arguments = args
	return req
}

// --- list_content ---

func TestListContent_CallsCorrectPath(t *testing.T) {
	var gotPath string
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			gotPath = path
			return []byte(`{"data":[]}`), nil
		},
	}
	handler := tools.ListContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/platform/content" {
		t.Errorf("path: want /platform/content, got %q", gotPath)
	}
}

func TestListContent_ForwardsQueryParams(t *testing.T) {
	var gotQuery url.Values
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			gotQuery = query
			return []byte(`{"data":[]}`), nil
		},
	}
	handler := tools.ListContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{
		"page":     float64(2),
		"per_page": float64(5),
		"type":     "poll",
		"q":        "test search",
		"order":    "vote_count",
		"sort":     "asc",
	}))
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string]string{
		"page":     "2",
		"per_page": "5",
		"type":     "poll",
		"q":        "test search",
		"order":    "vote_count",
		"sort":     "asc",
	}
	for k, want := range checks {
		if got := gotQuery.Get(k); got != want {
			t.Errorf("query[%s]: want %q, got %q", k, want, got)
		}
	}
}

func TestListContent_PropagatesClientError(t *testing.T) {
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			return nil, errors.New("network error")
		},
	}
	handler := tools.ListContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// --- get_content ---

func TestGetContent_UsesPublicIDInPath(t *testing.T) {
	var gotPath string
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			gotPath = path
			return []byte(`{"content":{}}`), nil
		},
	}
	handler := tools.GetContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{"public_id": "abc123"}))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/platform/content/abc123" {
		t.Errorf("path: want /platform/content/abc123, got %q", gotPath)
	}
}

func TestGetContent_MissingPublicIDReturnsError(t *testing.T) {
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			return []byte(`{}`), nil
		},
	}
	handler := tools.GetContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{}))
	if err == nil {
		t.Fatal("expected error for missing public_id, got nil")
	}
}

// --- create_content ---

func TestCreateContent_PostsToCorrectPath(t *testing.T) {
	var gotPath string
	mock := &mockClient{
		postFunc: func(path string, body any) ([]byte, error) {
			gotPath = path
			return []byte(`{"public_id":"new1"}`), nil
		},
	}
	handler := tools.CreateContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{
		"type":  "poll",
		"title": "My Poll",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/platform/content" {
		t.Errorf("path: want /platform/content, got %q", gotPath)
	}
}

func TestCreateContent_AppendsPublicLink(t *testing.T) {
	mock := &mockClient{
		postFunc: func(path string, body any) ([]byte, error) {
			return []byte(`{"public_id":"new1"}`), nil
		},
	}
	handler := tools.CreateContent(mock)
	res, err := handler(context.Background(), callRequest(map[string]any{
		"type":  "poll",
		"title": "My Poll",
	}))
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(mcp.TextContent).Text
	if !strings.Contains(text, "https://www.poltio.com/widget/{public_id}") {
		t.Errorf("expected public link note in result, got %q", text)
	}
}

func TestGetContent_AppendsPublicLink(t *testing.T) {
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			return []byte(`{"content":{}}`), nil
		},
	}
	handler := tools.GetContent(mock)
	res, err := handler(context.Background(), callRequest(map[string]any{"public_id": "abc123"}))
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(mcp.TextContent).Text
	if !strings.Contains(text, "https://www.poltio.com/widget/{public_id}") {
		t.Errorf("expected public link note in result, got %q", text)
	}
}

func TestCreateContent_MissingTypeReturnsError(t *testing.T) {
	mock := &mockClient{
		postFunc: func(path string, body any) ([]byte, error) {
			return []byte(`{}`), nil
		},
	}
	handler := tools.CreateContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{"title": "No type"}))
	if err == nil {
		t.Fatal("expected error for missing type, got nil")
	}
}

func TestCreateContent_MissingTitleReturnsError(t *testing.T) {
	mock := &mockClient{
		postFunc: func(path string, body any) ([]byte, error) {
			return []byte(`{}`), nil
		},
	}
	handler := tools.CreateContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{"type": "poll"}))
	if err == nil {
		t.Fatal("expected error for missing title, got nil")
	}
}

// --- publish_content ---

func TestPublishContent_GetsCorrectPath(t *testing.T) {
	var gotPath string
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			gotPath = path
			return []byte(`{"public_id":"xyz"}`), nil
		},
	}
	handler := tools.PublishContent(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{"public_id": "xyz"}))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/platform/content/xyz/publish" {
		t.Errorf("path: want /platform/content/xyz/publish, got %q", gotPath)
	}
}

// --- list_drafts ---

func TestListDrafts_CallsCorrectPath(t *testing.T) {
	var gotPath string
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			gotPath = path
			return []byte(`{"data":[]}`), nil
		},
	}
	handler := tools.ListDrafts(mock)
	_, err := handler(context.Background(), callRequest(map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/platform/content/drafts" {
		t.Errorf("path: want /platform/content/drafts, got %q", gotPath)
	}
}

// The panel's editor starts new content on the 2026-01 design; content created
// through MCP matches, without overriding a design the caller chose.
func TestCreateContent_DefaultsToCurrentDesign(t *testing.T) {
	designOf := func(args map[string]any) any {
		var got map[string]any
		mock := &mockClient{
			postFunc: func(_ string, body any) ([]byte, error) {
				got = body.(map[string]any)["options"].(map[string]any)
				return []byte(`{}`), nil
			},
		}
		args["type"], args["title"] = "set", "T"
		if _, err := tools.CreateContent(mock)(context.Background(), callRequest(args)); err != nil {
			t.Fatal(err)
		}
		return got["design"]
	}

	if d := designOf(map[string]any{}); d != "2026-01" {
		t.Fatalf("no options_json: design = %v", d)
	}
	if d := designOf(map[string]any{"options_json": `{"share":"off"}`}); d != "2026-01" {
		t.Fatalf("options without design: design = %v", d)
	}
	if d := designOf(map[string]any{"options_json": "null"}); d != "2026-01" {
		t.Fatalf("null options_json: design = %v", d)
	}
	if d := designOf(map[string]any{"options_json": `{"design":""}`}); d != "" {
		t.Fatalf("explicit legacy design overridden: design = %v", d)
	}
}

// New tests, calculators and searchable finders show the result loading screen,
// as the panel does; other content and explicit values are left alone.
func TestCreateContent_DefaultsResultLoadingLikeThePanel(t *testing.T) {
	loadingOf := func(args map[string]any) any {
		var got map[string]any
		mock := &mockClient{
			postFunc: func(_ string, body any) ([]byte, error) {
				got = body.(map[string]any)
				return []byte(`{}`), nil
			},
		}
		args["title"] = "T"
		if _, err := tools.CreateContent(mock)(context.Background(), callRequest(args)); err != nil {
			t.Fatal(err)
		}
		return got["result_loading"]
	}

	if v := loadingOf(map[string]any{"type": "set", "is_searchable": float64(1)}); v != 1 {
		t.Fatalf("searchable finder: result_loading = %v", v)
	}
	if v := loadingOf(map[string]any{"type": "set", "is_searchable": float64(1), "result_loading": float64(0)}); v != 0 {
		t.Fatalf("explicit 0 overridden: result_loading = %v", v)
	}
	if v := loadingOf(map[string]any{"type": "set", "is_calculator": float64(1)}); v != 1 {
		t.Fatalf("calculator: result_loading = %v", v)
	}
	if v := loadingOf(map[string]any{"type": "test"}); v != 1 {
		t.Fatalf("test: result_loading = %v", v)
	}
	if v := loadingOf(map[string]any{"type": "set", "is_searchable": float64(0)}); v != nil {
		t.Fatalf("is_searchable=0: result_loading = %v", v)
	}
	if v := loadingOf(map[string]any{"type": "set"}); v != nil {
		t.Fatalf("plain set: result_loading = %v", v)
	}
	if v := loadingOf(map[string]any{"type": "quiz", "is_searchable": float64(1)}); v != nil {
		t.Fatalf("quiz: result_loading = %v", v)
	}
}

func TestUpdateContent_FillsTitleAndTypeFromStoredContent(t *testing.T) {
	var gotPath string
	var body map[string]any
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			gotPath = path
			return []byte(`{"title":"Stored title","type":"quiz","public_id":"abc"}`), nil
		},
		putFunc: func(path string, b any) ([]byte, error) {
			body = b.(map[string]any)
			return []byte(`{}`), nil
		},
	}

	_, err := tools.UpdateContent(mock)(context.Background(), callRequest(map[string]any{
		"public_id": "abc",
		"theme_id":  "12",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotPath != "/platform/content/abc/edit" {
		t.Errorf("stored content read from %q", gotPath)
	}
	if body["title"] != "Stored title" || body["type"] != "quiz" {
		t.Errorf("title/type not carried over: %v", body)
	}
	if body["theme_id"] != "12" {
		t.Errorf("theme_id lost: %v", body)
	}
}

func TestUpdateContent_SkipsExtraReadWhenTitleAndTypeGiven(t *testing.T) {
	var body map[string]any
	mock := &mockClient{
		getFunc: func(path string, query url.Values) ([]byte, error) {
			t.Fatal("read the stored content even though title and type were given")
			return nil, nil
		},
		putFunc: func(path string, b any) ([]byte, error) {
			body = b.(map[string]any)
			return []byte(`{}`), nil
		},
	}

	_, err := tools.UpdateContent(mock)(context.Background(), callRequest(map[string]any{
		"public_id": "abc",
		"title":     "New title",
		"type":      "poll",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body["title"] != "New title" || body["type"] != "poll" {
		t.Errorf("wrong body: %v", body)
	}
}
