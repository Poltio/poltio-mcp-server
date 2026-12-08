package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// DocsBaseURL is where Poltio/sdkdocs publishes every page as markdown
// (llms.txt index plus <route>/index.md).
const DocsBaseURL = "https://platform.poltio.com/docs/"

const maxDocBytes = 1 << 20

// shortcut: no cache, add an in-memory TTL cache if docs latency or rate shows up in Sentry
var docsHTTPClient = &http.Client{Timeout: 15 * time.Second}

// docRoutePattern keeps the fetch on the docs host: no "..", no scheme, no
// empty segments, no escapes.
var docRoutePattern = regexp.MustCompile(`^[a-z0-9-]+(/[a-z0-9-]+)*$`)

var errBadDocPage = errors.New(`page must be a docs route like "privacy" or "widget/howto"; call get_docs without page to list pages`)

// docRoute turns a route or a link copied from llms.txt into a bare route.
// "" means the index.
func docRoute(page string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(page))
	if i := strings.IndexAny(p, "#?"); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimPrefix(p, DocsBaseURL)
	p = strings.TrimPrefix(p, "/docs/")
	p = strings.TrimSuffix(p, "index.md")
	p = strings.Trim(p, "/")
	if p != "" && !docRoutePattern.MatchString(p) {
		return "", errBadDocPage
	}
	return p, nil
}

// GetDocs reads the public Poltio docs under baseURL, which must end in "/".
// Failures come back as isError results, not Go errors, so the model sees the
// message and can retry with another page.
func GetDocs(baseURL string) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := fetchDoc(ctx, baseURL, req.GetString("page", ""))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}
}

func fetchDoc(ctx context.Context, baseURL, page string) (string, error) {
	route, err := docRoute(page)
	if err != nil {
		return "", err
	}
	target := baseURL + "llms.txt"
	if route != "" {
		target = baseURL + route + "/index.md"
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	resp, err := docsHTTPClient.Do(r)
	if err != nil {
		return "", fmt.Errorf("get_docs: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("unknown docs page %q; call get_docs without page to list pages", route)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get_docs: docs site answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocBytes+1))
	if err != nil {
		return "", fmt.Errorf("get_docs: %w", err)
	}
	if len(body) > maxDocBytes {
		return "", fmt.Errorf("get_docs: page is larger than %d bytes", maxDocBytes)
	}
	if route == "" {
		return string(body), nil
	}
	return "Page: " + baseURL + route + "/\n\n" + string(body), nil
}
