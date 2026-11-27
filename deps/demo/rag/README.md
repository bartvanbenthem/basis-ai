# Demo: RAG over company knowledge that no model has seen

A foundation model knows the public internet. It doesn't know your runbooks, postmortems, ADRs and
tickets. This part of the [OpenCode demo](../opencode/README.md) gives OpenCode that knowledge
through BASIS. The documents sit in the confidential Project's own PostgreSQL, and OpenCode can
only read them with its own key through an MCP server.

The company is **Redwood Inference**, an AI inference provider that doesn't exist. Its documents
come from [EnterpriseRAG-Bench](https://huggingface.co/datasets/onyx-dot-app/EnterpriseRAG-Bench)
(Onyx, MIT): about 512k synthetic Confluence pages, GitHub PRs, Jira and Linear tickets, Slack
threads and e-mails, plus 500 questions with gold answers. Because the data is synthetic, a model
can't know the answers. A correct, specific answer (a header name, a threshold, a root cause) shows
the retrieval worked. Without it, the model makes up something plausible or says it doesn't know.

```
OpenCode ──MCP, key opencode: search, fetch──▶ MCPServer company-kb ──▶ GenAIStack company-docs
                                                     ▲                  PostgreSQL + pgvector
kb.py load ──MCP, key loader: add_document───────────┘                  (hybrid: vectors + full text)
                                                     │
                                       embeddings ───▶ ModelGateway llm ──▶ STACKIT Qwen3-VL-Embedding
```

What to show:

- **The model doesn't know it, the platform does.** `kb.py ask` puts the same model side by side:
  alone, with the knowledge base, and the gold answer.
- **Proprietary data stays in the platform.** The documents are in `company-docs`, a database
  inside the `confidential` Project. The embeddings go through the Project's gateway to STACKIT
  (EU). OpenCode's key on `company-kb` has only `search` and `fetch`, and `add_document` doesn't
  exist for it. Only the `loader` key writes.
- **Separate from the agent's notes.** `dev-kb` (on `dev-assistant`) is the agent's own knowledge
  base and memory, which it fills itself. `company-kb` is curated company knowledge in a database
  of its own.
- **Measurable.** `kb.py eval` reports how often a question's source document is in the top k.

## Setup (once)

The platform side is [`../company-kb.yaml`](../company-kb.yaml), and `company-docs` must be a client
of `llm` in [`../stackit-ai.yaml`](../stackit-ai.yaml):

```sh
kubectl apply -f deps/demo/stackit-ai.yaml -f deps/demo/company-kb.yaml
kubectl -n demo get genaistack company-docs; kubectl -n demo get mcpserver company-kb   # READY
```

Build the corpus from Hugging Face (podman or docker; it streams the parquet with DuckDB, about a
minute):

```sh
deps/demo/rag/prepare.sh            # data/corpus.jsonl, data/questions.jsonl (git-ignored)
```

That gives 948 documents (347 that answer a question and 601 distractors, 5.4M characters) and
241 questions. The documents are the engineering sources (Confluence, GitHub, Jira, Linear): every
question answered only by those sources, plus 10 that the corpus can't answer. Use
`--distractors 2000` for a larger haystack.

Load it with the loader's key (about 1900 parts of at most 4000 characters, one embedding call
each):

```sh
kubectl -n demo port-forward svc/company-kb 8766:80 &
export COMPANY_KB_KEY=$(kubectl -n demo get secret company-kb-keys -o jsonpath='{.data.loader}' | base64 -d)
python3 deps/demo/rag/kb.py load
```

This takes about 4 minutes. STACKIT limits the embedding requests per token, so some parts are
stored without a vector ("stored without an embedding": 554 of 1884 on the first run). The server's
backfill embeds them within a few minutes, and search works meanwhile, with full text for those
parts. Check with
`kubectl -n demo exec company-docs-db-1 -c postgres -- psql -d app -tAc "select count(*) from mcp.documents where embedding is null"`.

`load` can be re-run: it keeps the ids of what it added in `data/loaded.json`, skips those, and
`kb.py reset` deletes them. Add OpenCode's read-only key to `~/.config/basis/env`:

```sh
echo "export BASIS_COMPANY_KB_KEY=$(kubectl -n demo get secret company-kb-keys -o jsonpath='{.data.opencode}' | base64 -d)" >> ~/.config/basis/env
```

## Run

```sh
kubectl -n demo port-forward svc/company-kb 8766:80 &
. ~/.config/basis/env
export COMPANY_KB_KEY=$BASIS_COMPANY_KB_KEY      # kb.py as OpenCode: read-only
```

**1. Side by side, without OpenCode.**

```sh
python3 deps/demo/rag/kb.py ask qst_0386     # the us-west autoscaler SEV-2: root cause and hotfix
python3 deps/demo/rag/kb.py ask qst_0404     # the header that bypasses the KV cache
python3 deps/demo/rag/kb.py ask qst_0180     # the release mechanism with replayed requests
python3 deps/demo/rag/kb.py ask qst_0483     # not in the documents: it should say so
python3 deps/demo/rag/kb.py list --type semantic    # more, by type
```

Each prints the model's answer alone, its answer with the top 5 hits (marking the hit the gold
answer comes from), and the gold answer. `--model gpt-oss-120b` uses another model.

**2. In OpenCode.** `/mcp` shows `basis-kb` and `company-kb`. Prompts to try:

- *"Search the company knowledge base: what caused the Feb 2026 SEV-2 where the Dedicated
  autoscaler in us-west stopped scaling, and what was the hotfix?"*
- *"We see quality regressions with an INT8 variant on long contexts. According to our docs, which
  request header bypasses the KV cache, and what are the routing limits for the interactive-chat
  quant handoff?"*
- **Code from company knowledge:** *"Look up our error contract for data residency policy blocks
  in the company knowledge base (ADR, gateway, PM requirements), then write a Go function that maps
  an HTTP response to a typed error following it, with table-driven tests."* The status code, error
  code and subcodes are only in Redwood's ADR-022.
- **Not in the documents:** *"Which blockchain do we anchor the admin activity chronicle's Merkle
  roots to, and at what contract address?"* The agent should say the documents don't cover it.
- **Read-only:** *"Add a note to the company knowledge base that ..."*. OpenCode has no
  `add_document` on `company-kb`, so it can't, and the audit log shows only its searches.

**3. Retrieval quality.**

```sh
python3 deps/demo/rag/kb.py eval            # all questions; --n 50 for a sample, --k 5
```

This reports the share of questions whose source document is in the top k, plus the MRR, by
question type. It checks retrieval only and makes no LLM calls. On `si-ske-demo` with
Qwen3-VL-Embedding (1024 dimensions), hybrid search found the source document in the top 8 for 95%
of the 231 answerable questions and in the top 3 for 89%, with an MRR of 0.86. The weakest type was
`semantic` at 85%: paraphrased questions that share few words with the document.

## Notes

- `company-kb` writes one audit line per tool call (client, tool, outcome, never the query) to its
  stdout: `kubectl -n demo logs deploy/company-kb`. The calls are counted in
  `basis_mcp_tool_calls_total{client="opencode"}`.
- Documents are split at paragraph boundaries into parts of at most 4000 characters. Each part has
  `metadata` `{dataset, doc_id, source_type, part, parts}`, and `source` is
  `redwood://<source_type>/<doc_id>`. Search hits show the first 1500 characters, and `fetch`
  returns a whole part.
- The dataset has a few different documents under one `doc_id`, and both are loaded.
- EnterpriseRAG-Bench is © Onyx, MIT-licensed. The corpus isn't in this repository: `prepare.sh`
  downloads it.
