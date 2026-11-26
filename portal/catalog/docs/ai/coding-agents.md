# Coding agents

A coding agent on a developer's workstation, such as [OpenCode](https://opencode.ai), can run on a
model in your Project instead of a provider's. The agent talks to a [model gateway](model-gateways.md)
over HTTPS, the gateway routes to a [model server](model-servers.md) on your GPUs, and the source code
in the prompts stays in your location.

- **A key per developer.** Each developer is a client of the gateway, with its own key, limits and
  last day. Removing them revokes the key.
- **The same model for everyone.** The gateway decides where `qwen3-coder` runs; moving it to other
  GPUs, or to another model, changes no one's configuration.
- **Fast on long sessions.** An agent resends its whole conversation on every step. The gateway's
  prefix-cache-aware routing sends it to the replica that already holds that prefix, so only the new
  part needs prefill.
- **Visible.** Tokens per developer, latency and errors show on the gateway's dashboard, and every call
  is in the audit log.

## 1. Serve a coding model

A coding agent works through tool calls (read a file, edit it, run a command), so the model needs
tool calling turned on in vLLM. For Qwen3-Coder:

```yaml
apiVersion: ai.cndev.nl/v1alpha1
kind: ModelServer
metadata:
  name: qwen3-coder
  namespace: team-payments
spec:
  model:
    uri: hf://Qwen/Qwen3-Coder-30B-A3B-Instruct-FP8
  resources:
    cpu: "8"
    memory: 64Gi
    gpus: 1
  args:
    - --max-model-len=65536
    - --enable-auto-tool-choice
    - --tool-call-parser=qwen3_coder
```

| Model | `--tool-call-parser` | GPUs (80 GB) |
|---|---|---|
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-FP8` | `qwen3_coder` | 1 |
| `Qwen/Qwen3-Coder-480B-A35B-Instruct-FP8` | `qwen3_coder` | 8 |
| `mistralai/Devstral-Small-2507` | `mistral` (plus `--tokenizer-mode=mistral`) | 1 |
| `openai/gpt-oss-120b` | `openai` | 1 |

Check the model card for the parser. Without one, the agent gets text where it expects tool calls,
and it stops after its first answer.

`--max-model-len` is the context the agent gets. Agents fill it quickly, so give it as much as the
GPU's memory allows after the weights. OpenCode compacts the conversation when it nears the limit
you set in step 3.

## 2. A gateway for the workstations

```yaml
apiVersion: ai.cndev.nl/v1alpha1
kind: ModelGateway
metadata:
  name: code
  namespace: team-payments
spec:
  expose:
    enabled: true
    hostname: code.example.com
    loadBalancerSourceRanges: [203.0.113.0/24]   # the office or VPN range
  clients:
    - name: alice
      owner: alice@example.com
      tokensPerMinute: 200000
      monthlyTokens: 200000000
      expiresAt: "2027-06-30"
  models:
    - name: qwen3-coder      # the served name, for prefix-cache-aware routing
      server: qwen3-coder
```

- Point the hostname's DNS record at the address on the gateway's page (`status.sites[].address`).
- Every developer is a client. A key is for one person, so a leaked key is revoked by removing that
  one client.
- Leave `retry.perTryTimeout` unset, or make it long (minutes). An agent's streamed answers and long
  prefills take a while, and the timeout cuts them off.
- A complete example is [`api/examples/coding-agent.yaml`](https://github.com/bartvanbenthem/basis/blob/main/api/examples/coding-agent.yaml).

The developer's key is in the gateway's **Clients** panel in the portal (with the
`basis.gateway.credentials.read` permission), or in Secret `code-keys` in the location, under the
client's name.

## 3. Configure OpenCode

On the workstation, put the key in an environment variable:

```sh
export BASIS_API_KEY=<your key>
```

Then add BASIS as a provider in `~/.config/opencode/opencode.json` (for all projects), or in
`opencode.json` in a repository (for that repository only):

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "basis": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "BASIS",
      "options": {
        "baseURL": "https://code.example.com/v1",
        "apiKey": "{env:BASIS_API_KEY}"
      },
      "models": {
        "qwen3-coder": {
          "name": "Qwen3 Coder (BASIS)",
          "limit": { "context": 65536, "output": 8192 }
        }
      }
    }
  },
  "model": "basis/qwen3-coder",
  "small_model": "basis/qwen3-coder"
}
```

