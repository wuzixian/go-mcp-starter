package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// CallRESTAPIToolName is the MCP tool name for the allowlisted REST API proxy.
	CallRESTAPIToolName = "call_rest_api"

	DefaultHTTPTimeout      = 10 * time.Second
	DefaultHTTPMaxBodyBytes = int64(1 << 20) // 1 MiB (1048576 bytes)
	DefaultHTTPRetryBackoff = 200 * time.Millisecond
	maxHTTPRedirects        = 10
)

var (
	cgnatPrefix    = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix  = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4     = netip.MustParsePrefix("240.0.0.0/4")
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
)

type ssrfBlockedError struct {
	host string
	ip   string
}

func (e *ssrfBlockedError) Error() string {
	return fmt.Sprintf("SSRF protection blocked connection to host %q (resolved to restricted IP %s)", e.host, e.ip)
}

type redirectBlockedError struct {
	reason string
}

func (e *redirectBlockedError) Error() string {
	return e.reason
}

// RestConfig configures the call_rest_api MCP tool.
type RestConfig struct {
	AllowedHosts []string
	Timeout      time.Duration
	MaxBodyBytes int64
	RetryBackoff time.Duration
	Logger       *slog.Logger

	// AllowPrivateIPs disables private/loopback IP blocking in DialContext.
	// Must remain false in production; provided strictly for local tests (e.g., httptest.Server).
	AllowPrivateIPs bool
	// LookupIPAddr overrides DNS resolution in DialContext when non-nil (for unit tests).
	LookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
}

// CallRESTAPIInput defines the input parameters for call_rest_api.
type CallRESTAPIInput struct {
	Method  string            `json:"method,omitempty" jsonschema:"HTTP method: GET, POST, PUT, PATCH, or DELETE (defaults to GET)"`
	URL     string            `json:"url" jsonschema:"Target http or https URL whose host is permitted by MCP_ALLOWED_HOSTS"`
	Headers map[string]string `json:"headers,omitempty" jsonschema:"Optional HTTP request headers"`
	Body    string            `json:"body,omitempty" jsonschema:"Optional request body string"`
}

// CallRESTAPIOutput defines the structured JSON response returned by call_rest_api.
type CallRESTAPIOutput struct {
	StatusCode  int    `json:"status_code" jsonschema:"HTTP response status code"`
	ContentType string `json:"content_type" jsonschema:"HTTP response Content-Type header value"`
	Body        string `json:"body" jsonschema:"Response body text, possibly truncated to max_body_bytes"`
	Truncated   bool   `json:"truncated" jsonschema:"True when the response body exceeded the configured maximum byte limit"`
	DurationMS  int64  `json:"duration_ms" jsonschema:"Total request duration in milliseconds"`
}

type allowedHostEntry struct {
	host string // lowercase hostname without brackets
	port string // empty when any port is allowed for this host
}

// RestTool proxies HTTP requests strictly to allowlisted external hosts with SSRF,
// redirect, timeout, response-size, and GET-retry safeguards.
type RestTool struct {
	cfg       RestConfig
	allowlist []allowedHostEntry
	client    *http.Client
}

// NewRestTool constructs a RestTool with SSRF-protected transport and redirect validation.
func NewRestTool(cfg RestConfig) *RestTool {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultHTTPTimeout
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultHTTPMaxBodyBytes
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = DefaultHTTPRetryBackoff
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	r := &RestTool{
		cfg:       cfg,
		allowlist: parseHostAllowlist(cfg.AllowedHosts),
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never bypass DialContext SSRF checks via env proxies.
		DialContext:           r.safeDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   minDuration(cfg.Timeout, 10*time.Second),
		ExpectContinueTimeout: 1 * time.Second,
	}

	r.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return &redirectBlockedError{
					reason: fmt.Sprintf("stopped after %d redirects", maxHTTPRedirects),
				}
			}
			if _, err := r.validateTargetURL(req.URL.String()); err != nil {
				return &redirectBlockedError{
					reason: fmt.Sprintf("redirect target rejected: %v", err),
				}
			}
			return nil
		},
	}

	return r
}

