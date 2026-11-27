package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// post sends body as JSON and returns the response's Content-Type and body,
// retrying 429s, 5xx and connection errors with backoff.
func post(c *http.Client, url string, body any, headers map[string]string) (string, []byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return "", nil, err
	}
	const tries = 5
	for attempt := range tries {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
		if err != nil {
			return "", nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if err == nil {
			b, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case rerr != nil:
				err = rerr
			case resp.StatusCode < 300:
				return resp.Header.Get("Content-Type"), b, nil
			case resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500:
				return "", nil, fmt.Errorf("%s: HTTP %d: %s", url, resp.StatusCode, truncate(string(b), 500))
			default:
				err = fmt.Errorf("%s: HTTP %d: %s", url, resp.StatusCode, truncate(string(b), 500))
			}
		} else if !retryable(err) {
			return "", nil, err
		}
		if attempt == tries-1 {
			return "", nil, err
		}
		time.Sleep(backoff(attempt))
	}
	panic("unreachable")
}

func retryable(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) || strings.Contains(err.Error(), "connection reset") || strings.Contains(err.Error(), "EOF")
}

func backoff(attempt int) time.Duration {
	d := time.Duration(1<<attempt)*time.Second + time.Duration(rand.IntN(1000))*time.Millisecond
	return min(d, 30*time.Second)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// mcpClient calls one MCP server's tools as one client: JSON-RPC over
// streamable HTTP, stateless (basis-mcp answers without a session), so no
// initialize first.
type mcpClient struct {
	url, key string
	http     *http.Client
	ids      atomic.Int64
}

func newMCP() (*mcpClient, error) {
	key, err := mustEnv("COMPANY_KB_KEY")
	if err != nil {
		return nil, err
	}
	return &mcpClient{url: envOr("COMPANY_KB_URL", "http://localhost:8766/mcp"), key: key,
		http: &http.Client{Timeout: 5 * time.Minute}}, nil
}

// call calls tool with args and decodes its structured result into out.
func (m *mcpClient) call(tool string, args, out any) error {
	ctype, body, err := post(m.http, m.url, map[string]any{
		"jsonrpc": "2.0", "id": m.ids.Add(1), "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	}, map[string]string{
		"Authorization":        "Bearer " + m.key,
		"Accept":               "application/json, text/event-stream",
		"MCP-Protocol-Version": "2025-06-18",
	})
	if err != nil {
		return err
	}
	if strings.Contains(ctype, "text/event-stream") { // in case the server streams after all
		raw := string(body)
		body = nil
		for _, l := range strings.Split(raw, "\n") {
			if d, ok := strings.CutPrefix(l, "data:"); ok {
				body = []byte(d)
				break
			}
		}
	}
	var msg struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Result *struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return fmt.Errorf("%s: %w: %s", tool, err, truncate(string(body), 300))
	}
	if msg.Error != nil {
		return fmt.Errorf("%s: %s", tool, msg.Error.Message)
	}
	if msg.Result == nil {
		return fmt.Errorf("%s: no result", tool)
	}
	var text []string
	for _, c := range msg.Result.Content {
		text = append(text, c.Text)
	}
	if msg.Result.IsError {
		return fmt.Errorf("%s: %s", tool, strings.Join(text, " "))
	}
	raw := []byte(msg.Result.StructuredContent)
	if len(raw) == 0 {
		if len(text) == 0 {
			return fmt.Errorf("%s: an empty result", tool)
		}
		raw = []byte(text[0])
	}
	return json.Unmarshal(raw, out)
}

// gateway is ModelGateway llm's OpenAI-compatible API: BASIS_GATEWAY_URL, or
// the baseURL in opencode.json, so there's one place to change it.
type gateway struct {
	base, key string
	http      *http.Client
}

func newGateway() (*gateway, error) {
	key, err := mustEnv("BASIS_API_KEY")
	if err != nil {
		return nil, err
	}
	base := os.Getenv("BASIS_GATEWAY_URL")
	if base == "" {
		b, err := os.ReadFile(opencodeConfig)
		if err != nil {
			return nil, fmt.Errorf("the gateway's URL: set BASIS_GATEWAY_URL or run in deps/demo/rag: %w", err)
		}
		var oc struct {
			Provider struct {
				Basis struct {
					Options struct {
						BaseURL string `json:"baseURL"`
					} `json:"options"`
				} `json:"basis"`
			} `json:"provider"`
		}
		if err := json.Unmarshal(b, &oc); err != nil {
			return nil, fmt.Errorf("%s: %w", opencodeConfig, err)
		}
		base = oc.Provider.Basis.Options.BaseURL
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if ca := os.Getenv("NODE_EXTRA_CA_CERTS"); ca != "" { // the platform's CA, as for OpenCode
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no certificates", ca)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	return &gateway{base: strings.TrimRight(base, "/"), key: key,
		http: &http.Client{Timeout: 5 * time.Minute, Transport: tr}}, nil
}

func (g *gateway) chat(model, system, user string) (string, error) {
	_, body, err := post(g.http, g.base+"/chat/completions", map[string]any{
		"model": model, "temperature": 0, "max_tokens": 1024,
		"messages": []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
	}, map[string]string{"Authorization": "Bearer " + g.key})
	if err != nil {
		return "", err
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if len(r.Choices) == 0 {
		return "", fmt.Errorf("no choices: %s", truncate(string(body), 300))
	}
	return strings.TrimSpace(r.Choices[0].Message.Content), nil
}

func mustEnv(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("%s is not set (README.md, Setup)", name)
	}
	return v, nil
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
