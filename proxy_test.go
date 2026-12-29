package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func newForwardTestApp(t *testing.T, handler http.Handler, prefix string) (*fiber.App, string) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	client, err := newClient("http://127.0.0.1:8899")
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	t.Cleanup(client.CloseIdleConnections)
	return newApp(client, prefix), strings.TrimPrefix(srv.URL, "https://")
}

func forwardTestRequest(t *testing.T, app *fiber.App, method, target string, body io.Reader, headers http.Header) (*http.Response, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, "/"+target, body)
	for key, values := range headers {
		req.Header[key] = values
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestProxyForwardsRequests(t *testing.T) {
	type captured struct {
		uri    string
		body   []byte
		header http.Header
	}
	requests := make(chan captured, 3)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests <- captured{r.RequestURI, body, r.Header.Clone()}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	app, host := newForwardTestApp(t, handler, "X-GitHub-")
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	headers.Set("Content-Encoding", "identity")
	headers.Set("X-GitHub-Event", "push")
	headers.Add("X-GitHub-Tag", "one")
	headers.Add("X-GitHub-Tag", "two")
	headers.Set("Authorization", "Bearer secret")
	headers.Set("X-Other", "no")
	reqBody := `{"event":"push","n":1}`
	resp, body := forwardTestRequest(t, app, http.MethodPost, host+"/hooks", strings.NewReader(reqBody), headers)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("JSON response = %d %q content-type %q", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}
	got := <-requests
	if string(got.body) != reqBody || got.header.Get("Content-Type") != "application/json" ||
		got.header.Get("Content-Encoding") != "identity" || got.header.Get("X-Github-Event") != "push" {
		t.Fatalf("forwarded body=%q headers=%v", got.body, got.header)
	}
	if vals := got.header.Values("X-Github-Tag"); !slices.Equal(vals, []string{"one", "two"}) {
		t.Fatalf("duplicate header values = %q", vals)
	}
	if got.header.Get("Authorization") != "" || got.header.Get("X-Other") != "" {
		t.Fatalf("non-matching headers leaked: %v", got.header)
	}

	raw := "/hooks/a%2fb/c?tag=one&tag=two&q=hello%20world"
	resp, body = forwardTestRequest(t, app, http.MethodPost, host+raw, strings.NewReader("payload"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("raw response = %d %q", resp.StatusCode, body)
	}
	if got := <-requests; got.uri != raw || string(got.body) != "payload" {
		t.Fatalf("raw request = %q body=%q", got.uri, got.body)
	}

	allApp, allHost := newForwardTestApp(t, handler, "")
	allHeaders := http.Header{"X-Custom": {"value"}, "Connection": {"X-Hop"}, "X-Hop": {"local"}}
	resp, body = forwardTestRequest(t, allApp, http.MethodPost, allHost+"/passthrough", strings.NewReader("body"), allHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty prefix response = %d %q", resp.StatusCode, body)
	}
	if got := <-requests; got.header.Get("X-Custom") != "value" || got.header.Get("X-Hop") != "" {
		t.Fatalf("empty prefix headers = %v", got.header)
	}
}

func TestProxyRootEmptyPOSTAndClientState(t *testing.T) {
	app, host := newForwardTestApp(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) != 0 || r.Method != http.MethodPost || r.Header.Get("Cookie") != "" {
			http.Error(w, "expected empty POST without cookies", http.StatusBadRequest)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "test", Path: "/"})
		io.WriteString(w, r.RemoteAddr)
	}), "X-GitHub-")
	resp, body := forwardTestRequest(t, app, http.MethodGet, "", nil, nil)
	if resp.StatusCode != http.StatusOK || string(body) != "WebHook Proxy" {
		t.Fatalf("GET / = %d %q", resp.StatusCode, body)
	}
	var first string
	for i := range 2 {
		resp, body = forwardTestRequest(t, app, http.MethodPost, host+"/empty", nil, nil)
		if resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("delivery %d = %d %q", i+1, resp.StatusCode, body)
		}
		if i == 0 {
			first = string(body)
		} else if string(body) != first {
			t.Fatalf("connection not reused: %s then %s", first, body)
		}
	}
}

func TestProxyReturnsUpstreamResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body, contentType, retryAfter, location string
		status                                        int
	}{
		{"created", `{"id":7}`, "application/json", "", "", http.StatusCreated},
		{"noContent", "", "", "", "", http.StatusNoContent},
		{"rateLimited", "slow down", "text/plain", "120", "", http.StatusTooManyRequests},
		{"redirect", "", "", "", "/redirected", http.StatusFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			app, host := newForwardTestApp(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == "/redirected" {
					w.WriteHeader(http.StatusOK)
					return
				}
				for key, value := range map[string]string{"Content-Type": tc.contentType, "Retry-After": tc.retryAfter, "Location": tc.location} {
					if value != "" {
						w.Header().Set(key, value)
					}
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}), "X-GitHub-")
			resp, body := forwardTestRequest(t, app, http.MethodPost, host+"/hook", strings.NewReader("payload"), nil)
			if resp.StatusCode != tc.status || string(body) != tc.body || calls.Load() != 1 ||
				resp.Header.Get("Retry-After") != tc.retryAfter || resp.Header.Get("Location") != tc.location ||
				(tc.contentType != "" && resp.Header.Get("Content-Type") != tc.contentType) {
				t.Fatalf("got %d %q headers=%v calls=%d, want %+v", resp.StatusCode, body, resp.Header, calls.Load(), tc)
			}
		})
	}
}
