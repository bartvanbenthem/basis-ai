package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestChunks(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		size int
		want []string
	}{
		{"short", "a\n\nb", 10, []string{"a\n\nb"}},
		{"paragraphs that just fit", "aaaa\n\nbbbb", 10, []string{"aaaa\n\nbbbb"}},
		{"one over", "aaaa\n\nbbbbb", 10, []string{"aaaa", "bbbbb"}},
		{"a long paragraph is cut", "abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"code points, not bytes", "ééé\n\nééé", 8, []string{"ééé\n\nééé"}},
		{"empty", "", 10, nil},
		{"only blank paragraphs", "\n\n\n\n", 10, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := chunks(tc.text, tc.size)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("chunks(%q, %d) = %q, want %q", tc.text, tc.size, got, tc.want)
			}
			for _, c := range got {
				if n := utf8.RuneCountInString(c); n > tc.size {
					t.Errorf("a chunk of %d characters, over %d", n, tc.size)
				}
			}
		})
	}
}

func TestParts(t *testing.T) {
	d := doc{DocID: "dsid_1", SourceType: "jira", Title: "T", Content: strings.Repeat("x", chunkSize) + "\n\nend", key: "dsid_1~2"}
	ps := parts(d)
	if len(ps) != 2 {
		t.Fatalf("%d parts, want 2", len(ps))
	}
	if ps[1].key != "dsid_1~2#2" || ps[1].doc.Title != "T (part 2/2)" || ps[1].doc.Source != "redwood://jira/dsid_1" {
		t.Errorf("part 2: %+v", ps[1])
	}
	if ps[0].doc.docID() != "dsid_1" || ps[0].doc.Metadata["dataset"] != dataset {
		t.Errorf("metadata: %v", ps[0].doc.Metadata)
	}
}

// fakeMCP answers tools/call with reply, after fail 429s.
func fakeMCP(t *testing.T, fail int, reply func(tool string, args map[string]any) (ctype, body string)) *mcpClient {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if calls.Add(1) <= int64(fail) {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "tools/call" {
			t.Errorf("request: %v, method %q", err, req.Method)
		}
		ctype, body := reply(req.Params.Name, req.Params.Arguments)
		w.Header().Set("Content-Type", ctype)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return &mcpClient{url: srv.URL, key: "k", http: srv.Client()}
}

func TestMCPCall(t *testing.T) {
	const ok = `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"id":"7","embedded":true}}}`
	for _, tc := range []struct {
		name, ctype, body string
		fail              int
		wantID, wantErr   string
	}{
		{name: "structured", ctype: "application/json", body: ok, wantID: "7"},
		{name: "text only", ctype: "application/json",
			body: `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"id\":\"8\"}"}]}}`, wantID: "8"},
		{name: "event stream", ctype: "text/event-stream", body: "event: message\ndata: " + ok + "\n\n", wantID: "7"},
		{name: "retries 429s", ctype: "application/json", body: ok, fail: 1, wantID: "7"},
		{name: "tool error", ctype: "application/json",
			body: `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"unknown tool"}]}}`, wantErr: "unknown tool"},
		{name: "JSON-RPC error", ctype: "application/json",
			body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad params"}}`, wantErr: "bad params"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kb := fakeMCP(t, tc.fail, func(tool string, args map[string]any) (string, string) {
				if tool != "add_document" || args["content"] != "c" {
					t.Errorf("called %s with %v", tool, args)
				}
				return tc.ctype, tc.body
			})
			var out struct {
				ID string `json:"id"`
			}
			err := kb.call("add_document", document{Content: "c"}, &out)
			switch {
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			case tc.wantErr == "" && err != nil:
				t.Errorf("err = %v", err)
			case out.ID != tc.wantID:
				t.Errorf("id = %q, want %q", out.ID, tc.wantID)
			}
		})
	}
}

func TestMCPCallNoRetryOn4xx(t *testing.T) {
	kb := fakeMCP(t, 0, nil)
	kb.key = "wrong"
	if err := kb.call("search", map[string]any{}, &struct{}{}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("err = %v, want a 401", err)
	}
}

func TestParallel(t *testing.T) {
	var sum atomic.Int64
	if err := parallel(100, 8, func(i int) error { sum.Add(int64(i)); return nil }); err != nil || sum.Load() != 4950 {
		t.Errorf("sum %d, err %v", sum.Load(), err)
	}
	boom := errors.New("boom")
	var ran atomic.Int64
	err := parallel(1000, 1, func(i int) error {
		ran.Add(1)
		if i == 3 {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) || ran.Load() != 4 {
		t.Errorf("err %v after %d calls, want boom after 4", err, ran.Load())
	}
}

func TestWrap(t *testing.T) {
	got := wrap(strings.Repeat("word ", 30) + "\n\nnext")
	for _, l := range strings.Split(got, "\n") {
		if len(l) > 100 || (l != "" && !strings.HasPrefix(l, "  ")) {
			t.Errorf("line %q", l)
		}
	}
	if !strings.HasSuffix(got, "\n\n  next") {
		t.Errorf("paragraphs lost: %q", got)
	}
}
