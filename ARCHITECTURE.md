# ARCHITECTURE

spendd is a stateless CLI: OTLP in, cost statement out. No server, no database, no CGO, no proxy.

```
            ┌────────────┐   ┌──────────┐   ┌───────────┐   ┌────────┐
 OTLP file ─┤            │   │          │   │ pricing   │   │ table  │
            │  source    ├──►│ analyze  ├──►│ + teams   ├──►│ JSON   │
 OTLP/HTTP ─┤ (extract)  │   │ (count   │   │ (rows)    │   │ FOCUS  │
            └────────────┘   │  once)   │   └─────┬─────┘   └────────┘
                             └──────────┘         │
                       billing export ──► reconcile ──► attributed vs unattributed
```

## Layout

| Path | Responsibility | Depends on |
|---|---|---|
| `cmd/spendd` | `main` only: calls `cli.Run`, exits with its code | cli |
| `internal/cli` | flags, subcommands, wiring, exit codes | everything below |
| `internal/source` | read OTLP (file, HTTP), extract an allowlist of attributes into `Batch` | pdata |
| `internal/analyze` | count-once selection, aggregation, pricing, team attribution → `Result` | source, pricing, attribution |
| `internal/pricing` | versioned price table, effective-date lookup, exact money maths | — |
| `internal/attribution` | `teams.yaml` → team for a resource | — |
| `internal/reconcile` | parse a billing export; diff against a `Result` by model and day | analyze, pricing |
| `internal/output` | table, versioned JSON, FOCUS-style CSV | analyze, reconcile |
| `internal/config` | strict YAML loading for user files | — |
| `internal/gpu` | interface only (no collector yet) | — |

Library-first: every package is usable without the CLI. `cardinalityd` was not available when this
was written, so the layout follows the fallback in the brief; `teams.yaml` is isolated in
`internal/attribution` so it can be swapped for the cardinalityd format without touching callers.

## Privacy invariant

**Prompt and completion content is never copied, logged or written.** `source` extracts only the
keys listed in `source/keys.go` from each span or data point; every other span attribute, span
events and links are dropped with the decoded payload. Log payloads are discarded without being
decoded, on both the file and the HTTP path. Decoder errors are replaced by fixed messages because
they can quote payload bytes. A canary test feeds content-bearing fields through every output
format and asserts the canary string never appears.

One exception to "only allowlisted keys", stated precisely: for token *metric* data points, all
attribute keys and values of the point and its resource are hashed into an opaque series
identity. Only the hash is kept; it is never printed. Metric attributes carry no message content.

## Semantic conventions

Pinned: `open-telemetry/semantic-conventions-genai` @ `e6658f14c9d9ea0760825f029cb82e7673f48fab`
(`https://opentelemetry.io/schemas/gen-ai-dev/1.42.0-dev`, Development). The pin is recorded in
every JSON output and in `spendd version`. Upstream has not tagged a release yet; bump the pin in
`source/semconv.go` when it does.

| Meaning | Current name | Deprecated names also accepted |
|---|---|---|
| provider | `gen_ai.provider.name` | `gen_ai.system` (old values `vertex_ai`, `gemini`, `az.ai.inference`, `az.ai.openai` are mapped) |
| input tokens (incl. cached) | `gen_ai.usage.input_tokens` | `gen_ai.usage.prompt_tokens` |
| output tokens (incl. reasoning) | `gen_ai.usage.output_tokens` | `gen_ai.usage.completion_tokens` |
| cache read | `gen_ai.usage.cache_read.input_tokens` | — |
| cache write | `gen_ai.usage.cache_write.input_tokens` | `gen_ai.usage.cache_creation.input_tokens` |
| reasoning | `gen_ai.usage.reasoning.output_tokens` | — |
| environment (resource) | `deployment.environment.name` | `deployment.environment` |

When both a current and a deprecated name are present, the current one wins.

Token metrics, in order of preference:

1. `gen_ai.client.inference.usage.{input_tokens,output_tokens,cache_read.input_tokens,cache_write.input_tokens,reasoning.output_tokens}` — counters, summed across `gen_ai.token.modality`.
2. `gen_ai.client.token.usage` — deprecated histogram, `gen_ai.token.type` = `input` | `output` (histogram sum). No cache or reasoning split.
3. `gen_ai.client.embeddings.operation.input_tokens` — histogram sum; embeddings have no usage counter.

`gen_ai.client.inference.operation.*` histograms are ignored: the spec says they must not be used for totals.

## Counting tokens once

All selection happens in `analyze`, over the whole input, and every exclusion is counted in the output.

**Spans**

1. Drop exact re-deliveries: same `(trace_id, span_id)` → keep one. (Exporter retries.)
2. A span is a *candidate* if it carries any token count > 0.
3. Drop candidates whose `gen_ai.operation.name` is a known non-inference operation
   (`invoke_agent`, `invoke_workflow`, `invoke_runner`, `create_agent`, `execute_tool`, `plan`,
   `retrieval`, `fetch_response`, memory operations). These are cumulative parents or must not
   report usage. Inference operations (`chat`, `generate_content`, `text_completion`,
   `embeddings`, `realtime_inference`), unknown operations and missing operation names stay.
4. Drop *wrappers*: a candidate that has another candidate among its descendants in the same
   trace. Parent links are kept for **all** spans (not only GenAI ones) so a non-GenAI span in
   between does not hide the relationship. This covers framework + SDK double instrumentation.
5. Drop duplicate responses: two remaining spans with the same `(provider, gen_ai.response.id)`
   → keep the earliest.

