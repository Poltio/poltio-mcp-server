package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Poltio/poltio-mcp-server/client"
)

func TestThrottle(t *testing.T) {
	var th throttle
	now := time.Now()
	if !th.allow("a", now) || th.allow("a", now.Add(30*time.Second)) {
		t.Fatal("same key twice in a minute: want first only")
	}
	if !th.allow("a", now.Add(time.Minute)) {
		t.Fatal("same key in the next minute: want allowed")
	}
	for i := 1; i < maxEventsPerMinute; i++ {
		if !th.allow(strconv.Itoa(i), now.Add(time.Minute)) {
			t.Fatalf("key %d under the cap: want allowed", i)
		}
	}
	if th.allow("over", now.Add(time.Minute)) {
		t.Fatal("key over the cap: want dropped")
	}
}

func TestEventKeyIgnoresPerRequestText(t *testing.T) {
	gcs := func(op, obj, port string) *sentry.Event {
		return &sentry.Event{Exception: []sentry.Exception{{Type: "*fmt.wrapError", Value: op + `: Get "http://127.0.0.1:1/storage/v1/b/poltio/o/img%2F` + obj + `?alt=media": dial tcp 10.0.0.1:` + port + `: connect: connection refused`}}}
	}
	if eventKey(gcs("gcs read", "494a30704d4f", "443")) != eventKey(gcs("gcs read", "ee5abc9f0d21", "8443")) {
		t.Error("same failure on two objects: want one key")
	}
	if eventKey(gcs("gcs read", "494a30704d4f", "443")) == eventKey(gcs("gcs write", "494a30704d4f", "443")) {
		t.Error("read and write failures: want two keys")
	}
}

func TestEventKeySeparatesAPIFailures(t *testing.T) {
	ev := func(route string, fingerprint ...string) string {
		return eventKey(&sentry.Event{Message: "Poltio API", Fingerprint: fingerprint, Tags: map[string]string{"route": route}})
	}
	if ev("/a", "poltio-api", "500", "GET", "/a") == ev("/a", "poltio-api", "503", "GET", "/a") {
		t.Error("another status: want another key")
	}
	if ev("/a", "poltio-api", "503", "load_balancer") != ev("/b", "poltio-api", "503", "load_balancer") {
		t.Error("one outage on two endpoints: want one key, or it eats the event cap")
	}
}

// A failure must name the tool and show the API calls the tool made before it.
func TestToolCallEventHasToolAndEarlierCalls(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://k@o1.ingest.sentry.io/1", Transport: tr}); err != nil {
		t.Fatal(err)
	}
	defer sentry.CurrentHub().BindClient(nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer ts.Close()
	old := baseClient
	baseClient = client.NewForTest("tok", "7", ts.URL)
	defer func() { baseClient = old }()

	h := withSentry(withAuth(func(c *client.PoltioClient) toolHandler {
		return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_, _ = c.Get("/good", nil)
			c.SetOrg("8", "Other")
			_, err := c.Get("/bad", nil)
			return nil, err
		}
	}))
	req := mcp.CallToolRequest{}
	req.Params.Name = "add_answer"
	req.Params.Arguments = map[string]any{"title": "secret-title"}
	_, _ = h(t.Context(), req)

	if len(tr.Events()) != 1 {
		t.Fatalf("want one event, got %d", len(tr.Events()))
	}
	e := tr.Events()[0]
	if e.Tags["tool"] != "add_answer" || e.Tags["org_id"] != "8" {
		t.Errorf("tags = %v, want tool add_answer and org_id 8", e.Tags)
	}
	if len(e.Breadcrumbs) != 1 || e.Breadcrumbs[0].Message != "GET /good" {
		t.Errorf("breadcrumbs = %+v, want the earlier GET /good", e.Breadcrumbs)
	}
	if b, _ := json.Marshal(e); strings.Contains(string(b), "secret-title") || !strings.Contains(string(b), `"arguments":["title"]`) {
		t.Errorf("want argument names without values: %s", b)
	}
	if id, _ := baseClient.Org(); id != "8" {
		t.Errorf("organization switched inside a tool call must stick, got %s", id)
	}
}
