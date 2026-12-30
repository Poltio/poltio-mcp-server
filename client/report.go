package client

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
)

// apiCall records one API request for Sentry. Names, sizes and timings only:
// header, query and body values can carry tokens or lead PII (Poltio/issues#6483).
type apiCall struct {
	req   *http.Request
	start time.Time

	mu     sync.Mutex // the transport can still be dialing after Do returns
	timing sentry.Context
}

// newAPICall returns the call and req with connection tracing attached.
func newAPICall(req *http.Request) (*apiCall, *http.Request) {
	a := &apiCall{start: time.Now(), timing: sentry.Context{}}
	a.req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		DNSDone: func(i httptrace.DNSDoneInfo) {
			a.mark("dns_done_ms")
			ips := make([]string, len(i.Addrs))
			for n, addr := range i.Addrs {
				ips[n] = addr.String()
			}
			a.set("api_dns_ips", ips)
		},
		// Before the dial, so a failed connection still names the API's IP.
		ConnectStart:         func(_, addr string) { a.set("api_address", addr) },
		ConnectDone:          func(_, _ string, _ error) { a.mark("connect_done_ms") },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { a.mark("tls_done_ms") },
		WroteRequest:         func(httptrace.WroteRequestInfo) { a.mark("request_sent_ms") },
		GotFirstResponseByte: func() { a.mark("first_byte_ms") },
		GotConn: func(i httptrace.GotConnInfo) {
			a.mark("got_connection_ms")
			a.set("connection_reused", i.Reused)
			a.set("connection_idle_ms", i.IdleTime.Milliseconds())
			a.set("api_address", i.Conn.RemoteAddr().String())
		},
	}))
	return a, a.req
}

func (a *apiCall) set(key string, v any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.timing[key] = v
}

func (a *apiCall) mark(key string) { a.set(key, time.Since(a.start).Milliseconds()) }

// breadcrumb leaves a trace of the call on hub, so a later failure in the same
// tool call shows what ran before it.
func (a *apiCall) breadcrumb(hub *sentry.Hub, status int) {
	if hub == nil {
		return
	}
	path, _ := safePath(a.req.URL.Path)
	hub.AddBreadcrumb(&sentry.Breadcrumb{
		Type:     "http",
		Category: "poltio-api",
		Message:  a.req.Method + " " + path,
		Data:     map[string]any{"status_code": status, "duration_ms": time.Since(a.start).Milliseconds()},
	}, nil)
}

