// Package mcpclient is incident-copilot's own MCP client (ADR 0003 D7): the
// only way the Control plane reaches an MCP server. It redacts and bounds
// everything a server says, at the edge that fetches it (ADR 0003 D8).
package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/redact"
)

const (
	// MaxAnswer is the largest tool result passed on, in bytes. It goes back to
	// the model on every later step of the investigation.
	MaxAnswer = 32 << 10

	maxText  = 4 << 10 // instructions, a description, or an error
	maxTools = 500     // read from one server
	maxBody  = 8 << 20 // read from one HTTP response, before redaction and MaxAnswer
)

// Client talks to one MCP server over streamable HTTP. Each List and Call is
// its own short session, so a server restart needs no recovery.
type Client struct {
	url   string
	token string
	http  *http.Client
}

// New returns a client for the server at url. token is sent as a bearer
// token when set, and headers with every request.
func New(url, token string, headers map[string]string) *Client {
	return &Client{url: url, token: token, http: &http.Client{
		Transport: transport{token: token, headers: headers},
		// A redirect would carry the token to an address nobody configured.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// transport adds the credential and headers to each request and bounds each
// response.
type transport struct {
	token   string
	headers map[string]string
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	if t.token != "" {
		r.Header.Set("Authorization", "Bearer "+t.token)
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxBody)
	return resp, nil
}

func (c *Client) connect(ctx context.Context) (*mcp.ClientSession, error) {
	// No capabilities: a server cannot ask us to run its LLM prompts, to ask a
	// human, or to list files.
	client := mcp.NewClient(&mcp.Implementation{Name: "incident-copilot", Version: "1"}, &mcp.ClientOptions{
		Capabilities:   &mcp.ClientCapabilities{},
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	return client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: c.url, HTTPClient: c.http, DisableStandaloneSSE: true}, nil)
}

// List returns the server's instructions and tools, redacted.
func (c *Client) List(ctx context.Context) (evidence.Listing, error) {
	s, err := c.connect(ctx)
	if err != nil {
		return evidence.Listing{}, c.err("connect", err)
	}
	defer func() { _ = s.Close() }()
	var out evidence.Listing
	if init := s.InitializeResult(); init != nil {
		out.Instructions = c.text(init.Instructions)
	}
	for t, err := range s.Tools(ctx, nil) {
		if err != nil {
			return evidence.Listing{}, c.err("list tools", err)
		}
		if len(out.Tools) == maxTools {
			break
		}
		schema, err := json.Marshal(t.InputSchema)
		if err != nil {
			return evidence.Listing{}, c.err("list tools", err)
		}
		out.Tools = append(out.Tools, evidence.ServerTool{
			Name: t.Name, Description: c.text(t.Description), Schema: c.json(string(schema)),
			ReadOnly: t.Annotations != nil && t.Annotations.ReadOnlyHint,
		})
	}
	return out, nil
}

// Call runs one tool. The answer holds the result's content, redacted and at
// most MaxAnswer bytes, or the tool's own error.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage) (evidence.Answer, error) {
	s, err := c.connect(ctx)
	if err != nil {
		return evidence.Answer{}, c.err("connect", err)
	}
	defer func() { _ = s.Close() }()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return evidence.Answer{}, c.err("call "+tool, err)
	}
	if res.NeedsInput() {
		return evidence.Answer{Error: "the server asked for more input, which incident-copilot never gives"}, nil
	}
	parts := c.content(res)
	if res.IsError {
		var texts []string
		for _, p := range parts {
			texts = append(texts, plain(p))
		}
		return evidence.Answer{Error: "the tool failed: " + cut(strings.Join(texts, "\n"), maxText)}, nil
	}
	return evidence.Answer{Data: bounded(parts)}, nil
}

// content is each part of a result as redacted JSON. A part whose text is
// JSON is decoded, so nothing in it is hidden from the redactor by encoding.
func (c *Client) content(res *mcp.CallToolResult) []json.RawMessage {
	var out []json.RawMessage
	for _, p := range res.Content {
		switch p := p.(type) {
		case *mcp.TextContent:
			out = append(out, c.json(p.Text))
		case *mcp.EmbeddedResource:
			if p.Resource == nil {
				continue
			}
			body := c.json(p.Resource.Text)
			if p.Resource.Blob != nil {
				body = json.RawMessage(`"(binary content left out)"`)
			}
			b, _ := json.Marshal(map[string]any{"uri": c.redact(p.Resource.URI), "content": body}) // valid JSON inside
			out = append(out, b)
		case *mcp.ResourceLink:
			b, _ := json.Marshal(map[string]string{"uri": c.redact(p.URI), "name": c.redact(p.Name)})
			out = append(out, b)
		default:
			out = append(out, json.RawMessage(`"(content that is not text left out)"`))
		}
	}
	if len(out) == 0 && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			out = append(out, c.json(string(b)))
		}
	}
	return out
}

// bounded is parts as one JSON object of at most MaxAnswer bytes. Parts over
// that become text cut at the end, with a marker.
func bounded(parts []json.RawMessage) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"content": parts}) // each part is valid JSON
	if len(b) <= MaxAnswer {
		return b
	}
	texts := make([]string, len(parts))
	for i, p := range parts {
		texts[i] = plain(p)
	}
	all := strings.Join(texts, "\n")
	for n := MaxAnswer; ; n = n * 3 / 4 { // escaping can make the JSON longer than its text
		b, _ = json.Marshal(map[string]string{
			"truncated": fmt.Sprintf("only the first %d of %d bytes are shown: narrow your query, for example with a smaller page, one file, or fewer lines", min(n, len(all)), len(all)),
			"text":      cut(all, n),
		})
		if len(b) <= MaxAnswer {
			return b
		}
	}
}

// plain is a part as text: a JSON string's own text, or else the JSON.
func plain(p json.RawMessage) string {
	var s string
	if json.Unmarshal(p, &s) == nil {
		return s
	}
	return string(p)
}

// cut is s at no more than n bytes, never splitting a character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// redact is s without secrets, our own credential included whatever its shape.
func (c *Client) redact(s string) string {
	if c.token != "" {
		s = strings.ReplaceAll(s, c.token, redact.Marker)
	}
	return redact.String(s)
}

func (c *Client) text(s string) string { return cut(c.redact(s), maxText) }

// json is s redacted as JSON when it is a JSON object or array, or else as a
// JSON string.
func (c *Client) json(s string) json.RawMessage {
	if t := strings.TrimSpace(s); json.Valid([]byte(t)) && (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) {
		if c.token != "" {
			t = strings.ReplaceAll(t, c.token, redact.Marker)
		}
		return redact.JSON(json.RawMessage(t))
	}
	b, _ := json.Marshal(c.redact(s)) // a string always marshals
	return b
}

// err is what the server or the transport reported, as text only: a wrapped
// error would still hold the secrets.
func (c *Client) err(doing string, err error) error {
	return errors.New(doing + ": " + c.text(err.Error()))
}