- The keys under `models` are the gateway's `models[].name`.
- Set `limit.context` to the server's `--max-model-len`. If it's higher, the server refuses long
  conversations. If it's lower, OpenCode compacts sooner than it needs to.
- Set `small_model` as well. If you leave it out, OpenCode sends titles and summaries to a
  provider's small model.
- Run `opencode`. `/models` shows the BASIS models.

A repository's `opencode.json` can be committed, because the key stays in the environment.

### Check the connection

```sh
curl -s https://code.example.com/v1/models -H "Authorization: Bearer $BASIS_API_KEY"
curl -s https://code.example.com/v1/chat/completions \
  -H "Authorization: Bearer $BASIS_API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"qwen3-coder","messages":[{"role":"user","content":"Say hi"}]}'
```

### A private CA

With the platform's default ClusterIssuer the certificate comes from a private CA. Ask the platform
team for its certificate and point OpenCode at it:

```sh
export NODE_EXTRA_CA_CERTS=~/basis-ca.pem
```

## A hosted model next to it

If the Project's [governance](../platform/governance.md) allows hosted models for the code's
classification, the same gateway can offer one. Developers then choose a model per session:

```yaml
  models:
    - name: qwen3-coder
      server: qwen3-coder
    - name: claude-sonnet
      endpoint: https://api.anthropic.com/v1
      schema: Anthropic
      upstreamModel: claude-sonnet-5-5
      apiKeySecretRef: {name: anthropic}
```

Add `claude-sonnet` to the provider's `models` in `opencode.json`. The gateway translates
OpenCode's OpenAI calls to Anthropic's API, and the provider key stays in the platform.

Don't make a hosted model the `fallbacks` of the self-hosted one when the code mustn't leave the
location. A fallback sends the same prompt to the hosted provider, and the developer can't tell.

## The platform's tools in OpenCode

OpenCode can also use the portal's [MCP tools](agents.md#mcp-tools), so the agent can list and
create stacks, gateways and MCP servers with your permissions:

```json
{
  "mcp": {
    "basis": {
      "type": "remote",
      "url": "https://<portal>/api/mcp-actions/v1"
    }
  }
}
```

A Project's [MCP server](mcp-servers.md) (knowledge base and memory) is internal to its location for
now. Its external endpoint is on the [roadmap](../scope.md).

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| The agent answers once and stops, or prints JSON instead of acting | The server has no tool calling | `--enable-auto-tool-choice` and the model's `--tool-call-parser` in `args` |
| `401` | No key, a wrong key, or the client was removed or has expired | `echo $BASIS_API_KEY`; the key in the **Clients** panel |
| `400 ... maximum context length` | `limit.context` is higher than the server's `--max-model-len` | Lower `limit.context`, or raise `--max-model-len` |
| `429` | The client's or the gateway's per-minute or monthly cap | The caps in `clients[]`; the gateway's dashboard shows who hit them |
| Answers break off after a fixed time | `retry.perTryTimeout` is too short | Unset it, or make it minutes |
| `unable to verify the first certificate` | The private CA isn't trusted | `NODE_EXTRA_CA_CERTS` |
| A timeout before anything connects | The workstation isn't in `loadBalancerSourceRanges`, or DNS points elsewhere | The source ranges; DNS to `status.sites[].address` |
| Slow first token on every step | Requests skip the prefix cache | Name the gateway model as the server serves it, without `fallbacks` (see [How the gateway routes to it](model-servers.md#how-the-gateway-routes-to-it)) |