// RegisterRestTool registers call_rest_api on the provided MCP server.
func RegisterRestTool(mcpServer *mcp.Server, cfg RestConfig) *RestTool {
	tool := NewRestTool(cfg)
	openWorld := true

	mcp.AddTool(
		mcpServer,
		&mcp.Tool{
			Name:  CallRESTAPIToolName,
			Title: "Call REST API",
			Description: "Proxies an HTTP(S) REST API request (GET, POST, PUT, PATCH, DELETE) strictly to hosts " +
				"matching MCP_ALLOWED_HOSTS, enforcing anti-SSRF IP filtering, redirect allowlist checks, " +
				"timeouts, response body size caps, and single retry on transient GET errors.",
			Annotations: &mcp.ToolAnnotations{
				Title:         "Call REST API",
				OpenWorldHint: &openWorld,
			},
		},
		tool.Handle,
	)

	return tool
}

// Handle implements the MCP tool handler for call_rest_api.
func (r *RestTool) Handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input CallRESTAPIInput,
) (*mcp.CallToolResult, CallRESTAPIOutput, error) {
	out, err := r.Execute(ctx, input)
	if err != nil {
		return nil, CallRESTAPIOutput{}, err
	}
	return nil, out, nil
}

// Execute validates the request and performs the protected HTTP call.
func (r *RestTool) Execute(ctx context.Context, input CallRESTAPIInput) (CallRESTAPIOutput, error) {
	if len(r.allowlist) == 0 {
		return CallRESTAPIOutput{}, errors.New("call_rest_api allowlist is empty")
	}

	method, err := validateHTTPMethod(input.Method)
	if err != nil {
		return CallRESTAPIOutput{}, err
	}

	targetURL, err := r.validateTargetURL(input.URL)
	if err != nil {
		return CallRESTAPIOutput{}, err
	}

	if err := validateRequestHeaders(input.Headers); err != nil {
		return CallRESTAPIOutput{}, err
	}

	callCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()

	start := time.Now()
	maxAttempts := 1
	if method == http.MethodGet {
		maxAttempts = 2
	}

	var resp *http.Response
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var bodyReader io.Reader
		if input.Body != "" {
			bodyReader = strings.NewReader(input.Body)
		}

		req, reqErr := http.NewRequestWithContext(callCtx, method, targetURL.String(), bodyReader)
		if reqErr != nil {
			return CallRESTAPIOutput{}, fmt.Errorf("build HTTP request: %w", reqErr)
		}
		for k, v := range input.Headers {
			req.Header.Set(k, v)
		}

		resp, err = r.client.Do(req)
		if err != nil {
			if attempt+1 < maxAttempts && shouldRetryError(callCtx, err) {
				r.cfg.Logger.DebugContext(callCtx, "retrying GET request after transient error",
					slog.String("tool", CallRESTAPIToolName),
					slog.String("host", targetURL.Hostname()),
					slog.Any("error", err),
				)
				if sleepErr := sleepWithContext(callCtx, r.cfg.RetryBackoff); sleepErr != nil {
					return CallRESTAPIOutput{}, fmt.Errorf("request failed before retry: %w", sleepErr)
				}
				continue
			}
			return CallRESTAPIOutput{}, fmt.Errorf("HTTP request failed: %w", err)
		}

		if attempt+1 < maxAttempts && isRetryableStatus(resp.StatusCode) {
			statusCode := resp.StatusCode
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			r.cfg.Logger.DebugContext(callCtx, "retrying GET request after retryable status",
				slog.String("tool", CallRESTAPIToolName),
				slog.String("host", targetURL.Hostname()),
				slog.Int("status_code", statusCode),
			)
			if sleepErr := sleepWithContext(callCtx, r.cfg.RetryBackoff); sleepErr != nil {
				return CallRESTAPIOutput{}, fmt.Errorf("request canceled during retry backoff: %w", sleepErr)
			}
			continue
		}

		break
	}

	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	limited := io.LimitReader(resp.Body, r.cfg.MaxBodyBytes+1)
	rawBody, err := io.ReadAll(limited)
	if err != nil {
		return CallRESTAPIOutput{}, fmt.Errorf("read response body: %w", err)
	}

	truncated := false
	if int64(len(rawBody)) > r.cfg.MaxBodyBytes {
		truncated = true
		rawBody = rawBody[:r.cfg.MaxBodyBytes]
	}

	out := CallRESTAPIOutput{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        string(rawBody),
		Truncated:   truncated,
		DurationMS:  time.Since(start).Milliseconds(),
	}

	r.cfg.Logger.DebugContext(ctx, "executed call_rest_api",
		slog.String("tool", CallRESTAPIToolName),
		slog.String("method", method),
		slog.String("host", targetURL.Hostname()),
		slog.Int("status_code", out.StatusCode),
		slog.Bool("truncated", out.Truncated),
		slog.Int64("duration_ms", out.DurationMS),
	)

	return out, nil
}

