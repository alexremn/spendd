# spendd

AI spend attribution from the telemetry you already emit.

`spendd` reads OpenTelemetry GenAI telemetry (OTLP) and answers: **which team, service and model
spent what on LLM tokens — and how much of the provider invoice is unattributed?**
No proxy in the request path, no SDK, no server, no database.

> Status: spike. Working name. See [LANDSCAPE.md](LANDSCAPE.md) for where this sits next to
> LiteLLM, Langfuse, OpenLIT, OpenCost, Vantage and CloudZero, and [NEXT.md](NEXT.md) for the verdict.

```
$ spendd analyze --teams teams.yaml traces.jsonl
TEAM          SERVICE        MODEL                    TOKEN TYPE      TOKENS  COST (USD)
(unassigned)  lab-notebook   llama-3.3-70b-versatile  input          400,000    unpriced
payments      checkout-api   claude-sonnet-5-5        input           80,000      0.1600
payments      checkout-api   claude-sonnet-5-5        cache_read      80,000      0.0080
...
Unpriced:   460,000 tokens have no price and are NOT in the total
Counted:    7 spans counted · 2 re-delivered spans dropped · 1 agent/aggregate spans skipped · 1 wrapper spans skipped
```

## Try it

Everything runs in Docker; no Go toolchain needed.

```sh
make demo     # the 2-minute tour on synthetic data
make build    # ./bin/spendd for this machine
make check    # gofmt, vet, staticcheck, tests with -race
```

## Commands

```
spendd analyze   [flags] [FILE...]   cost by team, service, model and token type
spendd reconcile [flags] [FILE...]   telemetry cost vs. a provider billing export
spendd version                       version, pinned semantic conventions, price table
```

Shared flags:

| Flag | Default | |
|---|---|---|
| `--source` | `otlp-file` | `otlp-file` (FILE arguments, `-` for stdin) or `otlp-http` (receive for `--duration`) |
| `--teams` | — | `teams.yaml`: resource attributes → team |
| `--prices` | — | price table layered on top of the embedded one |
| `--count-from` | `auto` | `auto`, `spans` or `metrics` |
| `--listen` / `--duration` | `127.0.0.1:4318` / `30s` | for `--source otlp-http` |

`analyze`: `--format table|json|focus-csv`, `--group-by day,team,service,namespace,environment,provider,model,token_type`.
`reconcile`: `--billing FILE`, `--billing-format auto|anthropic-cost-report|csv`, `--format table|json`.

Exit codes: `0` ok, `1` the run failed, `2` the command line was wrong.

## Getting telemetry in

**File** — add a file exporter to the Collector you already run, next to your existing exporters:

```yaml
exporters:
  file/spendd:
    path: /var/lib/otelcol/genai.jsonl
service:
  pipelines:
    traces:  { receivers: [otlp], exporters: [otlp/backend, file/spendd] }
    metrics: { receivers: [otlp], exporters: [otlp/backend, file/spendd] }
```

Then `spendd analyze /var/lib/otelcol/genai.jsonl`. Gzip and multiple files work.

**HTTP** — a bounded capture, not a daemon:

```sh
spendd analyze --source otlp-http --duration 5m --teams teams.yaml
# point an OTLP/HTTP exporter at http://127.0.0.1:4318 (protobuf or JSON, gzip ok)
```

The receiver is unauthenticated and plaintext: anyone who can reach it can add usage to your
result or exhaust its memory. Keep it on loopback (the default) or a network you trust. Requests
are limited to 4 MiB on the wire and 16 MiB decoded; refused requests are counted and reported.

## What it reads — and what it never reads

Pinned to `open-telemetry/semantic-conventions-genai` @ `e6658f14` (`gen-ai-dev/1.42.0-dev`,
Development status). The pin is printed by `spendd version` and recorded in every JSON output.
Deprecated names (`gen_ai.system`, `gen_ai.usage.prompt_tokens`, `gen_ai.usage.completion_tokens`,
`gen_ai.usage.cache_creation.input_tokens`, the `gen_ai.client.token.usage` histogram) are accepted.

**Prompt and completion content is never stored or printed.** Only the values of an allowlist of
attributes are kept from each span or data point ([`internal/source/keys.go`](internal/source/keys.go));
everything else in a decoded payload — other attributes, span events — is discarded without being
read, and log payloads are not decoded at all. Errors never quote input. Tests feed a canary string
through every content-bearing field, every output format and every error path.

## Counting tokens once

Double counting is the usual way these numbers go wrong, so every exclusion is counted and shown.

- Re-delivered spans (same trace and span ID) count once.
- The innermost span is the call: agent, workflow, framework and caller spans that wrap it are
  skipped. An agent span with nothing beneath it is counted — it is the only record.
- The outermost service is charged: when your app calls an instrumented gateway, the row has the
  gateway's provider and model — the accurate ones — and your app's service and team.
- Two calls reporting the same `gen_ai.response.id` count once.
- Application retries that each got a response **are** counted — they were billed.
- Spans *or* metrics per service, never both — also when the two pipelines label the service
  slightly differently. Cumulative counters are converted to deltas, one counter per start time.
