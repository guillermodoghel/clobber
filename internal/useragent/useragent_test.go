package useragent

import (
	"net/http"
	"strings"
	"testing"
)

func TestSetStampsOurName(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://example.com/hook", nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	Set(req)
	if got := req.Header.Get("User-Agent"); got != UserAgent {
		t.Fatalf("User-Agent: got %q, want %q", got, UserAgent)
	}
}

// The default is what this package exists to replace, so a value that drifts
// back toward it, or that stops naming a version, is a failure and not a style
// question.
func TestTheValueNamesUsAndAVersion(t *testing.T) {
	if strings.HasPrefix(UserAgent, "Go-http-client") {
		t.Fatalf("the agent is Go's default again: %q", UserAgent)
	}
	name, version, ok := strings.Cut(UserAgent, "/")
	if !ok || name != "Clobber-http-client" || version == "" {
		t.Fatalf("the agent must be Clobber-http-client/<version>, got %q", UserAgent)
	}
}
