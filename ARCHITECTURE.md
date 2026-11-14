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

Library-first: every package is usable without the CLI. The layout follows the fallback in the
brief, because `cardinalityd` did not exist yet when it was chosen. `internal/attribution` is
cardinalityd's package, copied and not imported: `attribution.go` and `pattern.go` and their tests
are unchanged copies, and `team.go` holds what only spendd needs.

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

## Untrusted input

Telemetry, config and billing files are untrusted, and so is every peer of the HTTP receiver.

- **Receiver** (`--source otlp-http`): a bounded capture, loopback by default, unauthenticated
  and plaintext by design — it says so when bound elsewhere. 4 MiB per request on the wire,
  16 MiB decoded, two requests decoded at a time (the rest wait), 5 million records per capture.
  On a loopback listener the `Host` header must be local (DNS rebinding). Refused requests are
  counted and surface as an `INCOMPLETE` warning in the result.
- **Values**: token counts are bounded per record and sums are overflow-checked; strings are
  clipped to 256 bytes; YAML is decoded strictly (unknown fields are errors).
- **Output**: control, bidi and other format characters are replaced before anything reaches a
  terminal; CSV cells that a spreadsheet could read as a formula are quoted; error messages are
  cleaned the same way and never contain input bytes.
- `make fuzz` exercises the decoders; `make vuln` runs govulncheck.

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

All selection happens in `analyze`, over the whole input, and every exclusion is counted in the
output. The rules are heuristics over telemetry that was not designed for accounting; each one
says what it assumes, and each known way to be wrong produces a warning rather than a silent number.

**Spans**

A *usage span* is a span that reports any token count. A span's *service* is its resource
(`service.name`, `service.namespace`, `k8s.namespace.name`, environment).

One call is often described by several spans: an agent span that sums its turns, a framework span
around an SDK span, an application span around a gateway's span. Two questions are answered
separately — *which span is the record* and *who is charged*:

1. **Re-delivery.** Same `(trace_id, span_id)` again → kept once. Spans without a span ID are invalid.
2. **`fetch_response`** is never counted: retrieving an earlier response is not a billing event.
3. **Ancestry** follows the parent links of *all* spans, so an HTTP span between a framework span
   and an SDK span does not hide the relationship. Malformed cycles are cut deterministically.
4. **The innermost span is the record.** A usage span with another usage span beneath it — in the
   same service or another — is not counted: it repeats the calls it wraps. The innermost span is
   the closest to the provider, so its provider, model, tokens and response ID are the ones
   priced. An agent or tool span with nothing beneath it *is* counted: it is the only record.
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
- lost trace context without response IDs: two spans for one call in different traces are both
  counted.

**Metrics**

- A series is one metric + resource + scope + attribute set (two pods are two series).
- Re-delivered points (same series, start, time and value) are dropped. Delta points are summed.
- Cumulative points: a series is one counter *per start time*, differenced against its own
  previous value. A restart, or two processes that cannot be told apart by their attributes, are
  then separate counters. A value that goes down without a new start time is counted as a
  restart, with a warning: if processes share a series, totals are inflated. A counter with an
  earlier start time appearing after a later one has ended is warned about too.
- The first observed value of a counter is counted in full on its day; if the counter started on
  an earlier day (or reports no start) that value may include older usage, and a warning says so.
- A point is booked on the UTC day just before its timestamp (midnight belongs to the day that ended).
- Old and new metric generations are never added together: per service, provider and class
  (inference, embeddings), deprecated `gen_ai.client.token.usage` points are ignored when
  current-generation points exist.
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

**Cross-check.** Spans are often sampled; metrics are not. In `auto` mode the metrics of a
span-counted service are not counted, but they are compared with that service's own spans:

- input or output totals differ by more than 5% → a warning with both numbers;
- the metrics name provider/models that no span of the service reports → a warning with the
  tokens that are therefore not counted.

A service is compared through its own innermost spans, so a gateway whose calls are charged to
its callers is still checked against its own metrics.

Both suggest `--count-from metrics`. The tool does not switch by itself: it cannot tell sampled
spans from double-emitted metrics.

**Billable token types.** Per the spec, input includes cached tokens and output includes reasoning,
so they are split before pricing:

| Type | Tokens |
|---|---|
| `input` | input − cache_read − cache_write |
| `cache_read` | cache_read |
| `cache_write` | cache_write |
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

`pricing/prices.yaml` is embedded and versioned (`version`, `verified_on`, `source` per entry).
`--prices` layers a user table on top (same `provider` + `model` + `effective_from` replaces).

- Lookup key: `(provider, model, day)`. Model = `gen_ai.response.model`, else `gen_ai.request.model`.
  Exact match first, then the model with a trailing date snapshot removed (`-20250929`, `-2025-08-07`).
- Among matching entries the latest `effective_from` ≤ day wins. No `effective_from` = always.
- A model found only through its undated name is priced, with a warning naming the entry used:
  older snapshots sometimes cost more.
- A token type without a rate is **unpriced**, except `reasoning`, which falls back to `output`
  (providers bill reasoning as output).
- Unknown model or missing rate → loud warning, row has `cost_usd: null` and `unpriced: true`. Never zero.
- Money is `math/big.Rat`: `tokens × USD-per-1M ÷ 1e6`, exact, order-independent, rendered as an
  exact decimal string at whatever precision it needs.

Known simplifications (in `prices.yaml` header): cache writes are priced at the shortest TTL,
long-context tiers and batch/priority tiers are not modelled. Reconciliation is what exposes them.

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
- The file is limited to 1 MiB and 10,000 rules, and YAML aliases are refused.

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
- Scope: the provider-days the export covers. The cost report covers `anthropic` on every daily
  bucket, also empty ones; a CSV covers exactly the provider and date pairs that have a row (a
  row with an empty model and cost 0 marks one as covered). Telemetry outside the scope is
  totalled as "out of scope", not reconciled.
- Join key: `(day UTC, provider, model)`, compared case-insensitively and otherwise exactly: a
  dated snapshot in telemetry does not join an undated model in the bill, it shows up as a
  `not_billed` / `no_telemetry` pair.
- Per row `billed` is the net of the bill's lines for that model and day, and
  `unattributed = billed − attributed`, signed. Negative means telemetry claims more than was
  billed (a credit or discounted tier, duplicate telemetry, or a stale price).
- Totals do not net: **unattributed** is the sum of the positive gaps, **over-attributed** the sum
  of the negative ones, and coverage is the share of the bill telemetry explains (never above 100%).
- Status per row: `matched` (within 1% of billed), `under_attributed`, `over_attributed`,
  `no_telemetry`, `unpriced` (billed, telemetry seen, none of it priced), `not_billed`,
  `credit` (net billed amount is negative). Credits are totalled separately and kept out of
  billed, attributed and both gap totals, so a refund cannot lower coverage.
- An export whose last page says `has_more: true` is reconciled as far as it goes, with a warning.
- Analysis warnings are carried into the report: a sampling mismatch or dropped spans are usually
  the explanation for a gap.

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
