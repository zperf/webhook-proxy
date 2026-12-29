# WebHook Proxy

## Usage

The server listens on `:4000` and uses the HTTP proxy at `http://127.0.0.1:8899` by default. To listen only on localhost:

```bash
go run main.go -listen 127.0.0.1:4000
```

A POST to

```
http://127.0.0.1:4000/hooks.foo.bar/abc123?channel=dev
```

is forwarded to

```
https://hooks.foo.bar/abc123?channel=dev
```

Use `-http-proxy` to set the outbound proxy URL. `-header-prefix` matches header names case-insensitively (default `X-Github-`, empty for all end-to-end request headers). `Content-Type` and `Content-Encoding` are forwarded regardless of the prefix.

The proxy returns the upstream status and body, including errors and redirects, along with `Content-Type`, `Content-Encoding`, `Content-Language`, `Retry-After` and `Location` when present. It does not follow redirects.

Requests over 4 MiB return 413. Responses over 1 MiB and upstream transport failures return 502. The 15-second delivery deadline includes reading the response body; a timeout returns 504. A timeout does not mean the receiver rejected the event.

SIGINT and SIGTERM stop new connections and allow up to 20 seconds for in-flight requests to finish.