- Cache-read, cache-write and reasoning tokens are priced as their own types. Whether a total
  already includes them is taken from the spec unless the data proves otherwise.

What cannot be fixed is flagged instead of guessed:

- spans are often sampled and metrics are not — when a service has both and they disagree by more
  than 5%, or its metrics name a model no span reports, you get a warning with the numbers;
- two instrumentation scopes emitting the same token metric, counters that go backwards, a
  wrapper span that reports more than the calls beneath it, metrics matched to a service only
  because a label is missing, a capture that had to refuse requests.

Details and the reasoning behind each rule: [ARCHITECTURE.md](ARCHITECTURE.md#counting-tokens-once).

## Three words that are easy to mix up

| | |
|---|---|
| **unpriced** | tokens were seen, but the price table has no price for them. Shown loudly, excluded from totals, never zero. |
| **unassigned** | cost was computed, but no rule in `teams.yaml` matches the resource. |
| **unattributed** | the provider billed it, telemetry does not explain it. Only `reconcile` can tell you this. |

## teams.yaml

The format is the one [cardinalityd](https://github.com/alexremn/cardinalityd) reads with
`--teams`: ordered rules, the first match wins.

```yaml
version: 1
default: shared                  # optional: the team of what no rule matches
rules:
  - owner: payments
    match:                       # every key must match; any one pattern of a key is enough
      k8s.namespace.name: ["payments-*", billing]
  - owner: payments              # another rule for the same owner
    match:
      service.name: [checkout-api]
      deployment.environment.name: [prod]
```

Keys: `service.name`, `service.namespace`, `k8s.namespace.name`, `deployment.environment.name`.
`*` matches any run of characters and everything else is literal. A resource that lacks an
attribute never matches a rule on it, not even `*`.

- Without `default`, what no rule matches is shown as team `(unassigned)`. With it, the team
  has that name, and its cost still counts as unassigned. JSON rows carry `unassigned` and the
  CSV `x_Unassigned`, so those rows can be found whatever the team is called.
- A rule on any other key never matches and is reported as a warning: it is a typo, or a metric
  label in a file shared with cardinalityd.

## Prices

The embedded table ([`internal/pricing/prices.yaml`](internal/pricing/prices.yaml)) holds public
list prices with their source and the date they were checked. Override or extend it:

```yaml
version: "acme-2026-11"
currency: USD
unit: per_1m_tokens
models:
  - {provider: groq, model: llama-3.3-70b-versatile, input: 0.59, output: 0.79}
  - {provider: anthropic, model: claude-sonnet-5-5, effective_from: 2026-12-01, input: 1.8, output: 9, cache_read: 0.09, cache_write: 2.25}
```

The latest entry effective on or before the day of usage wins. Costs are exact decimals, not floats.
Known simplifications (cache TTL, long-context and batch tiers) are listed at the top of the table;
`reconcile` is how you find out whether they matter for you.

## Reconciling against the bill

Supported today: the **Anthropic cost report** — the best-documented provider export with a
structured model field.

```sh
curl "https://api.anthropic.com/v1/organizations/cost_report?\
starting_at=2026-11-01T00:00:00Z&ending_at=2026-11-15T00:00:00Z&\
group_by[]=description&limit=31" \
  -H "anthropic-version: 2026-10-21" -H "x-api-key: $ANTHROPIC_ADMIN_KEY" > bill.json

spendd reconcile --billing bill.json --teams teams.yaml genai.jsonl
```

`group_by[]=description` is required: without it the report has no model. Concatenate pages into
one file if `has_more` is true. Any other provider: reshape its export into
`date,provider,model,cost_usd` and pass it as CSV. A CSV covers only the days that have rows; add a
row with an empty model and cost 0 for a day that was billed nothing.

Per model and day you get billed, attributed, **unattributed** and a status
(`matched` within 1%, `under_attributed`, `over_attributed`, `no_telemetry`, `unpriced`,
`not_billed`, `credit`). The headline unattributed total is the sum of the gaps; telemetry that
claims *more* than was billed for one model is reported separately and never hides a gap elsewhere.
Costs that are not token costs (web search, code execution) are listed separately.
Warnings from the analysis — dropped spans, a span/metric mismatch that suggests sampling — are
repeated here, because they are usually the explanation for a gap.

## Outputs

- `table` — for people.
- `json` — `schema_version: spendd/v1alpha1`, full granularity, byte-for-byte deterministic.
- `focus-csv` — [FOCUS](https://focus.finops.org) v1.4 column names plus `x_` columns for
  everything token-specific. It is FOCUS-*style*: costs are list-price estimates (`ListCost`),
  not billed amounts, so it is not a conformant billing dataset.

## Not in the spike

GPU cost collection (interface only in `internal/gpu`), budgets and `spendd diff`, serve mode, UI,
enforcement. Limits worth knowing: metric-only services have no span-level dedupe; spans of one
trace must be in the same run to be related to each other; the bill is joined by exact model name;
OTLP/gRPC is not supported (use OTLP/HTTP or the Collector file exporter).

## License

Apache-2.0. See [LICENSE](LICENSE).
