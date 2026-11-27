package main

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	system    = "You are an engineering assistant at Redwood Inference, an AI inference company. Answer the question concisely and specifically."
	systemRAG = system + " Use only the company documents below and cite them as [n]. If they don't answer the question, say so instead of guessing."
)

// parallel runs fn(0..n-1) on workers goroutines and returns the first error;
// after one, the others stop taking work.
func parallel(n, workers int, fn func(i int) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
		next  int
	)
	take := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if first != nil || next >= n {
			return 0, false
		}
		next++
		return next - 1, true
	}
	for range max(1, workers) {
		wg.Go(func() {
			for i, ok := take(); ok; i, ok = take() {
				if err := fn(i); err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	return first
}

func cmdLoad(workers int) error {
	kb, err := newMCP()
	if err != nil {
		return err
	}
	state, err := loadState()
	if err != nil {
		return err
	}
	docs, err := corpus()
	if err != nil {
		return err
	}
	var todo []part
	for _, d := range docs {
		for _, p := range parts(d) {
			if _, ok := state[p.key]; !ok {
				todo = append(todo, p)
			}
		}
	}
	fmt.Printf("%d parts loaded before, %d to add (%d in all)\n", len(state), len(todo), len(state)+len(todo))

	var mu sync.Mutex
	done, unembedded, t0 := 0, 0, time.Now()
	err = parallel(len(todo), workers, func(i int) error {
		var out struct {
			ID       string `json:"id"`
			Embedded bool   `json:"embedded"`
		}
		if err := kb.call("add_document", todo[i].doc, &out); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		state[todo[i].key] = out.ID
		if !out.Embedded {
			unembedded++
		}
		done++
		if done%50 == 0 || done == len(todo) {
			fmt.Printf("  %d/%d  %.1f/s\n", done, len(todo), float64(done)/time.Since(t0).Seconds())
			return saveState(state)
		}
		return nil
	})
	if serr := saveState(state); err == nil { // what was added, also after an error
		err = serr
	}
	if err != nil {
		return err
	}
	if unembedded > 0 {
		fmt.Printf("%d parts stored without an embedding (the model was down or rate-limited): the server embeds them within minutes\n", unembedded)
	}
	fmt.Println("done")
	return nil
}

func cmdReset(workers int) error {
	kb, err := newMCP()
	if err != nil {
		return err
	}
	state, err := loadState()
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(state))
	for k := range state {
		keys = append(keys, k)
	}
	var mu sync.Mutex
	gone := 0
	err = parallel(len(keys), workers, func(i int) error {
		var out struct {
			Deleted bool `json:"deleted"`
		}
		if err := kb.call("delete_document", map[string]string{"id": state[keys[i]]}, &out); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		delete(state, keys[i]) // what's left stays in the state if one fails
		if out.Deleted {
			gone++
		}
		return nil
	})
	if len(state) == 0 {
		if rerr := os.Remove(stateFile); rerr != nil && !os.IsNotExist(rerr) && err == nil {
			err = rerr
		}
	} else if serr := saveState(state); err == nil {
		err = serr
	}
	fmt.Printf("deleted %d of %d parts\n", gone, len(keys))
	return err
}

func search(kb *mcpClient, query string, k int) ([]document, error) {
	if r := []rune(query); len(r) > 4000 {
		query = string(r[:4000])
	}
	var out struct {
		Results []document `json:"results"`
		Warning string     `json:"warning"`
	}
	err := kb.call("search", map[string]any{"query": query, "limit": k, "filter": map[string]string{"dataset": dataset}}, &out)
	if out.Warning != "" {
		fmt.Fprintln(os.Stderr, "search:", out.Warning)
	}
	return out.Results, err
}

func cmdEval(k, n int, seed uint64, workers int) error {
	kb, err := newMCP()
	if err != nil {
		return err
	}
	all, err := readJSONL[question]("questions.jsonl")
	if err != nil {
		return err
	}
	var qs []question
	for _, q := range all {
		if len(q.ExpectedDocIDs) > 0 {
			qs = append(qs, q)
		}
	}
	if n > 0 && n < len(qs) {
		r := rand.New(rand.NewPCG(seed, seed))
		r.Shuffle(len(qs), func(i, j int) { qs[i], qs[j] = qs[j], qs[i] })
		qs = qs[:n]
	}
	ranks := make([]int, len(qs)) // 1-based rank of the first expected document, 0 if none
	err = parallel(len(qs), workers, func(i int) error {
		hits, err := search(kb, qs[i].Question, k)
		if err != nil {
			return err
		}
		for r, h := range hits {
			if slices.Contains(qs[i].ExpectedDocIDs, h.docID()) {
				ranks[i] = r + 1
				break
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	type tally struct {
		typ       string
		hits, all int
	}
	byType := map[string]*tally{}
	hits, rr := 0, 0.0
	for i, q := range qs {
		t := byType[q.Type]
		if t == nil {
			t = &tally{typ: q.Type}
			byType[q.Type] = t
		}
		t.all++
		if ranks[i] > 0 {
			hits, rr, t.hits = hits+1, rr+1/float64(ranks[i]), t.hits+1
		}
	}
	fmt.Printf("%d questions: a source in the top %d for %d (%.0f%%), MRR %.2f\n",
		len(qs), k, hits, 100*float64(hits)/float64(len(qs)), rr/float64(len(qs)))
	ts := make([]*tally, 0, len(byType))
	for _, t := range byType {
		ts = append(ts, t)
	}
	slices.SortFunc(ts, func(a, b *tally) int { return cmp.Or(b.all-a.all, strings.Compare(a.typ, b.typ)) })
	for _, t := range ts {
		fmt.Printf("  %-26s %3d/%-3d %3.0f%%\n", t.typ, t.hits, t.all, 100*float64(t.hits)/float64(t.all))
	}
	return nil
}

func cmdList(typ string) error {
	qs, err := readJSONL[question]("questions.jsonl")
	if err != nil {
		return err
	}
	for _, q := range qs {
		if typ == "" || q.Type == typ {
			fmt.Printf("%s  %-24s  %s\n", q.ID, q.Type, q.Question)
		}
	}
	return nil
}

func cmdAsk(arg, model string, k int) error {
	qs, err := readJSONL[question]("questions.jsonl")
	if err != nil {
		return err
	}
	q := question{Question: arg}
	if i := slices.IndexFunc(qs, func(q question) bool { return q.ID == arg }); i >= 0 {
		q = qs[i]
	}
	gw, err := newGateway()
	if err != nil {
		return err
	}
	kb, err := newMCP()
	if err != nil {
		return err
	}
	fmt.Printf("\nQUESTION\n%s\n\n", wrap(q.Question))

	fmt.Printf("WITHOUT BASIS: %s alone\n", model)
	alone, err := gw.chat(model, system, q.Question)
	if err != nil {
		return err
	}
	fmt.Printf("%s\n\n", wrap(alone))

	hits, err := search(kb, q.Question, k)
	if err != nil {
		return err
	}
	var context strings.Builder
	for i, h := range hits {
		if h.Truncated { // hits carry the first 1500 characters; fetch has the part
			var full document
			if err := kb.call("fetch", map[string]string{"id": h.ID}, &full); err != nil {
				return err
			}
			hits[i] = full
		}
		fmt.Fprintf(&context, "[%d] %s\n%s\n\n", i+1, hits[i].Title, hits[i].Content)
	}
	fmt.Printf("WITH BASIS: %s + company-kb (top %d)\n", model, k)
	answer, err := gw.chat(model, systemRAG, fmt.Sprintf("Company documents:\n\n%sQuestion: %s", context.String(), q.Question))
	if err != nil {
		return err
	}
	fmt.Println(wrap(answer))
	for i, h := range hits {
		mark := ""
		if slices.Contains(q.ExpectedDocIDs, h.docID()) {
			mark = "  <- the answer's source"
		}
		fmt.Printf("  [%d] %s  (%s)%s\n", i+1, h.Title, h.Source, mark)
	}
	if q.GoldAnswer != "" {
		fmt.Printf("\nGOLD ANSWER (%s, %s)\n%s\n", q.ID, q.Type, wrap(q.GoldAnswer))
	}
	fmt.Println()
	return nil
}

// wrap fills each line of text to 100 columns, indented by two spaces.
func wrap(text string) string {
	const width, indent = 100, "  "
	var out []string
	for _, line := range strings.Split(text, "\n") {
		words := strings.Fields(line)
		if len(words) == 0 {
			out = append(out, "")
			continue
		}
		cur := indent + words[0]
		for _, w := range words[1:] {
			if len([]rune(cur))+1+len([]rune(w)) > width {
				out = append(out, cur)
				cur = indent + w
			} else {
				cur += " " + w
			}
		}
		out = append(out, cur)
	}
	return strings.Join(out, "\n")
}
