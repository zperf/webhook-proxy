package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"
)

const (
	maxRequestBytes  = 4 << 20
	maxResponseBytes = 1 << 20
	deliveryTimeout  = 15 * time.Second
)

func main() {
	listen := flag.String("listen", ":4000", "Listen address")
	proxy := flag.String("http-proxy", "http://127.0.0.1:8899", "HTTP proxy address")
	prefix := flag.String("header-prefix", "X-Github-", "Header forward prefix (case-insensitive, empty for all)")
	flag.Parse()

	client, err := newClient(*proxy)
	if err != nil {
		slog.Error("Invalid -http-proxy", "error", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	app := newApp(client, *prefix)
	var shutdownErr error
	app.Hooks().OnPostShutdown(func(err error) error {
		shutdownErr = err
		return nil
	})
	err = app.Listen(*listen, fiber.ListenConfig{
		GracefulContext: ctx,
		ShutdownTimeout: deliveryTimeout + 5*time.Second,
	})
	stop()
	client.CloseIdleConnections()
	if err := errors.Join(err, shutdownErr); err != nil {
		slog.Error("Server stopped", "error", err)
		os.Exit(1)
	}
}

func newClient(proxyAddr string) (*http.Client, error) {
	proxy, err := url.Parse(proxyAddr)
	if err != nil || proxy.Hostname() == "" || strings.HasSuffix(proxy.Host, ":") ||
		(proxy.Path != "" && proxy.Path != "/") || proxy.RawQuery != "" || proxy.Fragment != "" {
		return nil, errors.New("expected an absolute proxy URL with a host and optional port")
	}
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("expected http, https, socks5 or socks5h scheme")
	}
	if port := proxy.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("proxy port must be between 1 and 65535")
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxy)
	transport.DisableCompression = true
	return &http.Client{
		Transport: transport,
		Timeout:   deliveryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func newApp(client *http.Client, headerPrefix string) *fiber.App {
	app := fiber.New(fiber.Config{
		// A RoundTripper may finish reading the request after Do returns.
		Immutable:                    true,
		DisablePreParseMultipartForm: true,
		DisableDefaultContentType:    true,
		BodyLimit:                    maxRequestBytes,
		ReadTimeout:                  10 * time.Second,
		WriteTimeout:                 deliveryTimeout + 5*time.Second,
		IdleTimeout:                  60 * time.Second,
	})
	app.Get("/", func(c fiber.Ctx) error {
		c.Set("Content-Type", "text/plain; charset=utf-8")
		return c.SendString("WebHook Proxy")
	})
	app.Post("/*", func(c fiber.Ctx) error {
		return forward(c, client, headerPrefix)
	})
	return app
}

func forward(c fiber.Ctx, client *http.Client, prefix string) error {
	start := time.Now()
	var host, failure string
	defer func() {
		slog.Info("Webhook delivery", "host", host, "delivery_id", c.Get("X-Github-Delivery"),
			"status", c.Response().StatusCode(), "duration", time.Since(start), "failure", failure)
	}()

	// Route parameters normalize escapes and omit the query. Keep the wire target intact.
	target, ok := strings.CutPrefix(c.OriginalURL(), "/")
	req, err := http.NewRequestWithContext(c.Context(), http.MethodPost, "https://"+target, bytes.NewReader(c.BodyRaw()))
	if !ok || err != nil || req.URL.Hostname() == "" || req.URL.User != nil {
		failure = "invalid_target"
		return c.SendStatus(http.StatusBadRequest)
	}
	host = req.URL.Host
	req.Header = c.GetReqHeaders()
	stripConnectionHeaders(req.Header)
	for name := range req.Header {
		if name == "Content-Type" || name == "Content-Encoding" {
			continue
		}
		if len(name) < len(prefix) || !strings.EqualFold(name[:len(prefix)], prefix) {
			delete(req.Header, name)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		failure = "round_trip"
		return gatewayError(c, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		failure = "unsupported_upgrade"
		return c.SendStatus(http.StatusBadGateway)
	}
	if resp.ContentLength > maxResponseBytes {
		failure = "response_too_large"
		return c.SendStatus(http.StatusBadGateway)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		failure = "read_response"
		return gatewayError(c, err)
	}
	if len(body) > maxResponseBytes {
		failure = "response_too_large"
		return c.SendStatus(http.StatusBadGateway)
	}

	stripConnectionHeaders(resp.Header)
	for _, name := range []string{"Content-Type", "Content-Encoding", "Content-Language", "Retry-After", "Location"} {
		if value := resp.Header.Get(name); value != "" {
			c.Set(name, value)
		}
	}
	return c.Status(resp.StatusCode).Send(body)
}

func gatewayError(c fiber.Ctx, err error) error {
	if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
		return c.SendStatus(http.StatusGatewayTimeout)
	}
	return c.SendStatus(http.StatusBadGateway)
}

func stripConnectionHeaders(h http.Header) {
	for _, line := range h.Values("Connection") {
		for field := range strings.SplitSeq(line, ",") {
			h.Del(strings.TrimSpace(field))
		}
	}
	// The new transport owns the destination and message framing.
	for _, name := range []string{"Host", "Content-Length", "Connection", "Proxy-Connection", "Keep-Alive",
		"Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(name)
	}
}
