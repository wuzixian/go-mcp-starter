package tools

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestCheckRedirectBlocksHTTPSDowngrade(t *testing.T) {
	r := NewRestTool(RestConfig{
		AllowedHosts: []string{"api.example.com"},
	})
	defer r.Close()

	httpsReq, err := http.NewRequest(http.MethodGet, "https://api.example.com/start", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	httpReq, err := http.NewRequest(http.MethodGet, "http://api.example.com/downgraded", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	err = r.client.CheckRedirect(httpReq, []*http.Request{httpsReq})
	if err == nil || !strings.Contains(err.Error(), "HTTPS to HTTP scheme downgrade") {
		t.Fatalf("expected HTTPS->HTTP downgrade error, got: %v", err)
	}
}

func TestRedactURLErrorStripsQueryAndUserinfo(t *testing.T) {
	u, _ := url.Parse("https://user:pass@api.example.com/v1?api_key=secret123#frag")
	err := &url.Error{Op: "Get", URL: u.String(), Err: http.ErrHandlerTimeout}

	redacted := redactURLError(err)
	for _, leaked := range []string{"secret123", "pass", "frag"} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("redactURLError leaked %q: %s", leaked, redacted)
		}
	}
	if !strings.Contains(redacted, "https://api.example.com/v1") {
		t.Fatalf("expected base URL preserved in redacted error, got: %s", redacted)
	}
}
