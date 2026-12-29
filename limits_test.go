package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

type limitsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f limitsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNewClientRejectsInvalidProxyAddresses(t *testing.T) {
	for _, addr := range []string{
		"",
		"http://",
		"http://:8899",
		"ftp://127.0.0.1:8899",
		"http://127.0.0.1:notaport",
		"http://127.0.0.1:0",
		"http://127.0.0.1:65536",
		"http://127.0.0.1:8899/path",
	} {
		if _, err := newClient(addr); err == nil {
			t.Errorf("newClient(%q) succeeded, want an error", addr)
		}
	}
}

func TestRequestLimit(t *testing.T) {
	// app.Test returns the parser error instead of the HTTP response for oversized bodies.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upstream := limitsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		if n, err := io.Copy(io.Discard, req.Body); err != nil || n != maxRequestBytes {
			return nil, errors.New("request failed to reach upstream intact")
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Body:          io.NopCloser(strings.NewReader("ok")),
			ContentLength: 2,
		}, nil
	})
	app := newApp(&http.Client{Transport: upstream}, "")
	cfg := fiber.ListenConfig{GracefulContext: t.Context(), DisableStartupMessage: true}
	done := make(chan error, 1)
	go func() { done <- app.Listener(ln, cfg) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{ExpectContinueTimeout: time.Second}}
	data := make([]byte, maxRequestBytes+1)
	for _, tc := range []struct{ size, status int }{
		{maxRequestBytes, http.StatusOK},
		{maxRequestBytes + 1, http.StatusRequestEntityTooLarge},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+ln.Addr().String()+"/example.com/hook", bytes.NewReader(data[:tc.size]))
		if err != nil {
			t.Fatal(err)
		}
		req.Close = true
		req.Header.Set("Expect", "100-continue")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%d bytes: status = %d, want %d", tc.size, resp.StatusCode, tc.status)
		}
	}
}

func TestProxyLimits(t *testing.T) {
	const marker = "partial-response-leak"
	tests := []struct {
		name       string
		rt         http.RoundTripper
		wantStatus int
		wantLen    int
		forbid     bool
	}{
		{
			name: "transport error returns 502",
			rt: limitsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial failed")
			}),
			wantStatus: http.StatusBadGateway,
		},
		{
			name: "request deadline returns 504",
			rt: limitsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			}),
			wantStatus: http.StatusGatewayTimeout,
		},
		{
			name: "response body deadline returns 504",
			rt: limitsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				pr, pw := io.Pipe()
				pw.CloseWithError(context.DeadlineExceeded)
				return &http.Response{StatusCode: http.StatusOK, Body: pr, ContentLength: -1}, nil
			}),
			wantStatus: http.StatusGatewayTimeout,
		},
		{
			name: "exact maxResponseBytes succeeds",
			rt: limitsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				body := bytes.Repeat([]byte("a"), maxResponseBytes)
				return &http.Response{
					StatusCode:    http.StatusOK,
					Body:          io.NopCloser(bytes.NewReader(body)),
					ContentLength: int64(len(body)),
				}, nil
			}),
			wantStatus: http.StatusOK,
			wantLen:    maxResponseBytes,
		},
		{
			name: "oversized declared response returns 502",
			rt: limitsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Body:          http.NoBody,
					ContentLength: maxResponseBytes + 1,
				}, nil
			}),
			wantStatus: http.StatusBadGateway,
		},
		{
			name: "oversized chunked response returns 502 without leaking",
			rt: limitsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				body := io.MultiReader(strings.NewReader(marker), bytes.NewReader(make([]byte, maxResponseBytes)))
				return &http.Response{
					StatusCode:       http.StatusOK,
					Body:             io.NopCloser(body),
					ContentLength:    -1,
					TransferEncoding: []string{"chunked"},
				}, nil
			}),
			wantStatus: http.StatusBadGateway,
			forbid:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/example.com/hook", nil)
			resp, err := newApp(&http.Client{Transport: tt.rt}, "").Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if tt.wantLen > 0 && len(body) != tt.wantLen {
				t.Fatalf("body length = %d, want %d", len(body), tt.wantLen)
			}
			if tt.forbid && bytes.Contains(body, []byte(marker)) {
				t.Fatal("response leaked partial upstream payload")
			}
		})
	}
}
