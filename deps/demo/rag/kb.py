#!/usr/bin/env python3
"""The company knowledge base of the RAG demo: load it, measure it, ask it.

    kb.py load     [--workers 4]       data/corpus.jsonl into MCPServer company-kb (key: loader)
    kb.py reset                        delete what load added
    kb.py eval     [--k 8] [--n 0]     retrieval: is a question's source among the top k hits?
    kb.py list     [--type basic]      the questions, with their ids
    kb.py ask      qst_0042 | "text"   the model alone, the model with the knowledge base, the gold answer

The data comes from prepare.sh; the server and keys from README.md. Only the
standard library: the MCP server speaks JSON-RPC over HTTP (stateless
streamable HTTP, JSON responses), the gateway the OpenAI API.

Environment:
    COMPANY_KB_URL        the MCP endpoint (http://localhost:8766/mcp, the port-forward)
    COMPANY_KB_KEY        a client key of company-kb: loader for load and reset, opencode for the rest
    BASIS_API_KEY         a client key of ModelGateway llm, for ask
    BASIS_GATEWAY_URL     the gateway's /v1; opencode.json's baseURL by default
    NODE_EXTRA_CA_CERTS   the platform's CA for the gateway's certificate (as for OpenCode)
"""

import argparse
import concurrent.futures as cf
import itertools
import json
import os
import random
import ssl
import sys
import threading
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
DATA = os.path.join(HERE, "data")
STATE = os.path.join(DATA, "loaded.json")
OPENCODE = os.path.join(HERE, "..", "opencode", "opencode.json")
CHUNK = 4000          # characters per document part; search hits show the first 1500
DATASET = "enterpriserag-bench"

SYSTEM = ("You are an engineering assistant at Redwood Inference, an AI inference company. "
          "Answer the question concisely and specifically.")
SYSTEM_RAG = SYSTEM + (" Use only the company documents below and cite them as [n]. If they don't "
                       "answer the question, say so instead of guessing.")


def die(msg):
    sys.exit(f"kb.py: {msg}")


def env(name, default=None):
    v = os.environ.get(name, default)
    if v is None:
        die(f"{name} is not set (README.md, Setup)")
    return v


# ---- HTTP ---------------------------------------------------------------

def post(url, body, headers, ctx=None, timeout=300, tries=5):
    """POSTs JSON, retrying 429s, 5xx and connection errors with backoff."""
    data = json.dumps(body).encode()
    for attempt in range(tries):
        req = urllib.request.Request(url, data=data, method="POST",
                                     headers={"Content-Type": "application/json", **headers})
        try:
            with urllib.request.urlopen(req, timeout=timeout, context=ctx) as r:
                return r.headers.get("Content-Type", ""), r.read().decode()
        except urllib.error.HTTPError as e:
            text = e.read().decode(errors="replace")[:500]
            if e.code != 429 and e.code < 500 or attempt == tries - 1:
                die(f"{url}: HTTP {e.code}: {text}")
        except (urllib.error.URLError, TimeoutError, ConnectionError) as e:
            if attempt == tries - 1:
                die(f"{url}: {e}")
        time.sleep(min(30, 2 ** attempt + random.random()))


class MCP:
    """Calls one MCP server's tools as one client."""

    def __init__(self, url, key):
        self.url, self.key, self.ids = url, key, itertools.count(1)

    def call(self, tool, **args):
        ctype, text = post(self.url, {"jsonrpc": "2.0", "id": next(self.ids), "method": "tools/call",
                                      "params": {"name": tool, "arguments": args}},
                           {"Authorization": f"Bearer {self.key}",
                            "Accept": "application/json, text/event-stream",
                            "MCP-Protocol-Version": "2025-06-18"})
        if "text/event-stream" in ctype:   # in case the server streams after all
            text = next(l[5:] for l in text.splitlines() if l.startswith("data:"))
        msg = json.loads(text)
        if "error" in msg:
            die(f"{tool}: {msg['error'].get('message')}")
        res = msg["result"]
        if res.get("isError"):
            die(f"{tool}: {' '.join(c.get('text', '') for c in res.get('content', []))}")
        if "structuredContent" in res:
            return res["structuredContent"]
        return json.loads(res["content"][0]["text"])