// report sends an unreachable or 5xx Poltio API to Sentry: those are ours to
// fix, while a 4xx is the caller's. resp is nil when no response arrived, and
// err is set when the call or the reading of its body failed.
func (a *apiCall) report(hub *sentry.Hub, orgID string, timeout time.Duration, resp *http.Response, body []byte, err error) {
	if hub == nil {
		hub = sentry.CurrentHub().Clone()
		hub.Scope().SetPropagationContext(sentry.NewPropagationContext())
	} else {
		hub = hub.Clone()
	}
	a.mark("total_ms")
	a.mu.Lock()
	timing := maps.Clone(a.timing)
	a.mu.Unlock()
	timing["timeout_ms"] = timeout.Milliseconds()

	path, route := safePath(a.req.URL.Path)
	tags := map[string]string{
		"method":   a.req.Method,
		"path":     path,
		"route":    route,
		"api_host": a.req.URL.Host,
	}
	if orgID != "" {
		tags["org_id"] = orgID
	}
	if addr, ok := timing["api_address"].(string); ok {
		tags["api_ip"], _, _ = net.SplitHostPort(addr)
	}
	request := sentry.Context{
		"content_type": mediaType(a.req.Header),
		"body_bytes":   a.req.ContentLength,
		"query_params": slices.Sorted(maps.Keys(a.req.URL.Query())),
	}
	if a.req.GetBody != nil && mediaType(a.req.Header) == "application/json" {
		if rc, e := a.req.GetBody(); e == nil {
			b, _ := io.ReadAll(rc)
			_ = rc.Close()
			request["body_fields"] = jsonFields(b)
		}
	}

	var message string
	var fingerprint []string
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err // ue.Error() quotes the URL with its query
		}
		kind := failureKind(err)
		tags["failure"] = kind
		message = "Poltio API unreachable: " + err.Error()
		if resp != nil {
			message = "Poltio API response cut off: " + err.Error()
		}
		fingerprint = []string{"poltio-api", kind}
		hub.Scope().SetContext("API error", sentry.Context{"text": err.Error(), "types": errorTypes(err)})
	}
	if resp != nil {
		tags["status"] = fmt.Sprint(resp.StatusCode)
		response := sentry.Context{
			"status":       resp.StatusCode,
			"protocol":     resp.Proto,
			"body_bytes":   len(body),
			"body_fields":  jsonFields(body),
			"header_names": slices.Sorted(maps.Keys(resp.Header)),
		}
		for _, h := range []string{"Content-Type", "Date", "Retry-After", "Server", "Via", "X-Request-Id"} {
			if v := resp.Header.Get(h); v != "" {
				response[h] = v
			}
		}
		if err == nil {
			tags["answered_by"] = "api"
			message = fmt.Sprintf("Poltio API %d: %s %s", resp.StatusCode, a.req.Method, route)
			// Each failing endpoint is its own bug, but a load balancer
			// failure is one problem whichever endpoint it hits.
			fingerprint = []string{"poltio-api", tags["status"], a.req.Method, route}
			if text := loadBalancerText(body); text != "" {
				tags["answered_by"] = "load_balancer"
				response["body"] = text
				message = fmt.Sprintf("Poltio API %d from the load balancer", resp.StatusCode)
				fingerprint = []string{"poltio-api", tags["status"], "load_balancer"}
			}
		}
		hub.Scope().SetContext("API response", response)
	}

	hub.Scope().SetLevel(sentry.LevelError)
	hub.Scope().SetTags(tags)
	hub.Scope().SetContext("API request", request)
	hub.Scope().SetContext("API timing", timing)
	hub.Scope().SetFingerprint(fingerprint)
	hub.CaptureMessage(message)
}

var (
	pathWord = regexp.MustCompile(`^[a-z]*(-[a-z]+)*$`)
	pathID   = regexp.MustCompile(`^(\d+|[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})$`)
)

// safePath returns path with only its fixed words, numbers and UUIDs, and the
// route with those ids replaced too. Some paths end in user content: an email,
// an invite token or a data source item.
func safePath(p string) (path, route string) {
	segs := strings.Split(p, "/")
	routeSegs := slices.Clone(segs)
	for i, s := range segs {
		if i > 0 && slices.Contains([]string{"items", "join", "cancel-invite"}, segs[i-1]) {
			// Everything after it, since an item can hold slashes.
			return strings.Join(append(segs[:i], "{redacted}"), "/"), strings.Join(append(routeSegs[:i], "{redacted}"), "/")
		}
		if pathWord.MatchString(s) {
			continue
		}
		routeSegs[i] = "{id}"
		if !pathID.MatchString(s) {
			segs[i] = "{redacted}"
		}
	}
	return strings.Join(segs, "/"), strings.Join(routeSegs, "/")
}

func mediaType(h http.Header) string {
	t, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	return t
}

// jsonFields lists the top-level field names of a JSON object, never values.
func jsonFields(b []byte) []string {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(m))
}

// loadBalancerText returns the body when Google's load balancer wrote it, which
// means the API never answered. Its texts are fixed, so they are safe to send.
func loadBalancerText(body []byte) string {
	s := strings.TrimSpace(string(body))
	for _, prefix := range []string{"upstream connect error", "upstream request timeout", "no healthy upstream"} {
		if strings.HasPrefix(s, prefix) {
			return s[:min(len(s), 300)]
		}
	}
	return ""
}

func failureKind(err error) string {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "dns"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return "tls"
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return "timeout"
	}
	switch {
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_closed"
	}
	return "other"
}

func errorTypes(err error) []string {
	var types []string
	for ; err != nil; err = errors.Unwrap(err) {
		types = append(types, fmt.Sprintf("%T", err))
	}
	return types
}
