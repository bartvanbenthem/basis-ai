package main

// prepare builds the demo's company corpus from EnterpriseRAG-Bench
// (https://huggingface.co/datasets/onyx-dot-app/EnterpriseRAG-Bench, MIT): the
// internal knowledge of "Redwood Inference", an AI inference company that
// doesn't exist. About 512k synthetic documents from Confluence, GitHub, Jira,
// Linear, Slack, Gmail, ... and 500 questions with gold answers. No foundation
// model has seen it, so a correct answer can only come from retrieval.
//
// It takes the engineering part (Confluence, GitHub, Jira, Linear): every
// question answered only by those sources, the documents those answers come
// from, some unanswerable questions (info_not_found), and a seeded sample of
// other engineering documents as distractors, so search has to find the
// right ones.
//
// The documents file is 1.4 GB, so it is read over HTTP range requests: the
// small columns of every row to choose, then the text columns once.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/parquet-go/parquet-go"
)

const hfData = "https://huggingface.co/datasets/onyx-dot-app/EnterpriseRAG-Bench/resolve/main/data"

var engineering = []string{"confluence", "github", "jira", "linear"}

type questionRow struct {
	ID             string   `parquet:"question_id"`
	Type           string   `parquet:"question_type"`
	Sources        []string `parquet:"source_types,list"`
	Question       string   `parquet:"question"`
	GoldAnswer     string   `parquet:"gold_answer"`
	ExpectedDocIDs []string `parquet:"expected_doc_ids,list"`
}

type docKey struct {
	DocID      string `parquet:"doc_id"`
	SourceType string `parquet:"source_type"`
}

type docRow struct {
	DocID      string `parquet:"doc_id"`
	SourceType string `parquet:"source_type"`
	Title      string `parquet:"title"`
	Content    string `parquet:"content"`
}

// order is a stable pseudo-random order for seed: which distractors and
// unanswerable questions.
func order(seed int) func(a, b string) int {
	h := func(s string) string {
		sum := sha256.Sum256([]byte(s + "/" + strconv.Itoa(seed)))
		return string(sum[:])
	}
	return func(a, b string) int { return cmp.Or(cmp.Compare(h(a), h(b)), cmp.Compare(a, b)) }
}

