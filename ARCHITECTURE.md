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
| `internal/config` | loading user files; errors carry line numbers, never file content | attribution, pricing |
| `internal/glob`, `internal/strictyaml` | `teams.yaml` patterns; strict YAML (no aliases, one document) | — |
| `internal/gpu` | interface only (no collector yet) | — |

Library-first: every package is usable without the CLI. The layout was chosen before
`cardinalityd` existed. `internal/attribution`,
`internal/glob` and `internal/strictyaml` are cardinalityd's packages at release `v0.2.1`, copied
and not imported. `glob` and `strictyaml` are unchanged; `attribution.go` differs only where it
used cardinalityd-only packages, and `team.go` lists those differences and holds what only spendd
needs.

Two dependencies besides the standard library, both direct:

| Module | Why |
|---|---|
| `go.opentelemetry.io/collector/pdata` | The Collector's own OTLP decoder for protobuf and JSON (hex trace IDs, int64 as strings, every value type). Decoding OTLP by hand is where a cost tool goes quietly wrong. |
| `go.yaml.in/yaml/v3` | `teams.yaml` and price tables, through `internal/strictyaml` (one document, no aliases, unknown keys refused). The maintained fork of `gopkg.in/yaml.v3`, which cardinalityd uses too. |

## Privacy invariant

**Prompt and completion content is never copied, logged or written.** `source` extracts only the
keys listed in `source/keys.go` from each span or data point; every other span attribute, span
events and links are dropped with the decoded payload. Log payloads are discarded without any of
their values being decoded or copied: the HTTP path does not parse them, and the file path only
checks their JSON syntax while skipping them. Decoder errors are replaced by fixed messages because
they can quote payload bytes. A canary test feeds content-bearing fields through every output
format and asserts the canary string never appears.

One exception to "only allowlisted keys", stated precisely: for token *metric* data points, all
attribute keys and values of the point and its resource are hashed into an opaque series
identity. Only the hash is kept; it is never printed. Metric attributes carry no message content.

## Untrusted input

Telemetry, config and billing files are untrusted, and so is every peer of the HTTP receiver.

- **Receiver** (`--source otlp-http`): a bounded capture, loopback by default, unauthenticated
  and plaintext by design — it says so when bound elsewhere. 4 MiB per request on the wire,
  16 MiB decoded. A body is read as sent before it waits for one of two decode slots, so a
  stalled sender cannot hold a slot; at most 16 bodies are read at once (about 90 MiB),
  whatever the number of connections. 1 million records per capture (at most about 2.3 GB held); a
  request that would exceed it is refused whole. `Content-Encoding` `gzip`, `x-gzip` and
  `identity` are accepted in any case. On a loopback listener the `Host` header must be local
  (DNS rebinding). Refused trace and metric requests — capture full, too large, unsupported type
  or encoding, malformed, unreadable, or abandoned while waiting — are counted and surface as an
  `INCOMPLETE` warning in the result.
- **Files** (`--source otlp-file`): each request is limited to 16 MiB decoded, gzip included, so a
  small compressed file cannot inflate without bound. A request cut off at the end of a file is
  skipped with an `INCOMPLETE` warning; malformed JSON anywhere else is an error. Files without
  any request are skipped with a warning; it is an error when no file holds one.
- **Values**: token counts are bounded per record and sums are overflow-checked; strings are
  clipped to 256 bytes; YAML is decoded strictly (unknown fields are errors).
- **Output**: control, bidi and other format characters are replaced before anything reaches a
  terminal; CSV cells that a spreadsheet could read as a formula are quoted; error messages are
  cleaned the same way. Errors never quote telemetry; errors about `teams.yaml` and price files
  carry only fixed text and line numbers; billing errors quote at most 40 bytes of a value, escaped.
- `make fuzz` exercises the decoders; `make vuln` runs govulncheck.

## Semantic conventions

Pinned: `open-telemetry/semantic-conventions-genai` @ `e6658f14c9d9ea0760825f029cb82e7673f48fab`
(`https://opentelemetry.io/schemas/gen-ai-dev/1.42.0-dev`, Development). The pin is recorded in
every JSON output and in `spendd version`. Upstream has not tagged a release yet; bump the pin in
`internal/source/types.go` when it does.