// IsBlockedIP reports whether ip belongs to a private, loopback, link-local,
// unspecified, multicast, CGNAT, NAT64, or reserved range blocked by SSRF protection.
func IsBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()

	if ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}

	if ip.Is4() {
		return cgnatPrefix.Contains(ip) ||
			thisNetPrefix.Contains(ip) ||
			reservedV4.Contains(ip)
	}
	return nat64WellKnown.Contains(ip)
}

func (r *RestTool) safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
	}

	var addrs []netip.Addr
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		addrs = []netip.Addr{ip}
	} else {
		lookup := r.cfg.LookupIPAddr
		if lookup == nil {
			lookup = net.DefaultResolver.LookupIPAddr
		}
		ipAddrs, lookupErr := lookup(ctx, host)
		if lookupErr != nil {
			return nil, lookupErr
		}
		for _, ia := range ipAddrs {
			if ipAddr, ok := netip.AddrFromSlice(ia.IP); ok {
				addrs = append(addrs, ipAddr)
			}
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for host %q", host)
		}
	}

	if !r.cfg.AllowPrivateIPs {
		for _, ip := range addrs {
			if IsBlockedIP(ip) {
				return nil, &ssrfBlockedError{
					host: host,
					ip:   ip.Unmap().String(),
				}
			}
		}
	}

	dialer := &net.Dialer{
		Timeout:   r.cfg.Timeout,
		KeepAlive: 30 * time.Second,
	}

	var lastErr error
	for _, ip := range addrs {
		target := net.JoinHostPort(ip.Unmap().String(), port)
		conn, dialErr := dialer.DialContext(ctx, network, target)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func (r *RestTool) validateTargetURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("url must not be empty")
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("disallowed URL scheme %q: only http and https are permitted", u.Scheme)
	}

	if u.User != nil {
		return nil, errors.New("URL userinfo is not allowed")
	}

	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return nil, errors.New("URL host must not be empty")
	}

	if !isHostAllowed(hostname, effectivePort(u), r.allowlist) {
		return nil, fmt.Errorf("host %q is not in MCP_ALLOWED_HOSTS allowlist", u.Host)
	}

	return u, nil
}

func parseHostAllowlist(entries []string) []allowedHostEntry {
	out := make([]allowedHostEntry, 0, len(entries))
	for _, raw := range entries {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if host, port, err := net.SplitHostPort(entry); err == nil {
			out = append(out, allowedHostEntry{
				host: strings.ToLower(strings.Trim(host, "[]")),
				port: port,
			})
			continue
		}
		out = append(out, allowedHostEntry{
			host: strings.ToLower(strings.Trim(entry, "[]")),
		})
	}
	return out
}

func isHostAllowed(hostname, port string, allowlist []allowedHostEntry) bool {
	for _, entry := range allowlist {
		if !strings.EqualFold(hostname, entry.host) {
			continue
		}
		if entry.port == "" || entry.port == port {
			return true
		}
	}
	return false
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func validateHTTPMethod(method string) (string, error) {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		return http.MethodGet, nil
	}
	switch m {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return m, nil
	default:
		return "", fmt.Errorf("unsupported HTTP method %q: allowed methods are GET, POST, PUT, PATCH, DELETE", method)
	}
}

func validateRequestHeaders(headers map[string]string) error {
	for k := range headers {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			return errors.New("header name must not be empty")
		}
		if strings.EqualFold(trimmed, "Host") {
			return errors.New("overriding the Host header is not allowed")
		}
	}
	return nil
}

func isRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func shouldRetryError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ssrfErr *ssrfBlockedError
	if errors.As(err, &ssrfErr) {
		return false
	}
	var redirErr *redirectBlockedError
	if errors.As(err, &redirErr) {
		return false
	}
	return true
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
