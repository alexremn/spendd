# LANDSCAPE — does anyone already cover the four gaps?

Research date: **2026-11-14**. Scope: LiteLLM, Langfuse, Bifrost, OpenLIT, OpenCost, Vantage, CloudZero.

**Short answer: the field is not empty.** Gap 1 (proxy-less OTLP ingestion) is covered by
Langfuse and OpenLIT as *servers*; gap 2 (billing reconciliation) is shipped by Vantage (SaaS)
and partly by LiteLLM (OpenAI only, gateway-derived). Gaps 3 and 4 are open against these seven.
The defensible position is narrower than the original pitch — see [Narrower wedge](#narrower-wedge).

## How to read this

Verdicts: **Yes** / **Partial** / **No**. Evidence level per claim:

- `[P]` primary source opened (vendor docs, repo, release notes).
- `[S]` seen only in a search snippet or secondary source — treat as a lead.

Vendor pages were read through a summarising fetcher, so quoted phrases are close but not
guaranteed verbatim. The spec facts in [Spec check](#spec-check) were read raw (via `gh api` / `curl`)
and are exact.

The four gaps:

1. **Proxy-less** — price OTel GenAI telemetry (OTLP) that apps already emit; no gateway, no vendor SDK.
2. **Reconciliation** — compare telemetry-derived cost with provider billing; report unattributed spend.
3. **GPUs next to tokens** — idle GPU cost per team from DCGM / Kubernetes metrics.
4. **Budgets as code** — `.ai-budget.yaml` + a diff command that fails a PR on projected cost increase.

## Matrix

| Tool | 1 Proxy-less OTLP | 2 Reconciliation | 3 GPU idle per team | 4 Budgets as code (PR gate) |
|---|---|---|---|---|
| LiteLLM | No (proxy only) | **Partial** — OpenAI only, ratio per day | No | No (runtime budgets) |
| Langfuse | **Yes** (server + DB) | No | No | No |
| Bifrost | No (gateway only) | No | No | No (runtime budgets) |
| OpenLIT | **Yes** (server + DB) | No | Partial (Enterprise page, not per team) | No |
| OpenCost | No (vLLM metrics, self-hosted models) | No | **Partial** (DCGM efficiency; no additive idle $ per namespace) | No |
| Vantage | Partial (own JSONL-in-S3 schema, not OTel) | **Yes** (SaaS) | Partial (memory-based idle, whole GPUs) | Partial (Terraform budgets, no PR cost gate) |
| CloudZero | Partial (OTel endpoint, design partners) | Partial | Partial (request-based) | No |

## Per tool

### LiteLLM — MIT core, enterprise features behind a licence key

- **Gap 1: No.** OTel is export-only; cost is computed inside the proxy. No OTLP receiver documented. `[P]`
  <https://docs.litellm.ai/docs/observability/opentelemetry_integration>
- **Gap 2: Partial.** "Spend capture rate" compares LiteLLM-tracked spend with OpenAI's
  Organization Costs API per UTC day (`capture_rate = captured_spend / provider_spend`, alert below 0.9).
  Limits: OpenAI only (Anthropic/Azure/Bedrock/Vertex "not wired yet"), a ratio rather than a
  dollar diff by model, input is gateway logs not telemetry, and the page says it ships in an upcoming release. `[P]`
  <https://docs.litellm.ai/docs/proxy/spend_capture_rate>
- **Gap 3: No.** Nothing found.
- **Gap 4: No.** Budgets are enforced at request time from the database. `[P]` <https://docs.litellm.ai/docs/proxy/users>
- Also relevant: experimental FOCUS export (Parquet to S3/GCS). `[P]` <https://docs.litellm.ai/docs/observability/focus>

### Langfuse — MIT outside `/ee`

- **Gap 1: Yes.** OTLP/HTTP endpoint `/api/public/otel` accepts third-party GenAI spans without the
  Langfuse SDK and prices them at ingestion from regex-matched model definitions. Cache and reasoning
  tokens are handled through per-key usage prices; a cache-pricing bug for one instrumentation family
  (issue #13571) was reported and closed in May 2026. Attribution is by user/session/tags — there is
  no team mapping from resource attributes. `[P]`
  <https://langfuse.com/docs/opentelemetry/get-started> ·
  <https://langfuse.com/docs/model-usage-and-cost> ·
  <https://github.com/langfuse/langfuse/issues/13571>
- **Gap 2: No.** No provider-billing import or diff found. `[P]` (absence finding)
- **Gap 3 / 4: No.**

### Bifrost — Apache-2.0, enterprise tier

- **Gap 1: No.** Gateway computes cost per request; the OTel plugin only exports. `[P]`
  <https://docs.getbifrost.ai/features/observability/otel>
- **Gap 2: No.** The "reconciliation" in its docs is config-file vs config-store, not billing. `[P]`
- **Gap 3: No.** **Gap 4: No** — hierarchical budgets enforced at the gateway. `[P]` <https://github.com/maximhq/bifrost>

### OpenLIT — Apache-2.0, open core

- **Gap 1: Yes.** OTLP receiver (4317/4318) accepts spans from any SDK; "Auto Pricing" multiplies
  span token counts by per-model input/output prices and writes cost back to the span. The docs
  describe input/output prices only — separate cache-read / reasoning pricing is not documented. No team concept. `[P]`
  <https://docs.openlit.io/latest/openlit/otlp-receiver> · <https://docs.openlit.io/latest/openlit/costs/overview>
- **Gap 2: No.**
- **Gap 3: Partial.** The GPUs page has a Costs tab with total / idle / used spend, but it is
  Enterprise-licensed and no per-team or per-namespace split is documented. `[P]`
  <https://docs.openlit.io/latest/openlit/gpus>
- **Gap 4: No** (runtime cost alerts only).

### OpenCost — Apache-2.0 (CNCF)

- **Gap 1: No.** v1.121.0 (2026-07) adds per-token cost for *self-hosted* models from vLLM
  Prometheus counters plus GPU allocation. No OTel GenAI ingestion. The OpenAI plugin is key-based
  with no team/service attribution. `[P]`
  <https://opencost.io/blog/opencost-llmd-inference-cost/> · <https://opencost.io/docs/integrations/plugins/openai>
- **Gap 2: No** for API spend (its allocation model reconciles with the *infrastructure* bill).
- **Gap 3: Partial — strongest of the seven.** GPU efficiency from DCGM
  (`DCGM_FI_PROF_GR_ENGINE_ACTIVE`). Open limitations: GPU hours are request-based, no additive
  idle-GPU dollars per namespace, no MIG / time-slicing attribution. `[P]`
  <https://github.com/opencost/opencost/issues/4118> · <https://github.com/opencost/opencost/issues/3900>
- **Gap 4: No.**

### Vantage — proprietary SaaS

- **Gap 1: Partial.** "Custom LLM Enrichment" (2026-08-20) takes one JSON record per LLM request as
  gzipped JSONL in *your* S3 bucket, in Vantage's own "Token Cost Allocation Specification". Works
  without a gateway. Not OTel/OTLP. `[P]`
  <https://docs.vantage.sh/custom_llm_enrichment> · <https://www.vantage.sh/blog/token-cost-allocation-specification>
- **Gap 2: Yes.** Telemetry is joined to provider cost rows by date / provider / model / token kind;
  cost is split by token share; telemetry that covers less than the bill leaves a **leftover row**
  (the unattributed bucket); history shows "Bill Match" percentages. This is gap 2, shipped. `[P]`
- **Gap 3: Partial.** GPU idle cost from the Kubernetes agent + DCGM exporter, computed from GPU
  *memory*, whole-GPU requests only. `[P]` <https://vantage.sh/blog/vantage-launches-gpu-idle-costs>
- **Gap 4: Partial.** Budgets via Terraform provider; no PR-time LLM cost diff. `[P]`
  <https://docs.vantage.sh/guides/finops_as_code>

### CloudZero — proprietary SaaS

- **Gap 1: Partial.** An OpenTelemetry endpoint for `gen_ai` spans was announced 2026-06-12 as
  "available to design partners". Its architecture page still frames provider-API traffic as
  "attribution without cost" unless a gateway supplies usage. `[P]`
  <https://www.cloudzero.com/blog/shipped-opentelemetry-ingest-endpoint/> ·
  <https://docs.cloudzero.com/docs/ai-data-plane-architecture>
- **Gap 2: Partial.** Real-time numbers are estimates at list price; "reconciled costs from provider
  billing" appear separately. No explicit unattributed bucket documented. `[P]`
  <https://docs.cloudzero.com/docs/real-time-ai-spend-with-ai-signals>
- **Gap 3: Partial.** GPU cost attributed by GPU *requests*; DCGM utilisation not mentioned. `[P]`
  <https://www.cloudzero.com/blog/gpu-cost-attribution-kubernetes/>
- **Gap 4: No.**

### Adjacent tools found in the sweep (not assessed in depth)

- PR-time cost gates on PyPI/GitHub: `tokentoll`, `costgate`, `costdiff`, Augur. Static analysis or
  scenario replay — none driven by OTel telemetry. `[S]` So gap 4 is open against the seven above,
  but not virgin territory.
- `xops-labs/openllm-metrics` claims OTel-native billing reconciliation; single commit, no releases. `[S]`
- `l9gpu` (Last9): GPU telemetry with pod/namespace attribution. `[S]`

## Verdict per gap

1. **Proxy-less OTLP — covered as a server, open as a tool.** Langfuse and OpenLIT already price
   third-party OTLP spans. Both are stateful platforms (ClickHouse/Postgres, UI). Neither maps
   resource attributes to teams, neither reads the token *metrics*, and neither is something you can
   run in CI or pipe into a FinOps export. "We ingest OTLP" is not a differentiator by itself.
2. **Reconciliation — covered commercially, open in OSS.** Vantage does exactly this (with its own
   input schema, SaaS, AWS bucket required). LiteLLM does a coarse OpenAI-only version from gateway
   logs. No open-source, OTel-driven, by-model-and-day diff exists.
3. **GPU idle per team next to tokens — open.** OpenCost is close on the GPU half; nobody puts
   API-token spend and idle-GPU dollars in one per-team view.
4. **Budgets as code — open** against all seven; small prior art exists elsewhere.

## Narrower wedge

Do not pitch "proxy-less OTLP cost" or "reconciliation" as novel. Pitch the combination nobody ships:

> **A stateless, open-source CLI that turns OTel GenAI telemetry into a reconciled cost statement —
> runnable on a laptop, in CI, or as a cron job — with no server, no database and no proxy.**

Concretely, what is still unowned:

- **OTel-native in, standards-shaped out.** Spans *and* token metrics in; versioned JSON and
  FOCUS-style CSV out. Langfuse/OpenLIT stop at their own UI; Vantage starts from its own schema.
- **Reconciliation as a local diff**, by model and day, against a documented provider export —
  including an explicit "unattributed" line. Open-source equivalent of Vantage's leftover row.
- **Counting once, auditable.** Leaf-span selection, duplicate suppression and an "unpriced"
  bucket, with every exclusion counted in the output. Platforms do this implicitly; a FinOps
  audience needs it explicit.
- **Team attribution from resource attributes** (`service.name`, `k8s.namespace.name`,
  `deployment.environment.name`) via `teams.yaml` — the mapping platform teams already maintain.
- **Gap 4 on top of the same engine** (`spendd diff`) is the most open and the most natural for a
  CLI: an eval run already emits telemetry, so the PR gate needs no new instrumentation.

Risk to name: Vantage's open spec plus CloudZero's OTel endpoint mean the *commercial* window for
gaps 1–2 is closing. The open-source, CI-shaped version is the part that stays defensible.

## Spec check

Facts verified against primary sources on 2026-11-14 (these drive the implementation):

| Topic | Finding | Source |
|---|---|---|
| GenAI semconv location | Moved out of core semconv into `open-telemetry/semantic-conventions-genai`; core v1.45.0 keeps only `deprecated/` stubs | [repo](https://github.com/open-telemetry/semantic-conventions-genai) |
| Version to pin | **No release or tag exists yet.** Pinned by commit `e6658f14c9d9ea0760825f029cb82e7673f48fab` (2026-11-06); manifest `schema_url` = `https://opentelemetry.io/schemas/gen-ai-dev/1.42.0-dev`, stability `development` | `model/manifest.yaml` |
| Span token attributes | `gen_ai.usage.input_tokens` (includes cached), `.output_tokens` (includes reasoning), `.cache_read.input_tokens`, `.cache_write.input_tokens`, `.reasoning.output_tokens` | `docs/registry/attributes/gen-ai.md` |
| Deprecated names | `gen_ai.usage.prompt_tokens`, `gen_ai.usage.completion_tokens`, `gen_ai.system`, `gen_ai.usage.cache_creation.input_tokens` | core semconv v1.45.0 `model/gen-ai/deprecated/` |
| **Token metric changed** | `gen_ai.client.token.usage` (histogram, `gen_ai.token.type`) is **gone from the pinned spec**. Replaced by counters `gen_ai.client.inference.usage.{input_tokens,output_tokens,cache_read.input_tokens,cache_write.input_tokens,reasoning.output_tokens}` split by `gen_ai.token.modality`. `…inference.operation.*` histograms are explicitly *not* for totals | `docs/gen-ai/gen-ai-token-metrics.md` |
| Cumulative parents | `invoke_agent` spans carry `gen_ai.usage.*` totals; `fetch_response` must not report usage | `docs/gen-ai/gen-ai-agent-spans.md` |
| FOCUS | Latest ratified **v1.4** (2026-06-04). v1.5 is a candidate recommendation, not ratified. No AI/token columns in 1.4; custom columns need the `x_` prefix; `Tokens` is a valid count unit | [FOCUS_Spec v1.4](https://github.com/FinOps-Open-Cost-and-Usage-Spec/FOCUS_Spec/tree/v1.4) |
| Best-documented billing export | **Anthropic cost report** (`GET /v1/organizations/cost_report`, `group_by[]=description`): structured `model`, `token_type`, `cost_type`, amount in cents as a decimal string, daily UTC buckets. Marked legacy but supported; the newer Analytics API is beta. OpenAI's Costs API has no model field (model is embedded in a `line_item` string) and its CSV columns are undocumented | [API reference](https://platform.claude.com/docs/en/api/admin-api/usage-cost/get-cost-report) |

Consequence for the brief: it names `gen_ai.client.token.usage` as *the* metric. spendd reads the new
counters first and accepts the old histogram as a deprecated fallback, the same way it treats old
attribute names.

## Gate status

The brief says to stop here for an OK. The kickoff instruction for this run was to proceed
autonomously to an MVP, so work continued on the narrower wedge above — which is the spike scope
as written (analyze + reconcile), minus any claim that ingestion or reconciliation alone is new.
If the verdict above changes the direction, the cheapest pivot point is `PLAN.md`.