| Meaning | Current name | Deprecated names also accepted |
|---|---|---|
| provider | `gen_ai.provider.name` | `gen_ai.system` (old values `vertex_ai`, `gemini`, `az.ai.inference`, `az.ai.openai` are mapped) |
| input tokens (incl. cached) | `gen_ai.usage.input_tokens` | `gen_ai.usage.prompt_tokens` |
| output tokens (incl. reasoning) | `gen_ai.usage.output_tokens` | `gen_ai.usage.completion_tokens` |
| cache read | `gen_ai.usage.cache_read.input_tokens` | `gen_ai.usage.cache_read_input_tokens` (OpenLLMetry) |
| cache write | `gen_ai.usage.cache_write.input_tokens` | `gen_ai.usage.cache_creation.input_tokens`, `gen_ai.usage.cache_creation_input_tokens` (OpenLLMetry) |
| of which 1-hour cache writes | `gen_ai.usage.input_tokens.cache_write_1h` (OpenRouter's), `anthropic.usage.cache_creation.ephemeral_1h_input_tokens` (the Anthropic SDK's); semconv has none | — |
| reasoning | `gen_ai.usage.reasoning.output_tokens` | — |
| environment (resource) | `deployment.environment.name` | `deployment.environment` |

When both a current and a deprecated name are present, the current one wins.

Token metrics, in order of preference:

1. `gen_ai.client.inference.usage.{input_tokens,output_tokens,cache_read.input_tokens,cache_write.input_tokens,reasoning.output_tokens}` — counters, summed across `gen_ai.token.modality`.
2. `gen_ai.client.token.usage` — deprecated histogram, `gen_ai.token.type` = `input` | `output` (histogram sum). No cache or reasoning split.
3. `gen_ai.client.embeddings.operation.input_tokens` — histogram sum; embeddings have no usage counter.

`gen_ai.client.inference.operation.*` histograms are ignored: the spec says they must not be used for totals.

## Counting tokens once

All selection happens in `analyze`, over the whole input, and every exclusion is counted in the
output. The rules are heuristics over telemetry that was not designed for accounting; each one
says what it assumes, and each known way to be wrong produces a warning rather than a silent number.

**Spans**

A *usage span* is a span that reports any token count. A span's *service* is its resource
(`service.name`, `service.namespace`, `k8s.namespace.name`, environment).

One call is often described by several spans: an agent span that sums its turns, a framework span
around an SDK span, an application span around a gateway's span. Two questions are answered
separately — *which span is the record* and *who is charged*:

1. **Re-delivery.** Same `(trace_id, span_id)` again → kept once. Copies that disagree keep the one
   reporting the most tokens (ties broken by every other field), whatever the input order, with a
   warning. Spans without a span ID are invalid.
2. **`fetch_response`** is never counted: retrieving an earlier response is not a billing event.
3. **Ancestry** follows the parent links of *all* spans, so an HTTP span between a framework span
   and an SDK span does not hide the relationship. Malformed cycles are cut deterministically.
4. **The innermost span is the record.** A usage span with another usage span beneath it — in the
   same service or another — is not counted: it repeats the calls it wraps. The innermost span is
   the closest to the provider, so its provider, model, tokens and response ID are the ones
   priced. An agent or tool span with nothing beneath it *is* counted: it is the only record.
   When the innermost span names no provider (LiteLLM sends an empty `gen_ai.system`), it takes
   the provider of the nearest usage span around it that names one, never across an agent's
   span, which sums several calls, or else that of another span with the same response ID. Cache
   counts it lacks, or sends as 0 (LiteLLM's default integration has them only inside a text
   attribute that spendd does not read), are taken from a span around it that wraps this one call, or from a duplicate response (rule 6),
   when the input it reports is the other span's with the cached tokens in it. A gateway without
   an instrumented caller has nothing to take them from: its cached tokens are priced as plain
   input, which only the cost check can show, where the gateway reports its own cost. (LiteLLM
   alone names no provider either, so its calls are unpriced, with a warning.)
5. **The outermost service is charged.** The counted record is attributed to the service of the
   outermost usage span above it. When an application calls an instrumented gateway, the row
   carries the gateway's provider and model and the application's service and team: the caller
   spent the money, and a shared gateway must not absorb every team's cost. If only the gateway
   reports usage, it is charged.
6. **One response, one bill.** Counted spans with the same `(provider, gen_ai.response.id)` count
   once; the earliest to end is kept. If trace context was lost between an application and its
   gateway, both report the response in separate traces: a duplicate from another service that
   encloses the kept span in time is its caller and is charged (the widest, if several). A
   caller known from the trace itself is never overridden.