func cmdPrepare(ctx context.Context, distractors, unanswerable, seed int) error {
	t0 := time.Now()
	qs, err := readQuestions(ctx)
	if err != nil {
		return err
	}

	// Questions answered by engineering sources only, plus a few the corpus
	// can't answer (the agent should say so, not invent it).
	var picked, notFound []questionRow
	for _, q := range qs {
		switch {
		case len(q.Sources) > 0 && !slices.ContainsFunc(q.Sources, func(s string) bool { return !slices.Contains(engineering, s) }):
			picked = append(picked, q)
		case q.Type == "info_not_found":
			notFound = append(notFound, q)
		}
	}
	byOrder := order(seed)
	slices.SortFunc(notFound, func(a, b questionRow) int { return byOrder(a.ID, b.ID) })
	picked = append(picked, notFound[:min(unanswerable, len(notFound))]...)
	slices.SortFunc(picked, func(a, b questionRow) int { return cmp.Compare(a.ID, b.ID) })
	gold := map[string]bool{}
	for _, q := range picked {
		for _, id := range q.ExpectedDocIDs {
			gold[id] = true
		}
	}

	f, err := openRemote(ctx, hfData+"/documents/test.parquet")
	if err != nil {
		return err
	}
	pf, err := parquet.OpenFile(f, f.Size())
	if err != nil {
		return fmt.Errorf("documents: %w", err)
	}
	fmt.Printf("documents: %d rows, %.1f GB; choosing ...\n", pf.NumRows(), float64(f.Size())/1e9)

	// Pass 1: doc_id and source_type of every row. The distractors: a seeded
	// sample of the other engineering documents.
	keys, err := readAll[docKey](ctx, pf)
	if err != nil {
		return err
	}
	var others []string
	seen := map[string]bool{}
	for _, k := range keys {
		if !gold[k.DocID] && !seen[k.DocID] && slices.Contains(engineering, k.SourceType) {
			seen[k.DocID] = true
			others = append(others, k.DocID)
		}
	}
	slices.SortFunc(others, byOrder)
	pick := maps.Clone(gold)
	for _, id := range others[:min(distractors, len(others))] {
		pick[id] = true
	}
	fmt.Printf("  %d documents chosen, %.0f MB read; reading their text ...\n", len(pick), float64(f.fetched.Load())/1e6)

	// Pass 2: the text, in one sequential read of the columns (the chosen rows
	// are spread over nearly every page, so seeking would read more), keeping
	// every row of a chosen doc_id: some doc_ids have several documents.
	var docs []docRow
	r := parquet.NewGenericReader[docRow](pf)
	defer r.Close()
	buf := make([]docRow, 1024)
	for read, next := 0, int64(100_000); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.Read(buf)
		for _, d := range buf[:n] {
			if pick[d.DocID] {
				docs = append(docs, d)
			}
		}
		if read += n; int64(read) >= next {
			fmt.Printf("  %d/%d rows, %.0f MB read\n", read, pf.NumRows(), float64(f.fetched.Load())/1e6)
			next += 100_000
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("documents: %w", err)
		}
	}
	slices.SortStableFunc(docs, func(a, b docRow) int { return cmp.Compare(a.DocID, b.DocID) })

	found := map[string]bool{}
	for _, d := range docs {
		found[d.DocID] = true
	}
	for id := range gold {
		if !found[id] {
			return fmt.Errorf("expected document %s is not in the documents file", id)
		}
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	chars := 0
	if err := writeJSONL("corpus.jsonl", docs, func(d docRow) any {
		chars += len([]rune(d.Content))
		return doc{DocID: d.DocID, SourceType: d.SourceType, Title: d.Title, Content: d.Content}
	}); err != nil {
		return err
	}
	if err := writeJSONL("questions.jsonl", picked, func(q questionRow) any {
		return question{ID: q.ID, Type: q.Type, Sources: q.Sources, Question: q.Question,
			GoldAnswer: q.GoldAnswer, ExpectedDocIDs: q.ExpectedDocIDs}
	}); err != nil {
		return err
	}

	fmt.Printf("%s: %d documents (%d that answer a question, %d distractors, %.1fM characters), %d questions; %.0f MB downloaded in %s\n",
		dataDir, len(docs), len(gold), len(docs)-len(gold), float64(chars)/1e6, len(picked),
		float64(f.fetched.Load())/1e6, time.Since(t0).Round(time.Second))
	types := map[string]int{}
	for _, q := range picked {
		types[q.Type]++
	}
	names := make([]string, 0, len(types))
	for t := range types {
		names = append(names, t)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(types[b]-types[a], cmp.Compare(a, b)) })
	for _, t := range names {
		fmt.Printf("  %-26s %d\n", t, types[t])
	}
	return nil
}

func readQuestions(ctx context.Context) ([]questionRow, error) {
	f, err := openRemote(ctx, hfData+"/questions/test.parquet")
	if err != nil {
		return nil, err
	}
	b := make([]byte, f.Size()) // 400 KB
	if _, err := f.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	pf, err := parquet.OpenFile(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("questions: %w", err)
	}
	return readAll[questionRow](ctx, pf)
}

// readAll reads every row of f, only T's columns.
func readAll[T any](ctx context.Context, f *parquet.File) ([]T, error) {
	r := parquet.NewGenericReader[T](f)
	defer r.Close()
	out := make([]T, 0, r.NumRows())
	buf := make([]T, 4096)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func writeJSONL[T any](name string, rows []T, line func(T) any) error {
	path := filepath.Join(dataDir, name)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	for _, r := range rows {
		if err := enc.Encode(line(r)); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
