package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	dataDir        = "data"
	stateFile      = "data/loaded.json"
	opencodeConfig = "../opencode/opencode.json"
	chunkSize      = 4000 // characters per document part; search hits show the first 1500
	dataset        = "enterpriserag-bench"
)

// doc is a line of data/corpus.jsonl.
type doc struct {
	DocID      string `json:"doc_id"`
	SourceType string `json:"source_type"`
	Title      string `json:"title"`
	Content    string `json:"content"`
	key        string // doc_id, made unique (see corpus)
}

// question is a line of data/questions.jsonl.
type question struct {
	ID             string   `json:"id"`
	Type           string   `json:"type"`
	Sources        []string `json:"sources"`
	Question       string   `json:"question"`
	GoldAnswer     string   `json:"gold_answer"`
	ExpectedDocIDs []string `json:"expected_doc_ids"`
}

// document is a document as the MCP server's tools take and return it.
type document struct {
	ID        string         `json:"id,omitempty"`
	Title     string         `json:"title,omitempty"`
	Source    string         `json:"source,omitempty"`
	Content   string         `json:"content"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	Score     float64        `json:"score,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

func (d document) docID() string {
	s, _ := d.Metadata["doc_id"].(string)
	return s
}

func readJSONL[T any](name string) ([]T, error) {
	path := filepath.Join(dataDir, name)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no %s: run kb prepare first, in deps/demo/rag", path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for n := 1; sc.Scan(); n++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

// corpus is the documents, each with a key of its own: the dataset has a few
// different documents under one doc_id.
func corpus() ([]doc, error) {
	docs, err := readJSONL[doc]("corpus.jsonl")
	if err != nil {
		return nil, err
	}
	seen := map[string]int{}
	for i := range docs {
		seen[docs[i].DocID]++
		docs[i].key = docs[i].DocID
		if n := seen[docs[i].DocID]; n > 1 {
			docs[i].key = fmt.Sprintf("%s~%d", docs[i].DocID, n)
		}
	}
	return docs, nil
}

// chunks splits text into parts of at most size characters, on paragraph
// boundaries where it can, else anywhere. Characters are code points, so the
// parts (and their keys in data/loaded.json) are those the Python version made.
func chunks(text string, size int) []string {
	var out []string
	cur := ""
	for _, para := range strings.Split(text, "\n\n") {
		pieces := []string{para}
		if r := []rune(para); len(r) > size {
			pieces = nil
			for i := 0; i < len(r); i += size {
				pieces = append(pieces, string(r[i:min(i+size, len(r))]))
			}
		}
		for _, p := range pieces {
			if cur != "" && utf8.RuneCountInString(cur)+2+utf8.RuneCountInString(p) > size {
				out = append(out, cur)
				cur = p
			} else if cur != "" {
				cur += "\n\n" + p
			} else {
				cur = p
			}
		}
	}
	if strings.TrimSpace(cur) != "" {
		out = append(out, cur)
	}
	return out
}

type part struct {
	key string
	doc document
}

// parts is d as the documents add_document gets, keyed <key>#<n>.
func parts(d doc) []part {
	ps := chunks(d.Content, chunkSize)
	out := make([]part, len(ps))
	for i, p := range ps {
		title := d.Title
		if len(ps) > 1 {
			title = fmt.Sprintf("%s (part %d/%d)", d.Title, i+1, len(ps))
		}
		out[i] = part{key: fmt.Sprintf("%s#%d", d.key, i+1), doc: document{
			Title: title, Content: p, Source: fmt.Sprintf("redwood://%s/%s", d.SourceType, d.DocID),
			Metadata: map[string]any{"dataset": dataset, "doc_id": d.DocID, "source_type": d.SourceType,
				"part": i + 1, "parts": len(ps)},
		}}
	}
	return out
}

// The state is what load added: part key -> the server's document id.
func loadState() (map[string]string, error) {
	b, err := os.ReadFile(stateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	s := map[string]string{}
	return s, json.Unmarshal(b, &s)
}

func saveState(s map[string]string) error {
	b, err := json.MarshalIndent(s, "", "")
	if err != nil {
		return err
	}
	tmp := stateFile + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, stateFile)
}