Application retries are *not* de-duplicated: each attempt that reports tokens was billed.

What these rules cannot know, and say instead:

- an outer span reports more tokens than the calls counted beneath it → an inner call is missing
  its usage, or the outer span has usage of its own (a hosted agent that also calls a traced
  tool). A warning gives the size of the gap; only the inner calls are counted. Totals are
  compared in full, so a spec-following caller above a gateway that reports cache tokens
  separately is not mistaken for a gap;
- an outer span reports more cached tokens than the calls counted beneath it, while the totals
  agree → the calls' own spans do not say which tokens were cached, and those are priced as plain
  input. A warning gives the size;
- lost trace context without response IDs: two spans for one call in different traces are both
  counted.

**Metrics**

- A series is one metric + resource + scope + attribute set (two pods are two series).
- Re-delivered points (same series, start, time and value) are dropped, with a warning: if
  several processes share a series, those were their own usage and totals are undercounted.
  Delta points are summed.
- Cumulative points: a series is one counter *per start time*, differenced against its own
  previous value. A restart, or two processes that cannot be told apart by their attributes, are
  then separate counters. A value that goes down without a new start time is counted as a
  restart, with a warning: if processes share a series, totals are inflated. A counter with an
  earlier start time appearing after a later one has ended is warned about too.
- Several values at one instant are processes sharing a counter: each value continues the value
  of the same rank (smallest to largest) at the counter's previous instant, and one without a
  counterpart counts in full; a warning says so. This is exact while the same processes report
  at every instant. When their number changes (a missed export, a process that stops or starts)
  totals are inflated, and a second warning counts those changes. Counters without a start time are warned about:
  a restart is then noticed only when the value goes down.
- The first observed value of a counter is counted in full on its day; if the counter started on
  an earlier day (or reports no start) that value may include older usage, and a warning says so.
- A point or span is booked on the UTC day just before its timestamp or end time (midnight
  belongs to the day that ended).
- Old and new metric generations are never added together: per service, provider, class
  (inference, embeddings) and token kind, deprecated `gen_ai.client.token.usage` points are
  ignored where current-generation points report the same kind.
- Metrics cannot be de-duplicated the way spans can: if two instrumentation scopes both emit
  token metrics for the same call, both are counted. A warning names the scopes when one service
  reports the same model from more than one.

**Never both.** `--count-from auto` (default) picks one signal *per service*: spans if the service
reports usage on spans at all, otherwise metrics. `spans` / `metrics` force one signal for
everything. The signal used is recorded on every row. Attribution to a caller needs spans:
with `metrics` forced, a gateway's usage stays on the gateway.

"Same service" is matched leniently on purpose: equal `service.name`, and no *conflicting*
namespace or environment — an attribute missing on one signal is not a conflict. Trace and metric
pipelines often enrich resources differently, and treating `{checkout, prod}` and `{checkout}` as
two services would count every call twice. The price of leniency is that an unlabelled
deployment can be mistaken for a labelled one, so every match that rests on a missing attribute
is reported. A service whose only usage spans are `fetch_response` does not count as reporting
usage on spans.

**Cross-check.** Spans are often sampled; metrics are not. In `auto` and `spans` mode the metrics of
a span-counted service are not counted, but they are compared with that service's own spans:

- input or output totals differ by more than 5% → a warning with both numbers. Metrics may
  leave cached tokens out of input, or reasoning out of output, where the spans of the same
  instrumentation include them, so a metric total that matches the span total either way
  passes. A sampled service still shows: its output differs whatever its cache share;