def mcp():
    return MCP(env("COMPANY_KB_URL", "http://localhost:8766/mcp"), env("COMPANY_KB_KEY"))


def gateway():
    """The gateway's URL from opencode.json, so there's one place to change it."""
    base = os.environ.get("BASIS_GATEWAY_URL")
    if not base:
        with open(OPENCODE) as f:
            base = json.load(f)["provider"]["basis"]["options"]["baseURL"]
    ca = os.environ.get("NODE_EXTRA_CA_CERTS")
    return base.rstrip("/"), ssl.create_default_context(cafile=ca) if ca else None


def chat(model, system, user):
    base, ctx = gateway()
    _, text = post(f"{base}/chat/completions",
                   {"model": model, "temperature": 0, "max_tokens": 1024,
                    "messages": [{"role": "system", "content": system}, {"role": "user", "content": user}]},
                   {"Authorization": f"Bearer {env('BASIS_API_KEY')}"}, ctx=ctx)
    msg = json.loads(text)["choices"][0]["message"]
    return (msg.get("content") or "").strip()


# ---- data ---------------------------------------------------------------

def jsonl(name):
    path = os.path.join(DATA, name)
    if not os.path.exists(path):
        die(f"no {path}: run ./prepare.sh first")
    with open(path) as f:
        return [json.loads(l) for l in f if l.strip()]


def chunks(text, size=CHUNK):
    """Splits text into parts of at most size characters, on paragraph
    boundaries where it can, then lines, then anywhere."""
    out, cur = [], ""
    for para in text.split("\n\n"):
        pieces = [para]
        if len(para) > size:
            pieces = [para[i:i + size] for i in range(0, len(para), size)]
        for p in pieces:
            if cur and len(cur) + 2 + len(p) > size:
                out.append(cur)
                cur = p
            else:
                cur = f"{cur}\n\n{p}" if cur else p
    if cur.strip():
        out.append(cur)
    return out


def corpus():
    """The documents, each with a key of its own: the dataset has a few
    different documents under one doc_id."""
    seen = {}
    for doc in jsonl("corpus.jsonl"):
        n = seen[doc["doc_id"]] = seen.get(doc["doc_id"], 0) + 1
        doc["key"] = doc["doc_id"] if n == 1 else f"{doc['doc_id']}~{n}"
        yield doc


def parts(doc):
    ps = chunks(doc["content"])
    for i, p in enumerate(ps, 1):
        title = doc["title"] if len(ps) == 1 else f"{doc['title']} (part {i}/{len(ps)})"
        yield f"{doc['key']}#{i}", {
            "title": title, "content": p, "source": f"redwood://{doc['source_type']}/{doc['doc_id']}",
            "metadata": {"dataset": DATASET, "doc_id": doc["doc_id"], "source_type": doc["source_type"],
                         "part": i, "parts": len(ps)}}


def load_state():
    if os.path.exists(STATE):
        with open(STATE) as f:
            return json.load(f)
    return {}


def save_state(state):
    tmp = STATE + ".tmp"
    with open(tmp, "w") as f:
        json.dump(state, f, indent=0, sort_keys=True)
    os.replace(tmp, STATE)


# ---- commands -----------------------------------------------------------

def cmd_load(a):
    kb, state = mcp(), load_state()
    todo = [(k, d) for doc in corpus() for k, d in parts(doc) if k not in state]
    total = len(todo) + len(state)
    print(f"{len(state)} parts loaded before, {len(todo)} to add ({total} in all)")
    lock, unembedded, done, t0 = threading.Lock(), 0, 0, time.time()

    def add(item):
        k, d = item
        return k, kb.call("add_document", **d)

    with cf.ThreadPoolExecutor(a.workers) as pool:
        for k, out in pool.map(add, todo):
            with lock:
                state[k] = out["id"]
                unembedded += not out.get("embedded", True)
                done += 1
                if done % 50 == 0 or done == len(todo):
                    save_state(state)
                    print(f"  {done}/{len(todo)}  {done / (time.time() - t0):.1f}/s", flush=True)
    save_state(state)
    if unembedded:
        print(f"{unembedded} parts stored without an embedding (the model was down): the server embeds them within a minute")
    print("done")


