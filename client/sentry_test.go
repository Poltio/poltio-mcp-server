package client_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getsentry/sentry-go"

	"github.com/Poltio/poltio-mcp-server/client"
)

func TestAPIFailureReportsOnly5xxWithoutUserContent(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://k@o1.ingest.sentry.io/1", Transport: tr}); err != nil {
		t.Fatal(err)
	}
	defer sentry.CurrentHub().BindClient(nil)

	status := http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"email":"lead@example.com"}`))
	}))
	defer srv.Close()
	c := client.NewForTest("secret-token", "1", srv.URL)

	if _, err := c.Get("/platform/content", url.Values{"q": {"secret-query"}}); err == nil {
		t.Fatal("want an error for a 500")
	}
	events := tr.Events()
	if len(events) != 1 || events[0].Message != "Poltio API 500: GET /platform/content" || events[0].Tags["path"] != "/platform/content" {
		t.Fatalf("want one 'Poltio API 500: GET /platform/content' event tagged with the path, got %+v", events)
	}
	b, _ := json.Marshal(events[0])
	for _, leak := range []string{"lead@example.com", "secret-query", "secret-token"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("event leaks %q: %s", leak, b)
		}
	}

	status = http.StatusUnprocessableEntity
	_, _ = c.Get("/platform/content", nil)
	if n := len(tr.Events()); n != 1 {
		t.Fatalf("a 4xx is the caller's: want no new event, got %d events", n)
	}
}

func TestAPIFailureDetails(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://k@o1.ingest.sentry.io/1", Transport: tr}); err != nil {
		t.Fatal(err)
	}
	defer sentry.CurrentHub().BindClient(nil)

	mux := http.NewServeMux()
	mux.HandleFunc("/platform/content/ec7c4320-941d-493d-a6cf-9dcebd1f1164/question/272180/answer", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "secret-cookie")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("upstream connect error or disconnect/reset before headers. reset reason: connection failure"))
	})
	mux.HandleFunc("/dropped", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("/cut", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("{"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := client.NewForTest("secret-token", "42", srv.URL)
	last := func() *sentry.Event {
		t.Helper()
		if len(tr.Events()) == 0 {
			t.Fatal("want an event")
		}
		return tr.Events()[len(tr.Events())-1]
	}

	_, _ = c.Post("/platform/content/ec7c4320-941d-493d-a6cf-9dcebd1f1164/question/272180/answer", map[string]any{"title": "secret-title"})
	e := last()
	for k, want := range map[string]string{
		"route": "/platform/content/{id}/question/{id}/answer", "status": "503",
		"answered_by": "load_balancer", "org_id": "42", "method": "POST",
		"path": "/platform/content/ec7c4320-941d-493d-a6cf-9dcebd1f1164/question/272180/answer", "api_ip": "127.0.0.1",
	} {
		if e.Tags[k] != want {
			t.Errorf("tag %s = %q, want %q", k, e.Tags[k], want)
		}
	}
	b, _ := json.Marshal(e)
	for _, want := range []string{"connection failure", `"body_fields":["title"]`, "first_byte_ms", "connection_reused"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("event lacks %q: %s", want, b)
		}
	}
	for _, leak := range []string{"secret-title", "secret-cookie", "secret-token"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("event leaks %q", leak)
		}
	}

	_, _ = c.Post("/dropped", nil)
	if e := last(); e.Tags["failure"] != "connection_closed" || !strings.HasPrefix(e.Message, "Poltio API unreachable") {
		t.Errorf("dropped connection: got %q, tags %v", e.Message, e.Tags)
	}

	n := len(tr.Events())
	_, _ = c.Get("/cut", nil)
	if e := last(); len(tr.Events()) != n+1 || !strings.HasPrefix(e.Message, "Poltio API response cut off") {
		t.Errorf("truncated body: want one 'cut off' event, got %d, %q", len(tr.Events())-n, e.Message)
	}
}

// Emails, invite tokens and data source items are part of some paths.
func TestAPIFailureRedactsUserContentInPath(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://k@o1.ingest.sentry.io/1", Transport: tr}); err != nil {
		t.Fatal(err)
	}
	defer sentry.CurrentHub().BindClient(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := client.NewForTest("tok", "1", srv.URL).WithHub(sentry.CurrentHub().Clone())

	for path, leak := range map[string]string{
		"/platform/organizations/5/cancel-invite/john@example.com":     "john",
		"/platform/organizations/5/join/abcdeftoken":                   "abcdeftoken",
		"/platform/data-sources/5/items/" + url.PathEscape("jane/doe"): "doe",
		"/platform/leads/kim@example.com/codes":                        "kim",
	} {
		_, _ = c.Get(path, nil)
		_, _ = c.Get("/after", nil) // its breadcrumbs hold the call above
		for _, e := range tr.Events() {
			if b, _ := json.Marshal(e); strings.Contains(string(b), leak) {
				t.Errorf("%s: event leaks %q: %s", path, leak, b)
			}
		}
	}
}

// The IP matters most when nothing answers on it.
func TestUnreachableAPIEventHasIP(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://k@o1.ingest.sentry.io/1", Transport: tr}); err != nil {
		t.Fatal(err)
	}
	defer sentry.CurrentHub().BindClient(nil)
	srv := httptest.NewServer(nil)
	addr := srv.URL
	srv.Close()

	_, _ = client.NewForTest("tok", "1", addr).Get("/platform/content", nil)
	if len(tr.Events()) != 1 {
		t.Fatalf("want one event, got %d", len(tr.Events()))
	}
	if tags := tr.Events()[0].Tags; tags["api_ip"] != "127.0.0.1" || tags["failure"] != "connection_refused" {
		t.Errorf("tags = %v, want api_ip 127.0.0.1 and failure connection_refused", tags)
	}
}
