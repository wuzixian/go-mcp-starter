package tools_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wuzixian/go-mcp-starter/internal/tools"
)

func hostFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	return u.Host
}

func TestIsBlockedIP(t *testing.T) {
	tests := []struct {
		ip      string
		blocked bool
	}{
		// Loopback
		{"127.0.0.1", true},
		{"127.255.255.254", true},
		{"::1", true},
		// RFC 1918 private
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"172.31.255.254", true},
		{"192.168.1.10", true},
		// IPv6 ULA
		{"fc00::1", true},
		{"fd12:3456:789a::1", true},
		// Link-local / cloud metadata
		{"169.254.169.254", true},
		{"fe80::1", true},
		// Unspecified & special ranges
		{"0.0.0.0", true},
		{"::", true},
		{"100.64.0.1", true},
		{"224.0.0.1", true},
		{"240.0.0.1", true},
		{"64:ff9b::1", true},
		// IPv4-mapped IPv6 bypass attempts
		{"::ffff:127.0.0.1", true},
		{"::ffff:10.0.0.1", true},
		{"::ffff:169.254.169.254", true},
		// Public IPs (allowed)
		{"1.1.1.1", false},
		{"8.8.8.8", false},
		{"93.184.216.34", false},
		{"172.15.255.255", false},
		{"172.32.0.1", false},
		{"2606:2800:220:1:248:1893:25c8:1946", false},
		{"::ffff:93.184.216.34", false},
	}

	for _, tc := range tests {
		t.Run(tc.ip, func(t *testing.T) {
			addr, err := netip.ParseAddr(tc.ip)
			if err != nil {
				t.Fatalf("ParseAddr(%q): %v", tc.ip, err)
			}
			if got := tools.IsBlockedIP(addr); got != tc.blocked {
				t.Errorf("IsBlockedIP(%s) = %v, want %v", tc.ip, got, tc.blocked)
			}
		})
	}
}

