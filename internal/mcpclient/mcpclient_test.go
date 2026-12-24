package mcpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const token = "opaque-credential-no-pattern-knows"

// serve runs a real MCP server on loopback with one tool, get, that answers
// with res, and checks each request's credential and headers.
func serve(t *testing.T, res *mcp.CallToolResult) *Client {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	s.AddTool(&mcp.Tool{Name: "get", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) { return res, nil })
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-MCP-Readonly") != "true" {
			t.Errorf("%s without the credential or the read-only flag: %v", r.Method, r.Header)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, token, map[string]string{"X-MCP-Readonly": "true"})
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func TestAnOversizedAnswerIsCutWithAMarker(t *testing.T) {
	long := strings.Repeat(`<é"line">`+"\n", 20_000)
	a, err := serve(t, text(long)).Call(t.Context(), "get", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Truncated, Text string }
	if err := json.Unmarshal(a.Data, &got); err != nil {
		t.Fatal(err)
	}
	if len(a.Data) > MaxAnswer || !strings.Contains(got.Truncated, "narrow your query") || got.Text == "" || !strings.HasPrefix(long, got.Text) {
		t.Errorf("%d bytes, marker %q; want at most %d and the start of the answer", len(a.Data), got.Truncated, MaxAnswer)
	}
}

func TestEveryKindOfContentIsRedacted(t *testing.T) {
	const signed = "https://x.blob.core.windows.net/l.txt?se=2026&sig=SIGNATURE"
	a, err := serve(t, &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: "echo " + token},
		&mcp.TextContent{Text: `{"url":"https://x.blob.core.windows.net/l.txt?se=2026\u0026sig=SIGNATURE"}`},
		&mcp.TextContent{Text: `failed: {"url":"https://x.blob.core.windows.net/l.txt?se=2026\u0026sig=SIGNATURE"}`},
		&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: signed, Text: "password=SIGNATURE"}},
		&mcp.ResourceLink{URI: signed, Name: "log"},
		&mcp.ImageContent{Data: []byte("SIGNATURE"), MIMEType: "image/png"},
	}}).Call(t.Context(), "get", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(a.Data); strings.Contains(s, "SIGNATURE") || strings.Contains(s, token) || strings.Count(s, "[REDACTED]") != 6 {
		t.Errorf("answer = %s, want 6 redactions and no secret", s)
	}
}

func TestAToolErrorIsAnAnswerAndItsTextIsRedacted(t *testing.T) {
	res := text("401 for " + token)
	res.IsError = true
	a, err := serve(t, res).Call(t.Context(), "get", json.RawMessage(`{}`))
	if err != nil || a.Error != "the tool failed: 401 for [REDACTED]" {
		t.Errorf("answer %+v, error %v", a, err)
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the redirect was followed") }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	if _, err := New(srv.URL, token, nil).List(t.Context()); err == nil {
		t.Error("List through a redirect succeeded, want an error")
	}
}
