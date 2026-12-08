package tools_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Poltio/poltio-mcp-server/tools"
)

// docsServer serves body with status on every path and records the last path
// and the hit count.
func docsServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Value, *int32) {
	t.Helper()
	var path atomic.Value
	path.Store("")
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		path.Store(r.URL.Path)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &path, &hits
}

func docsText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	return res.Content[0].(mcp.TextContent).Text
}

func TestGetDocs_NoPageReturnsIndex(t *testing.T) {
	body := "# Poltio developer documentation"
	srv, path, _ := docsServer(t, 200, body)
	res, err := tools.GetDocs(srv.URL+"/")(context.Background(), callRequest(map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if path.Load() != "/llms.txt" {
		t.Errorf("path: want /llms.txt, got %q", path.Load())
	}
	if got := docsText(t, res); got != body {
		t.Errorf("text: want %q, got %q", body, got)
	}
}

func TestGetDocs_PageFetchesMarkdown(t *testing.T) {
	srv, path, _ := docsServer(t, 200, "# Privacy")
	res, err := tools.GetDocs(srv.URL+"/")(context.Background(), callRequest(map[string]any{"page": "privacy"}))
	if err != nil {
		t.Fatal(err)
	}
	if path.Load() != "/privacy/index.md" {
		t.Errorf("path: want /privacy/index.md, got %q", path.Load())
	}
	got := docsText(t, res)
	if !strings.HasPrefix(got, "Page: "+srv.URL+"/privacy/\n\n") || !strings.Contains(got, "# Privacy") {
		t.Errorf("unexpected text %q", got)
	}
}

func TestGetDocs_AcceptsIndexLinkForms(t *testing.T) {
	cases := map[string]string{
		"privacy":              "/privacy/index.md",
		"/privacy/":            "/privacy/index.md",
		"Privacy":              "/privacy/index.md",
		" privacy ":            "/privacy/index.md",
		"/docs/privacy/":       "/privacy/index.md",
		"privacy/index.md?x=1": "/privacy/index.md",
		"https://platform.poltio.com/docs/privacy/index.md":       "/privacy/index.md",
		"https://platform.poltio.com/docs/privacy/#who-does-what": "/privacy/index.md",
		"widget/howto": "/widget/howto/index.md",
		"https://platform.poltio.com/docs/widget/howto/index.md": "/widget/howto/index.md",
	}
	for page, want := range cases {
		t.Run(page, func(t *testing.T) {
			srv, path, _ := docsServer(t, 200, "ok")
			if _, err := tools.GetDocs(srv.URL+"/")(context.Background(), callRequest(map[string]any{"page": page})); err != nil {
				t.Fatal(err)
			}
			if path.Load() != want {
				t.Errorf("path: want %q, got %q", want, path.Load())
			}
		})
	}
}

// docsToolError calls get_docs and requires a tool-level error result
// (isError), which the model sees and can act on, not a JSON-RPC error.
func docsToolError(t *testing.T, ctx context.Context, srv *httptest.Server, args map[string]any) string {
	t.Helper()
	res, err := tools.GetDocs(srv.URL+"/")(ctx, callRequest(args))
	if err != nil {
		t.Fatalf("want isError result, got Go error %v", err)
	}
	if !res.IsError {
		t.Fatalf("want isError result, got %q", docsText(t, res))
	}
	return docsText(t, res)
}

func TestGetDocs_RejectsUnsafePage(t *testing.T) {
	for _, page := range []string{"../secret", "privacy/../../x", "https://evil.example/x", "%2e%2e/x", "a b", "privacy//x"} {
		t.Run(page, func(t *testing.T) {
			srv, _, hits := docsServer(t, 200, "ok")
			docsToolError(t, context.Background(), srv, map[string]any{"page": page})
			if n := atomic.LoadInt32(hits); n != 0 {
				t.Errorf("hits: want 0, got %d", n)
			}
		})
	}
}

func TestGetDocs_UnknownPage(t *testing.T) {
	srv, _, _ := docsServer(t, 404, "<html>not found</html>")
	msg := docsToolError(t, context.Background(), srv, map[string]any{"page": "nope"})
	if !strings.Contains(msg, `unknown docs page "nope"`) || !strings.Contains(msg, "call get_docs without page") || strings.Contains(msg, "<html>") {
		t.Errorf("unexpected error %q", msg)
	}
}

func TestGetDocs_UpstreamError(t *testing.T) {
	srv, _, _ := docsServer(t, 500, "boom")
	if msg := docsToolError(t, context.Background(), srv, map[string]any{}); !strings.Contains(msg, "500") {
		t.Errorf("want error mentioning 500, got %q", msg)
	}
}

func TestGetDocs_OversizedBody(t *testing.T) {
	srv, _, _ := docsServer(t, 200, strings.Repeat("a", 2<<20))
	docsToolError(t, context.Background(), srv, map[string]any{})
}

func TestGetDocs_HonoursContext(t *testing.T) {
	srv, _, _ := docsServer(t, 200, "ok")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	docsToolError(t, ctx, srv, map[string]any{})
}
