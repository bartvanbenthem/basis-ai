// Command kb is the company knowledge base of the RAG demo: build it, load
// it, measure it, ask it. Run it in deps/demo/rag (go run . <command>).
//
//	kb prepare [-distractors 600]     data/corpus.jsonl, data/questions.jsonl from Hugging Face
//	kb load    [-workers 4]           the corpus into MCPServer company-kb (key: loader)
//	kb reset                          delete what load added
//	kb eval    [-k 8] [-n 0]          retrieval: is a question's source among the top k hits?
//	kb list    [-type basic]          the questions, with their ids
//	kb ask     qst_0042 | "text"      the model alone, the model with the knowledge base, the gold answer
//
// Environment:
//
//	COMPANY_KB_URL        the MCP endpoint (http://localhost:8766/mcp, the port-forward)
//	COMPANY_KB_KEY        a client key of company-kb: loader for load and reset, opencode for the rest
//	BASIS_API_KEY         a client key of ModelGateway llm, for ask
//	BASIS_GATEWAY_URL     the gateway's /v1; opencode.json's baseURL by default
//	NODE_EXTRA_CA_CERTS   the platform's CA for the gateway's certificate (as for OpenCode)
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
)

const usage = `kb: the RAG demo's company knowledge base (deps/demo/rag/README.md)

  kb prepare [-distractors 600] [-unanswerable 10] [-seed 42]
  kb load    [-workers 4]
  kb reset   [-workers 4]
  kb eval    [-k 8] [-n 0] [-seed 1] [-workers 4]
  kb list    [-type TYPE]
  kb ask     [-model qwen3-vl-235b] [-k 5] QUESTION-ID | "a question"
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "kb:", err)
		os.Exit(1)
	}
}

func run(cmd string, args []string) error {
	fs := flag.NewFlagSet("kb "+cmd, flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	workers := fs.Int("workers", 4, "concurrent requests")
	switch cmd {
	case "prepare":
		distractors := fs.Int("distractors", 600, "other engineering documents, for search to tell apart")
		unanswerable := fs.Int("unanswerable", 10, "info_not_found questions")
		seed := fs.Int("seed", 42, "which distractors and unanswerable questions")
		fs.Parse(args)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return cmdPrepare(ctx, *distractors, *unanswerable, *seed)
	case "load":
		fs.Parse(args)
		return cmdLoad(*workers)
	case "reset":
		fs.Parse(args)
		return cmdReset(*workers)
	case "eval":
		k := fs.Int("k", 8, "hits per search")
		n := fs.Int("n", 0, "a sample of n questions; all by default")
		seed := fs.Uint64("seed", 1, "which sample")
		fs.Parse(args)
		return cmdEval(*k, *n, *seed, *workers)
	case "list":
		typ := fs.String("type", "", "only questions of this type, e.g. basic, semantic, info_not_found")
		fs.Parse(args)
		return cmdList(*typ)
	case "ask":
		model := fs.String("model", "qwen3-vl-235b", "a model of ModelGateway llm")
		k := fs.Int("k", 5, "documents for the model")
		fs.Parse(args)
		rest := fs.Args()
		if len(rest) > 1 && strings.HasPrefix(rest[1], "-") { // flags after the question too
			fs.Parse(rest[1:])
			rest = append(rest[:1], fs.Args()...)
		}
		if len(rest) != 1 {
			return fmt.Errorf("ask takes one question id or question, in quotes")
		}
		return cmdAsk(rest[0], *model, *k)
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
}
