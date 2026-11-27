# Demo: OpenCode on BASIS, with STACKIT AI Model Serving

OpenCode runs on your workstation as the agentic harness. BASIS is the platform under it, on STACKIT
SKE. The models are STACKIT's, in eu01.

```mermaid
flowchart LR
  subgraph ws["Developer workstation"]
    oc["OpenCode"]
  end

  subgraph basis["BASIS on STACKIT SKE: Project demo (confidential)"]
    gw["ModelGateway llm<br/>Agent Router, a key per client"]
    devkb["MCPServer dev-kb<br/>knowledge base + agent memory"]
    ckb["MCPServer company-kb<br/>company knowledge, read-only"]
    subgraph da["GenAIStack dev-assistant"]
      pg1[("PostgreSQL + pgvector")]
      vk[("Valkey semantic cache")]
    end
    subgraph cd["GenAIStack company-docs"]
      pg2[("PostgreSQL + pgvector")]
    end
    sec[/"Secret stackit-ai<br/>provider token"/]
  end

  subgraph stackit["STACKIT AI Model Serving (eu01)"]
    chat["Qwen3-VL 235B · gpt-oss 120B / 20B · Qwen3.8 27B"]
    emb["Qwen3-VL-Embedding 8B"]
  end

  oc -- "HTTPS, developer key" --> gw
  oc -- "MCP, agent key" --> devkb
  oc -- "MCP, read-only key<br/>search, fetch" --> ckb
  devkb --> pg1
  ckb --> pg2
  devkb -- "embeddings" --> gw
  ckb -- "embeddings" --> gw
  sec -.- gw
  gw -- "chat, fallback to gpt-oss-120b" --> chat
  gw -- "embeddings" --> emb
```

What to show:

- **Provider keys stay in the platform.** The STACKIT token is Secret `demo/stackit-ai`. A developer
  only has their own gateway key, and removing the client from `spec.clients` revokes it.
- **Residency is enforced.** Project `demo` is `confidential`. Add an OpenAI or Anthropic model to
  `llm` and the API server refuses it, because only `self-hosted` and `eu` models are allowed.
  Exposing to `0.0.0.0/0` is refused as well.
- **Fallbacks.** If `qwen3-vl-235b` fails, the gateway retries on `gpt-oss-120b`. Both are STACKIT
  models in the EU.
- **RAG and memory for the agent.** The agent fills and searches the knowledge base (hybrid search:
  pgvector plus full text) and keeps memories across sessions, all in the project's PostgreSQL.
- **Company knowledge no model has.** `company-kb` serves the runbooks, postmortems and tickets of
  a fictional company (EnterpriseRAG-Bench), and OpenCode can only read them. The model alone can't
  answer the questions, but OpenCode with `company-kb` can. See [RAG over company knowledge](../rag/README.md).
- **Visible.** Tokens per client, latency and errors are on the gateway's dashboard in Grafana
  (`http://grafana-demo.paas.cndev.nl`), and every call is in the gateway's access log.

## Setup (once)

The platform side is in [`../stackit-ai.yaml`](../stackit-ai.yaml) and [`../project.yaml`](../project.yaml).

```sh
kubectl -n demo create secret generic stackit-ai --from-literal=apiKey="$STACKIT_AIMODEL_TOKEN"
kubectl apply -f deps/demo/project.yaml -f deps/demo/stackit-ai.yaml
kubectl -n demo get modelgateway,genaistack,mcpserver      # all READY
```

On the workstation, fetch your keys and the platform's CA:

```sh
mkdir -p ~/.config/basis && chmod 700 ~/.config/basis
kubectl -n cert-manager get secret basis-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > ~/.config/basis/basis-ca.pem
cat > ~/.config/basis/env <<EOF
export BASIS_API_KEY=$(kubectl -n demo get secret llm-keys -o jsonpath='{.data.opencode}' | base64 -d)
export BASIS_MCP_KEY=$(kubectl -n demo get secret dev-kb-keys -o jsonpath='{.data.opencode}' | base64 -d)
export NODE_EXTRA_CA_CERTS=$HOME/.config/basis/basis-ca.pem
export OPENCODE_CONFIG=$PWD/deps/demo/opencode/opencode.json
EOF
chmod 600 ~/.config/basis/env
npm i -g opencode-ai
```

Only the addresses in the gateway's `loadBalancerSourceRanges` can reach it. If you present from
another network, add that public IP (`curl ifconfig.me`) and re-apply `stackit-ai.yaml`.

## Run

```sh
kubectl -n demo port-forward svc/dev-kb 8765:80 &   # the MCP server is internal to the location
. ~/.config/basis/env
cd <a repository> && opencode
```

`/models` lists the BASIS models. `/mcp` shows `basis-kb` connected, and `company-kb` once it is
set up and port-forwarded to 8766 ([RAG over company knowledge](../rag/README.md)). Without it,
OpenCode can't reach `company-kb`. Set `enabled` to `false` in `opencode.json` to leave it out.

Prompts to try:

- *"Read this repository and add a document per component to the knowledge base."*
- *"Search the knowledge base: how is the semantic cache configured?"*
- *"Remember that I prefer table-driven tests in Go."* Then, in a new session: *"How do I like my
  tests?"*

Check the gateway without OpenCode:

```sh
curl -s --cacert ~/.config/basis/basis-ca.pem https://llm.188.34.126.106.nip.io/v1/models \
  -H "Authorization: Bearer $BASIS_API_KEY"
```

## Notes

- The hostname is `<the gateway's LoadBalancer IP>.nip.io`, with a certificate from the private CA
  (ClusterIssuer `basis`). If the IP changes, change `spec.expose.hostname` and `baseURL` here.
- `limit.context` is 128000. gpt-oss-120b's limit is 130,976 tokens, and STACKIT limits the tokens
  per minute per token too, so `429`s come from STACKIT under heavy use.
- This demo runs on a single cluster: `si-ske-demo` is the control plane and the location
  ([Locations](../../../portal/catalog/docs/platform/locations.md#the-control-plane-as-a-location)).