- the metrics name provider/models that no span of the service reports → a warning with the
  tokens that are therefore not counted. Providers and models are compared case-insensitively;
  metrics that name no provider (LiteLLM's) are traced by any span of the model.

A service is compared through its own innermost spans, so a gateway whose calls are charged to
its callers is still checked against its own metrics. A response the service reports on two
spans (a framework's and the SDK's, even in separate traces) is compared once.

With `spans` forced, a deployment that reports tokens only in metrics is left
out, and a warning names it.

The first two suggest `--count-from metrics`. The tool does not switch by itself: it cannot tell sampled
spans from double-emitted metrics.

**Billable token types.** Per the spec, input includes cached tokens and output includes reasoning,
so they are split before pricing:

| Type | Tokens |
|---|---|
| `input` | input − cache_read − cache_write |
| `cache_read` | cache_read |
| `cache_write` | cache_write − cache_write_1h |
| `cache_write_1h` | cache_write_1h (Anthropic's 1-hour cache, priced at its own rate) |
| `output` | output − reasoning |
| `reasoning` | reasoning |

Not everyone follows the spec: Anthropic's API reports input without cache, Gemini's reports
output without thoughts, and instrumentation passes both through. The convention is therefore
inferred per *emitter* (resource + instrumentation scope) and provider: a record whose subset is
larger than its total proves that this emitter reports the subset separately, and its totals are
then never reduced by that subset — also for records where it would fit. Every usage span is
evidence, counted or not, and so are metric records. An emitter that reports cache reads
separately is taken to do the same for cache writes. Without evidence the spec is assumed; a
warning lists the services where it was not. The residual error is bounded: an emitter that
deviates but never shows it has subsets that always fit inside its totals.

Limits: one span may claim at most 10^12 tokens and one metric point 10^15; larger values are
dropped as invalid. Sums are overflow-checked. Strings kept from telemetry are clipped to 256 bytes.

## Pricing

`pricing/prices.yaml` is embedded and versioned: `version` and `verified_on` for the table, `source` per entry.
`--prices` layers a user table on top: an undated user entry replaces every embedded entry of that
provider and model; a dated one replaces the embedded entry with the same `effective_from`. A
table needs at least one model and a non-blank version; rates above 10,000 USD per 1M tokens,
YAML aliases and a second YAML document are refused.

- Lookup key: `(provider, model, day)`. Model = `gen_ai.response.model`, else `gen_ai.request.model`.
  Exact match first, then the model with a trailing date snapshot removed (`-20250929`,
  `-2025-08-07`, Vertex `@20250929`; only dates from 2000 on).
- Among matching entries the latest `effective_from` ≤ day wins. No `effective_from` = always.
- A model found only through its undated name is priced, with a warning naming the entry used:
  older snapshots sometimes cost more.
- A token type without a rate is **unpriced**, except `reasoning`, which falls back to `output`
  (providers bill reasoning as output).
- Unknown model or missing rate → loud warning, row has `cost_usd: null` and `unpriced: true`. Never zero.
- Cost check: a counted span that reports its own cost (`gen_ai.usage.total_cost`, OpenRouter
  Broadcast's charge, or `gen_ai.cost.input_cost` plus `gen_ai.cost.output_cost`, LiteLLM's price
  of the tokens) is priced on its own, with the same token split and entry as the totals, and
  compared with that cost. More than 0.1% off is a difference, warned per provider and model.
  LiteLLM's price is before its discounts, so negotiated rates in `--prices` differ from it. The
  check tests the price table; it never changes the totals.
- Money is `math/big.Rat`: `tokens × USD-per-1M ÷ 1e6`, exact, order-independent, rendered as an
  exact decimal string at whatever precision it needs; a fraction that does not terminate (a
  unit price, a ratio) is rounded to 18 places.

Known simplifications (in `prices.yaml` header): cache writes are priced at the shortest TTL unless
telemetry counts the 1-hour ones apart; long-context tiers and batch/priority tiers are not
modelled. Reconciliation is what exposes them.
For long prompts there is also a warning: an entry's `long_context_over` is the prompt size above
which its rates are too low, checked for each call counted from spans. An agent's span is not
checked: its tokens may be the sum of several calls.

## Attribution

`teams.yaml`:

```yaml
version: 1
default: shared                 # optional
rules:
  - owner: payments
    match:                      # every key must match; any one pattern of a key is enough
      k8s.namespace.name: ["payments-*", billing]
  - owner: payments
    match:
      service.name: [checkout-api]
      deployment.environment.name: [prod]
```

This is cardinalityd's format, so one file can serve both tools. The first matching rule in file
order wins. `*` matches any run of bytes and every other byte is literal. An absent attribute
never matches, not even `*`.

- Keys: `service.name`, `service.namespace`, `k8s.namespace.name`, `deployment.environment.name`.
  A rule on any other key can never match. It is a warning and not an error, so that a file whose
  other rules use cardinalityd's metric labels still loads.
- No match → the team is `default`, or `(unassigned)` when that is missing or blank. Either way
  the row is flagged as unassigned, and that flag, not the team name, is what the unassigned total
  sums. A rule may therefore name the same owner as `default` without its cost becoming
  unassigned. A rule whose owner is `(unassigned)` leaves what it matches unassigned. The flag is
  `unassigned` on JSON rows and `x_Unassigned` in the CSV.
- The file is limited to 1 MiB and 10,000 rules; YAML aliases, a second YAML document and owner
  names over 1,024 bytes are refused.

Three different words, three different things:

- **unpriced** — tokens seen, no price for them.
- **unassigned** — cost seen, no team for it.
- **unattributed** — billed by the provider, not explained by telemetry.

## Reconciliation

Input: an Anthropic cost report (`GET /v1/organizations/cost_report?group_by[]=description`), an
Anthropic analytics cost response (`GET /v1/organizations/analytics/cost`, daily, grouped by model
and cost type), each as one or more pages concatenated, or a normalised CSV
(`date,provider,model,cost_usd[,token_type]`). Of the two JSON formats, only the analytics one has
`data_refreshed_at`, which is how they are told apart.

- Billing amounts are cents as decimal strings → USD exactly.
- Only token costs with a model are joined; other cost types (web search, code execution, …) are
  reported as a separate "not token-attributable" line.
- Scope: the provider-days the export covers. The cost report covers `anthropic` on every daily
  bucket, also empty ones; a CSV covers exactly the provider and date pairs that have a row (a
  row with an empty model and cost 0 marks one as covered); an analytics response does not name its
  range, so it covers `anthropic` on the days that have a row. A UTF-8 BOM is stripped before the
  format is detected. CSV rows identical to an earlier row are summed, with a warning. Telemetry outside the scope is
  totalled as "out of scope", not reconciled.
- Join key: `(day UTC, provider, model)`, compared case-insensitively and otherwise exactly: a
  dated snapshot in telemetry does not join an undated model in the bill, it shows up as a
  `not_billed` / `no_telemetry` pair.
- Per row `billed` is the net of the bill's lines for that model and day, and
  `unattributed = billed − attributed`, signed. Negative means telemetry claims more than was
  billed (a credit or discounted tier, duplicate telemetry, or a stale price).
- Totals do not net: **unattributed** is the sum of the positive gaps, **over-attributed** the sum
  of the negative ones, and coverage is the share of the bill telemetry explains (the headline
  never exceeds 100%; one row's can, when that row is over-attributed).
- Status per row: `matched` (within 1% of billed), `partially_unpriced` (within 1%, but some of
  its tokens have no price), `under_attributed`, `over_attributed`, `no_telemetry`, `unpriced`
  (billed, telemetry seen, none of it priced), `not_billed`, `credit` (net billed amount is
  negative). A key without telemetry whose bill lines all cost zero gets no row; lines that net
  to zero keep theirs. Credits are totalled
  separately and kept out of billed, attributed and both gap totals, so a refund cannot lower
  coverage; telemetry on a credit row is totalled as `credit_attributed_usd`, with a warning.
- An export whose last page says `has_more: true` is reconciled as far as it goes, with a warning.
- The analytics format is joined on `amount`, what is charged after discounts. When that differs
  from `list_amount` for token costs, a warning gives both totals: attributed cost is at list price,
  so a discount looks like over-attribution. A second warning says when the bill's data
  (`data_refreshed_at`) runs to less than 24 hours after its last day: late calls may be missing. The same day and group twice is an error, like a repeated day in a cost
  report.
- Analysis warnings are carried into the report: a sampling mismatch or dropped spans are usually
  the explanation for a gap.

## Outputs

- **table** — for humans; `--group-by` chooses dimensions.
- **json** — `schema_version: spendd/v1alpha1`, always full granularity, deterministic (no timestamps
  of generation, sorted rows), carries the semconv pin, price table version and counting statistics.
  While the version is `v1alpha1`, fields may be added in any release; renaming or removing a
  field, or changing its meaning, needs a new `schema_version`.
- **focus-csv** — FOCUS **v1.4**-style. Only columns that exist in 1.4; everything token-specific is
  an `x_` column. It is *not* a conformant FOCUS dataset: costs are list-price estimates
  (`ListCost`), not billed amounts, and the columns FOCUS requires of billing data (`BilledCost`,
  `EffectiveCost`, `BillingAccountId`, `BillingPeriodStart`, …) are absent. Warnings go to stderr.

## GPUs (interface only)

`internal/gpu` defines the shape a collector must produce — GPU-hours allocated vs. used per
resource — so idle GPU cost can be attributed with the same `teams.yaml` and emitted as rows next
to token rows. No implementation in the spike.