func TestRestToolAllowlistAllowAndDeny(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"method":"` + r.Method + `","hdr":"` + r.Header.Get("X-Custom") + `","body":"` + string(body) + `"}`))
	}))
	defer ts.Close()

	allowedHost := hostFromURL(t, ts.URL)

	restTool := tools.NewRestTool(tools.RestConfig{
		AllowedHosts:    []string{strings.ToUpper(allowedHost), "API.GITHUB.COM"},
		Timeout:         2 * time.Second,
		MaxBodyBytes:    4096,
		RetryBackoff:    10 * time.Millisecond,
		AllowPrivateIPs: true,
	})

	t.Run("allows allowlisted host with default GET method", func(t *testing.T) {
		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL: ts.URL + "/items",
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.StatusCode != http.StatusCreated {
			t.Fatalf("StatusCode = %d, want %d", out.StatusCode, http.StatusCreated)
		}
		if out.ContentType != "application/json" {
			t.Errorf("ContentType = %q, want application/json", out.ContentType)
		}
		if !strings.Contains(out.Body, `"method":"GET"`) {
			t.Errorf("Body = %q, want GET method", out.Body)
		}
		if out.Truncated {
			t.Error("expected Truncated=false")
		}
	})

	t.Run("forwards POST method, headers, and body", func(t *testing.T) {
		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			Method:  "post",
			URL:     ts.URL + "/items",
			Headers: map[string]string{"X-Custom": "demo-val"},
			Body:    "hello-body",
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !strings.Contains(out.Body, `"method":"POST"`) ||
			!strings.Contains(out.Body, `"hdr":"demo-val"`) ||
			!strings.Contains(out.Body, `"body":"hello-body"`) {
			t.Fatalf("unexpected response body: %s", out.Body)
		}
	})

	t.Run("rejects host outside allowlist", func(t *testing.T) {
		_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL: "https://evil.example.com/secret",
		})
		if err == nil || !strings.Contains(err.Error(), "allowlist") {
			t.Fatalf("expected allowlist rejection error, got: %v", err)
		}
	})

	t.Run("rejects prefix/suffix spoofed hostname", func(t *testing.T) {
		for _, badURL := range []string{
			"https://api.github.com.evil.com/data",
			"https://evil-api.github.com/data",
			"https://api.github.com@evil.com/data",
		} {
			if _, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{URL: badURL}); err == nil {
				t.Errorf("expected %q to be rejected", badURL)
			}
		}
	})

	t.Run("rejects disallowed URL schemes", func(t *testing.T) {
		for _, badURL := range []string{"file:///etc/passwd", "ftp://api.github.com/pub", "gopher://api.github.com/"} {
			_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{URL: badURL})
			if err == nil || !strings.Contains(err.Error(), "scheme") {
				t.Errorf("URL %q: expected scheme error, got: %v", badURL, err)
			}
		}
	})

	t.Run("rejects disallowed HTTP method and Host header override", func(t *testing.T) {
		_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			Method: "TRACE",
			URL:    ts.URL,
		})
		if err == nil || !strings.Contains(err.Error(), "unsupported HTTP method") {
			t.Fatalf("expected unsupported method error, got: %v", err)
		}

		_, err = restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL:     ts.URL,
			Headers: map[string]string{"Host": "spoofed.internal"},
		})
		if err == nil || !strings.Contains(err.Error(), "Host") {
			t.Fatalf("expected Host header error, got: %v", err)
		}
	})
}

func TestRestToolSSRFBlocksPrivateAndLoopbackIPs(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("should never be reached"))
	}))
	defer ts.Close()

	t.Run("blocks loopback httptest server when AllowPrivateIPs is false", func(t *testing.T) {
		restTool := tools.NewRestTool(tools.RestConfig{
			AllowedHosts: []string{hostFromURL(t, ts.URL)},
			Timeout:      2 * time.Second,
			RetryBackoff: 10 * time.Millisecond,
		})

		_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL: ts.URL + "/internal",
		})
		if err == nil || !strings.Contains(err.Error(), "SSRF") {
			t.Fatalf("expected SSRF block error, got: %v", err)
		}
	})

	t.Run("blocks allowlisted domain resolving to private IP without retrying", func(t *testing.T) {
		var lookups atomic.Int32
		restTool := tools.NewRestTool(tools.RestConfig{
			AllowedHosts: []string{"internal.example.com"},
			Timeout:      2 * time.Second,
			RetryBackoff: 10 * time.Millisecond,
			LookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
				lookups.Add(1)
				return []net.IPAddr{{IP: net.ParseIP("10.0.0.42")}}, nil
			},
		})

		_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			Method: "GET",
			URL:    "http://internal.example.com/metadata",
		})
		if err == nil || !strings.Contains(err.Error(), "SSRF") {
			t.Fatalf("expected SSRF block error, got: %v", err)
		}
		if got := lookups.Load(); got != 1 {
			t.Fatalf("DNS lookups = %d, want 1 (SSRF block must not be retried)", got)
		}
	})
}

func TestRestToolRedirectValidation(t *testing.T) {
	disallowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("secret-from-disallowed-host"))
	}))
	defer disallowedSrv.Close()

	var allowedSrv *httptest.Server
	allowedSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect-out":
			http.Redirect(w, r, disallowedSrv.URL+"/steal", http.StatusFound)
		case "/redirect-scheme":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/redirect-same":
			http.Redirect(w, r, allowedSrv.URL+"/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("reached-final"))
		}
	}))
	defer allowedSrv.Close()

	restTool := tools.NewRestTool(tools.RestConfig{
		AllowedHosts:    []string{hostFromURL(t, allowedSrv.URL)},
		Timeout:         2 * time.Second,
		RetryBackoff:    10 * time.Millisecond,
		AllowPrivateIPs: true,
	})

	t.Run("blocks redirect to host outside allowlist", func(t *testing.T) {
		_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL: allowedSrv.URL + "/redirect-out",
		})
		if err == nil || !strings.Contains(err.Error(), "redirect target rejected") {
			t.Fatalf("expected redirect rejection error, got: %v", err)
		}
	})

	t.Run("blocks redirect to disallowed scheme", func(t *testing.T) {
		_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL: allowedSrv.URL + "/redirect-scheme",
		})
		if err == nil || !strings.Contains(err.Error(), "redirect target rejected") {
			t.Fatalf("expected redirect scheme rejection error, got: %v", err)
		}
	})

	t.Run("follows redirect staying within allowlist", func(t *testing.T) {
		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			URL: allowedSrv.URL + "/redirect-same",
		})
		if err != nil {
			t.Fatalf("expected allowlisted redirect to succeed, got: %v", err)
		}
		if out.StatusCode != http.StatusOK || out.Body != "reached-final" {
			t.Fatalf("unexpected output: %+v", out)
		}
	})
}

func TestRestToolBodyTruncation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Path == "/exact" {
			_, _ = w.Write([]byte("1234567890"))
			return
		}
		_, _ = w.Write([]byte("1234567890EXTRA"))
	}))
	defer ts.Close()

	restTool := tools.NewRestTool(tools.RestConfig{
		AllowedHosts:    []string{hostFromURL(t, ts.URL)},
		Timeout:         2 * time.Second,
		MaxBodyBytes:    10,
		AllowPrivateIPs: true,
	})

	t.Run("truncates body exceeding MaxBodyBytes", func(t *testing.T) {
		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{URL: ts.URL + "/large"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !out.Truncated || out.Body != "1234567890" {
			t.Fatalf("got Body=%q Truncated=%v, want 1234567890/true", out.Body, out.Truncated)
		}
	})

	t.Run("does not truncate body equal to MaxBodyBytes", func(t *testing.T) {
		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{URL: ts.URL + "/exact"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.Truncated || out.Body != "1234567890" {
			t.Fatalf("got Body=%q Truncated=%v, want 1234567890/false", out.Body, out.Truncated)
		}
	})
}

func TestRestToolGETRetryOn503AndTransientError(t *testing.T) {
	t.Run("GET retries once on 503 and succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("temporary overload"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("recovered"))
		}))
		defer ts.Close()

		restTool := tools.NewRestTool(tools.RestConfig{
			AllowedHosts:    []string{hostFromURL(t, ts.URL)},
			Timeout:         2 * time.Second,
			RetryBackoff:    15 * time.Millisecond,
			AllowPrivateIPs: true,
		})

		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			Method: "GET",
			URL:    ts.URL,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.StatusCode != http.StatusOK || out.Body != "recovered" {
			t.Fatalf("unexpected output: %+v", out)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("POST does not retry on 503", func(t *testing.T) {
		var attempts atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("unavailable"))
		}))
		defer ts.Close()

		restTool := tools.NewRestTool(tools.RestConfig{
			AllowedHosts:    []string{hostFromURL(t, ts.URL)},
			Timeout:         2 * time.Second,
			RetryBackoff:    15 * time.Millisecond,
			AllowPrivateIPs: true,
		})

		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			Method: "POST",
			URL:    ts.URL,
			Body:   `{"x":1}`,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("StatusCode = %d, want 503", out.StatusCode)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("POST attempts = %d, want 1", got)
		}
	})

	t.Run("GET retries once on transient connection drop", func(t *testing.T) {
		var attempts atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("recovered-after-drop"))
		}))
		defer ts.Close()

		restTool := tools.NewRestTool(tools.RestConfig{
			AllowedHosts:    []string{hostFromURL(t, ts.URL)},
			Timeout:         2 * time.Second,
			RetryBackoff:    15 * time.Millisecond,
			AllowPrivateIPs: true,
		})

		out, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
			Method: "GET",
			URL:    ts.URL,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.StatusCode != http.StatusOK || out.Body != "recovered-after-drop" {
			t.Fatalf("unexpected output: %+v", out)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})
}

func TestRestToolTimeout(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(release)
		ts.Close()
	}()

	restTool := tools.NewRestTool(tools.RestConfig{
		AllowedHosts:    []string{hostFromURL(t, ts.URL)},
		Timeout:         80 * time.Millisecond,
		RetryBackoff:    10 * time.Millisecond,
		AllowPrivateIPs: true,
	})

	start := time.Now()
	_, err := restTool.Execute(context.Background(), tools.CallRESTAPIInput{
		Method: "GET",
		URL:    ts.URL + "/slow",
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("expected deadline exceeded error, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}