Application retries are *not* deduplicated: each attempt that reports tokens was billed. Failed
attempts without usage cost nothing.

**Metrics**

- A series is one metric + resource + scope + attribute set (two pods are two series).
- Delta points: re-delivered points (same series, start, time) are dropped, the rest summed.
- Cumulative points: converted to deltas per series; a new start time or a decreasing value is a
  reset. The first observed value is counted in full on its day; if the series started on an
  earlier day (or reports no start) that value may include older usage, and a warning says so.
- Old and new metric generations are never added together: per service and class (inference,
  embeddings), deprecated `gen_ai.client.token.usage` points are ignored when current-generation
  points exist. A service that mixes generations across classes keeps both.
- Metrics cannot be de-duplicated the way spans can: if two instrumentation layers both emit
  token metrics for the same call, both are counted. Prefer spans where they are complete.

**Never both.** `--count-from auto` (default) picks one signal *per service*
(`service.name`, `service.namespace`, `k8s.namespace.name`, environment): spans if the service has
countable spans, otherwise metrics. `spans` / `metrics` force one signal for everything. The signal
used is recorded on every row.

**Sampling cross-check.** Spans are often sampled; metrics are not. In `auto` mode the metrics of
a span-counted service are not counted, but they are compared: if span and metric token totals
differ by more than 5%, a warning names both numbers and suggests `--count-from metrics`.

**Billable token types.** Per the spec, input includes cached tokens and output includes reasoning,
so they are split before pricing:

| Type | Tokens |
|---|---|
| `input` | input − cache_read − cache_write |
| `cache_read` | cache_read |
| `cache_write` | cache_write |
| `output` | output − reasoning |
| `reasoning` | reasoning |

If a subtraction would go negative the instrumentation reported exclusive totals; the total is then
used as-is and a warning is raised. Negative token counts are rejected; sums are overflow-checked.

## Pricing

`pricing/prices.yaml` is embedded and versioned (`version`, `verified_on`, `source` per entry).
`--prices` layers a user table on top (same `provider` + `model` + `effective_from` replaces).

- Lookup key: `(provider, model, day)`. Model = `gen_ai.response.model`, else `gen_ai.request.model`.
  Exact match first, then the model with a trailing date snapshot removed (`-20250929`, `-2025-08-07`).
- Among matching entries the latest `effective_from` ≤ day wins. No `effective_from` = always.
- A token type without a rate is **unpriced**, except `reasoning`, which falls back to `output`
  (providers bill reasoning as output).
- Unknown model or missing rate → loud warning, row has `cost_usd: null` and `unpriced: true`. Never zero.
- Money is `math/big.Rat`: `tokens × USD-per-1M ÷ 1e6`, exact, order-independent, rendered as a decimal string.

Known simplifications (in `prices.yaml` header): cache writes are priced at the shortest TTL,
long-context tiers and batch/priority tiers are not modelled. Reconciliation is what exposes them.

## Attribution

`teams.yaml`:

```yaml
version: 1
teams:
  - name: payments
    match:                      # any matcher (OR); all keys inside one matcher (AND)
      - k8s.namespace.name: "payments-*"
      - service.name: checkout-api
        deployment.environment.name: prod
```

Keys: `service.name`, `service.namespace`, `k8s.namespace.name`, `deployment.environment.name`.
Values are `path.Match` globs. First matching team in file order wins. No match → team `(unassigned)`.

Three different words, three different things:

- **unpriced** — tokens seen, no price for them.
- **unassigned** — cost seen, no team for it.
- **unattributed** — billed by the provider, not explained by telemetry.

## Reconciliation

Input: an Anthropic cost report (`GET /v1/organizations/cost_report?group_by[]=description`, one or
more pages concatenated) or a normalised CSV (`date,provider,model,cost_usd[,token_type]`).

- Billing amounts are cents as decimal strings → USD exactly.
- Only token costs with a model are joined; other cost types (web search, code execution, …) are
  reported as a separate "not token-attributable" line.
- Telemetry is filtered to the billing provider and to the days present in the export.
- Join key: `(day UTC, provider, model)`, compared case-insensitively and otherwise exactly: a
  dated snapshot in telemetry does not join an undated model in the bill, it shows up as a
  `not_billed` / `no_telemetry` pair.
- `unattributed = billed − attributed`. Negative means telemetry claims more than was billed
  (discounted tier, duplicate telemetry, or a stale price).
- Status per row: `matched` (within 1% of billed), `under_attributed`, `over_attributed`,
  `no_telemetry`, `unpriced` (billed, telemetry seen, none of it priced), `not_billed`.
- An export whose last page says `has_more: true` is reconciled as far as it goes, with a warning.
- Analysis warnings are carried into the report.

## Outputs

- **table** — for humans; `--group-by` chooses dimensions.
- **json** — `schema_version: spendd/v1alpha1`, always full granularity, deterministic (no timestamps
  of generation, sorted rows), carries the semconv pin, price table version and counting statistics.
- **focus-csv** — FOCUS **v1.4**-style. Only columns that exist in 1.4; everything token-specific is
  an `x_` column. It is *not* a conformant FOCUS dataset: costs are list-price estimates
  (`ListCost`), not billed amounts.

## GPUs (interface only)

`internal/gpu` defines the shape a collector must produce — GPU-hours allocated vs. used per
resource — so idle GPU cost can be attributed with the same `teams.yaml` and emitted as rows next
to token rows. No implementation in the spike.