def cmd_reset(a):
    kb, state = mcp(), load_state()
    with cf.ThreadPoolExecutor(a.workers) as pool:
        gone = sum(pool.map(lambda id_: kb.call("delete_document", id=id_)["deleted"], state.values()))
    os.remove(STATE) if os.path.exists(STATE) else None
    print(f"deleted {gone} of {len(state)} parts")


def search(kb, query, k):
    return kb.call("search", query=query[:4000], limit=k, filter={"dataset": DATASET})["results"]


def cmd_eval(a):
    kb = mcp()
    qs = [q for q in jsonl("questions.jsonl") if q["expected_doc_ids"]]
    if a.n:
        qs = random.Random(a.seed).sample(qs, min(a.n, len(qs)))
    hits, rr, by_type = 0, 0.0, {}

    def rank(q):
        found = [h.get("metadata", {}).get("doc_id") for h in search(kb, q["question"], a.k)]
        return q, next((i for i, d in enumerate(found, 1) if d in q["expected_doc_ids"]), 0)

    with cf.ThreadPoolExecutor(a.workers) as pool:
        for q, r in pool.map(rank, qs):
            t = by_type.setdefault(q["type"], [0, 0])
            t[1] += 1
            if r:
                hits, rr, t[0] = hits + 1, rr + 1 / r, t[0] + 1
    print(f"{len(qs)} questions: a source in the top {a.k} for {hits} ({100 * hits / len(qs):.0f}%), MRR {rr / len(qs):.2f}")
    for t, (h, n) in sorted(by_type.items(), key=lambda x: -x[1][1]):
        print(f"  {t:26} {h:3}/{n:<3} {100 * h / n:3.0f}%")


def cmd_list(a):
    for q in jsonl("questions.jsonl"):
        if not a.type or q["type"] == a.type:
            print(f"{q['id']}  {q['type']:24}  {q['question']}")


def wrap(text, width=100, indent="  "):
    import textwrap
    return "\n".join(textwrap.fill(l, width, initial_indent=indent, subsequent_indent=indent) if l else ""
                     for l in text.splitlines())


def cmd_ask(a):
    qs = {q["id"]: q for q in jsonl("questions.jsonl")}
    q = qs.get(a.question) or {"question": a.question}
    question = q["question"]
    print(f"\nQUESTION\n{wrap(question)}\n")

    print(f"WITHOUT BASIS: {a.model} alone")
    print(wrap(chat(a.model, SYSTEM, question)) + "\n")

    kb = mcp()
    hits = search(kb, question, a.k)
    docs = [kb.call("fetch", id=h["id"]) if h.get("truncated") else h for h in hits]
    context = "\n\n".join(f"[{i}] {d.get('title', '')}\n{d['content']}" for i, d in enumerate(docs, 1))
    print(f"WITH BASIS: {a.model} + company-kb (top {a.k})")
    print(wrap(chat(a.model, SYSTEM_RAG, f"Company documents:\n\n{context}\n\nQuestion: {question}")))
    expected = set(q.get("expected_doc_ids") or [])
    for i, d in enumerate(docs, 1):
        mark = "  <- the answer's source" if d.get("metadata", {}).get("doc_id") in expected else ""
        print(f"  [{i}] {d.get('title', '')}  ({d.get('source', '')}){mark}")

    if "gold_answer" in q:
        print(f"\nGOLD ANSWER ({q['id']}, {q['type']})\n{wrap(q['gold_answer'])}")
    print()


def main():
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    sub = p.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("load");  s.add_argument("--workers", type=int, default=4)
    s = sub.add_parser("reset"); s.add_argument("--workers", type=int, default=4)
    s = sub.add_parser("eval")
    s.add_argument("--k", type=int, default=8)
    s.add_argument("--n", type=int, default=0, help="a sample of n questions; all by default")
    s.add_argument("--seed", type=int, default=1)
    s.add_argument("--workers", type=int, default=4)
    s = sub.add_parser("list");  s.add_argument("--type")
    s = sub.add_parser("ask")
    s.add_argument("question", help="a question id from list, or a question of your own")
    s.add_argument("--model", default="qwen3-vl-235b")
    s.add_argument("--k", type=int, default=5)
    a = p.parse_args()
    {"load": cmd_load, "reset": cmd_reset, "eval": cmd_eval, "list": cmd_list, "ask": cmd_ask}[a.cmd](a)


if __name__ == "__main__":
    main()
