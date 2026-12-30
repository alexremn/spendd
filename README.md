# spendd

[![release](https://img.shields.io/github/v/release/alexremn/spendd?sort=semver&color=blue)](https://github.com/alexremn/spendd/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/alexremn/spendd.svg)](https://pkg.go.dev/github.com/alexremn/spendd)
[![License](https://img.shields.io/github/license/alexremn/spendd)](LICENSE)

AI spend attribution from the telemetry you already emit.

`spendd` reads OpenTelemetry GenAI telemetry (OTLP) and answers: **which team, service and model
spent what on LLM tokens — and how much of the provider invoice is unattributed?**
No proxy in the request path, no SDK, no server, no database.

> **Status: early (0.x).** Tested on synthetic fixtures, fuzzed and reviewed, and checked against
> two real bills. OpenRouter: `spendd reconcile` matched every row, and every call's price matched
> OpenRouter's own charge. Anthropic: in a [validation lab](docs/VALIDATION.md), six services sent
> synthetic traffic, and the bill's daily totals for each model matched our own record of the
> calls. Counting from spans, `spendd` matched that record for the five services that exported all
> their spans. The sixth kept only 10% of its traces, so its cost came out far too low; `spendd`
> warned about it. Not yet run on production telemetry. Treat totals as estimates until you have
> compared them with your own bill, which is what `spendd reconcile` is for. Where this sits next to
> LiteLLM, Langfuse, OpenLIT, OpenCost, Vantage and CloudZero:
> [docs/design/landscape.md](docs/design/landscape.md); what comes next:
> [docs/design/spike-result.md](docs/design/spike-result.md).

```
$ spendd analyze --teams teams.yaml traces.jsonl
TEAM          SERVICE        MODEL                    TOKEN TYPE      TOKENS  COST (USD)
(unassigned)  lab-notebook   llama-3.3-70b-versatile  input          400,000    unpriced
(unassigned)  lab-notebook   llama-3.3-70b-versatile  output          60,000    unpriced
payments      checkout-api   claude-sonnet-5-5        input           80,000      0.1600
payments      checkout-api   claude-sonnet-5-5        cache_read      80,000      0.0080
payments      checkout-api   claude-sonnet-5-5        cache_write     10,000      0.0250
...
Unpriced:   460,000 tokens have no price and are NOT in the total
Counted:    7 spans counted · 2 re-delivered spans dropped · 1 agent/aggregate spans skipped · 1 wrapper spans skipped · 1 records used deprecated names
```

![spendd analyze by team, then reconcile against an Anthropic cost report](docs/demo.gif)

## Install

### Homebrew

macOS and Linux:

```sh
brew install alexremn/tap/spendd
```

### Binaries

Download the archive for your platform from the
[releases page](https://github.com/alexremn/spendd/releases) — linux and darwin on amd64 and
arm64 as `.tar.gz`, windows/amd64 as `.zip` — with `checksums.txt`, then verify and unpack:

```sh
VERSION=0.1.8   # the release you downloaded
sha256sum --ignore-missing -c checksums.txt   # macOS: shasum -a 256 --ignore-missing -c checksums.txt
tar -xzf spendd_${VERSION}_linux_amd64.tar.gz
./spendd --version
```

From v0.1.1, each archive also has a build provenance attestation, which shows it was built by
this repository's release workflow from the tagged commit. With the
[GitHub CLI](https://cli.github.com/):

```sh
gh attestation verify spendd_${VERSION}_linux_amd64.tar.gz --repo alexremn/spendd
```

Each archive holds `spendd` (`spendd.exe` on Windows), `LICENSE`, `NOTICE` and `README.md`. The
archives are reproducible: `make dist VERSION=vX.Y.Z` on the same commit gives byte-identical
files.

### Container image

Distroless and non-root, for linux/amd64 and linux/arm64:

```sh
docker run --rm -v "$PWD":/data -w /data ghcr.io/alexremn/spendd:latest analyze traces.jsonl
```

### From source

`go install github.com/alexremn/spendd/cmd/spendd@latest` reports the module version; a plain
`go build` reports `dev`.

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
spendd version | --version           version, pinned semantic conventions, price table
spendd help COMMAND                  flags of one command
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
`reconcile`: `--billing FILE`, `--billing-format auto|anthropic-cost-report|anthropic-analytics-cost|csv`, `--format table|json`.

Flags may come before or after FILE arguments; `--` ends the flags (`-` is stdin).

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

Then `spendd analyze /var/lib/otelcol/genai.jsonl`. Gzip and multiple files work; the exporter's
default JSON format is required (not `format: proto`, not `compression: zstd`). Each request in a
file may be up to 16 MiB decoded. A request cut off at the end of a file that is still being
written is skipped with an `INCOMPLETE` warning, and empty files are skipped with a warning; it is
an error only when no file holds a request.

That file holds everything your services send, prompts included if they record them. To capture from
a Kubernetes cluster without storing any, see
[examples/kubernetes-capture](examples/kubernetes-capture/README.md).

**HTTP** — a bounded capture, not a daemon:

```sh
spendd analyze --source otlp-http --duration 5m --teams teams.yaml
# point an OTLP/HTTP exporter at http://127.0.0.1:4318 (protobuf or JSON, gzip or uncompressed)
```

The receiver is unauthenticated and plaintext: anyone who can reach it can add usage to your
result or exhaust its memory. Keep it on loopback (the default) or a network you trust. Requests
are limited to 4 MiB on the wire and 16 MiB decoded, and a capture to 1 million records; refused
requests are counted and reported.

## What it reads — and what it never reads

Pinned to `open-telemetry/semantic-conventions-genai` @ `e6658f14` (`gen-ai-dev/1.42.0-dev`,
Development status). The pin is printed by `spendd version` and recorded in every JSON output.
Deprecated names (`gen_ai.system`, `gen_ai.usage.prompt_tokens`, `gen_ai.usage.completion_tokens`,
`gen_ai.usage.cache_creation.input_tokens`, OpenLLMetry's `gen_ai.usage.cache_read_input_tokens`
and `gen_ai.usage.cache_creation_input_tokens`, the `gen_ai.client.token.usage` histogram, the
`deployment.environment` resource attribute) are accepted.

**Prompt and completion content is never stored or printed.** Only the values of an allowlist of
attributes are kept from each span or data point ([`internal/source/keys.go`](internal/source/keys.go));
everything else in a decoded payload — other attributes, span events — is discarded without being
read, and no value of a log payload is decoded or kept. Errors never quote telemetry; errors about
`teams.yaml` and price files give only line numbers, and billing errors quote at most 40 bytes of
the offending value, escaped. Tests feed a canary string through every content-bearing field,
every output format and every error path.

## Counting tokens once

Double counting is the usual way these numbers go wrong, so every exclusion is counted and shown.

- Re-delivered spans (same trace and span ID) count once. If the copies disagree, the one reporting
  the most tokens is kept, whatever the order of the input, with a warning.
- The innermost span is the call: agent, workflow, framework and caller spans that wrap it are
  skipped. An agent span with nothing beneath it is counted — it is the only record.
- The outermost service is charged: when your app calls an instrumented gateway, the row has the
  gateway's provider and model — the accurate ones — and your app's service and team. Cache
  counts the gateway's span lacks (LiteLLM's does) are taken from your app's span of the same
  call. If your app is not instrumented, a gateway's cached tokens can only be priced as plain
  input. LiteLLM's calls are then unpriced instead, because its span names no provider (with its
  default OpenTelemetry integration).
- Two calls reporting the same `gen_ai.response.id` count once.
- Application retries that each got a response **are** counted — they were billed.
- Spans *or* metrics per service, never both — also when the two pipelines label the service
  slightly differently. Cumulative counters are converted to deltas, one counter per start time.
  A span or metric point is booked on the UTC day before its end time or timestamp, so midnight
  belongs to the day that ended.
- Cache-read, cache-write and reasoning tokens are priced as their own types. Whether a total
  already includes them is taken from the spec unless the data proves otherwise.

What cannot be fixed is flagged instead of guessed:

- spans are often sampled and metrics are not — when a service has both and they disagree by more
  than 5%, or its metrics name a model no span reports, you get a warning with the numbers;
- two instrumentation scopes emitting the same token metric, counters that go backwards, a
  wrapper span that reports more than the calls beneath it, metrics matched to a service only
  because a label is missing, a capture that had to refuse requests or a file cut off mid-write;
- processes that cannot be told apart sharing one metric series: identical points dropped as
  re-deliveries, different cumulative values at the same instant, cumulative counters without a
  start time. Each is a warning that asks for an attribute such as `service.instance.id`.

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
- YAML aliases, a second YAML document and owner names over 1,024 bytes are refused, as in
  cardinalityd.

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

The latest entry effective on or before the day of usage wins. An undated entry in your file
replaces every embedded entry for that provider and model; a dated one replaces only the embedded
entry with the same `effective_from`. A rate your entry leaves out is not taken from the embedded
one: those tokens are reported as unpriced. The same goes for `long_context_over`, the prompt size
in tokens above which `spendd` warns that the price is too low: without it there is no warning. A
model without its own entry is priced from the same name without a trailing date snapshot
(`-20250929`, `-2025-08-07`, Vertex `@20250929`), with a warning.
A table needs at least one model and a version; rates above 10,000 USD per 1M tokens, YAML aliases
and a second YAML document are refused. Costs are exact decimals, not floats.
Known simplifications (cache TTL, long-context and batch tiers) are listed at the top of the table.
Claude Haiku 5.5 and most OpenAI models cost more for long prompts: `spendd` uses the lower price
and, when it counts from spans, warns with the number of such calls; `reconcile` is how you find
out whether they matter for you. Only first-party `anthropic` and
`openai` prices are embedded: the same models served through Bedrock, Vertex AI or Azure report
another provider and are unpriced until you add them with `--prices`. So does Strands Agents, which
names itself (`strands-agents`) as the provider: add entries under that name, unless the model
SDK's own tracing is on, in which case its spans are counted.

## Reconciling against the bill

Supported today: Anthropic's two cost APIs, told apart automatically. Both need an Admin API key.

The **cost report** has whole UTC days that have ended:

```sh
curl "https://api.anthropic.com/v1/organizations/cost_report?\
starting_at=2026-11-01T00:00:00Z&ending_at=2026-11-15T00:00:00Z&\
group_by[]=description&limit=31" \
  -H "anthropic-version: 2026-10-21" -H "x-api-key: $ANTHROPIC_ADMIN_KEY" > bill.json

spendd reconcile --billing bill.json --teams teams.yaml genai.jsonl
```

`group_by[]=description` is required: without it the report has no model.

The **Usage and Cost Analytics API** (beta) also has the current day, usually a few hours behind,
and the list price next to the billed amount, so `spendd` can say when a gap is your discount:

```sh
curl "https://api.anthropic.com/v1/organizations/analytics/cost?\
starting_at=2026-11-01T00:00:00Z&ending_at=2026-11-15T00:00:00Z&time_bucket_width=1d&\
group_by[]=model&group_by[]=cost_type&group_by[]=token_type&limit=1000" \
  -H "anthropic-version: 2023-06-01" -H "anthropic-beta: analytics-usage-cost-2026-08-24" \
  -H "x-api-key: $ANTHROPIC_ADMIN_KEY" > bill.json
```

Daily buckets and grouping by `model` and `cost_type` are required. It covers only the days that
have rows. A day's last calls can take up to 24 hours to appear; `reconcile` warns while the last
day may still change.

For both, concatenate pages into one file if `has_more` is true. Any other provider: reshape its export into
`date,provider,model,cost_usd` and pass it as CSV. A CSV covers only the days that have rows; add a
row with an empty model and cost 0 for a day that was billed nothing. A UTF-8 BOM is accepted.
Rows identical to an earlier one are summed, with a warning: check that the export was not
concatenated twice.

OpenRouter: [docs/openrouter.md](docs/openrouter.md) walks through capturing its Broadcast traces,
pricing its model names and turning its activity API into that CSV.

Per model and day you get billed, attributed, **unattributed** and a status
(`matched` within 1%, `partially_unpriced` within 1% but with unpriced tokens, `under_attributed`,
`over_attributed`, `no_telemetry`, `unpriced`, `not_billed`, `credit`). Telemetry on a `credit` row
is totalled as `credit_attributed_usd`, with a warning, and kept out of the attributed total like
the credit itself. The headline unattributed total is the sum of the gaps; telemetry that
claims *more* than was billed for one model is reported separately and never hides a gap elsewhere.
Costs that are not token costs (web search, code execution) are listed separately.
Warnings from the analysis — dropped spans, a span/metric mismatch that suggests sampling — are
repeated here, because they are usually the explanation for a gap.

## Outputs

- `table` — for people. Columns are aligned by character count, so names with East Asian wide
  characters misalign.
- `json` — `schema_version: spendd/v1alpha1`, full granularity, byte-for-byte deterministic. While
  the version is `v1alpha1`, fields may be added in any release; a field is renamed, removed or
  changes meaning only with a new `schema_version`.
- `focus-csv` — [FOCUS](https://focus.finops.org) v1.4 column names plus `x_` columns for
  everything token-specific. It is FOCUS-*style*: costs are list-price estimates (`ListCost`),
  not billed amounts, and columns FOCUS requires of a billing dataset (`BilledCost`,
  `EffectiveCost`, `ContractedCost`, `BillingAccountId`, `BillingPeriodStart`/`End`, `ChargeClass`,
  `InvoiceIssuerName`, …) are absent, so it is not a conformant dataset. Warnings go to stderr as
  `spendd: warning: …`, so stdout stays pure CSV.

## Not yet

GPU cost collection (interface only in `internal/gpu`), budgets and `spendd diff`, serve mode, UI,
enforcement, FOCUS 1.5 output; the order is in
[docs/design/spike-result.md](docs/design/spike-result.md#next-steps-in-order). Limits worth knowing: metric-only services have no span-level dedupe; spans of one
trace must be in the same run to be related to each other; the bill is joined by model name
(case-insensitive, otherwise exact);
OTLP/gRPC is not supported (use OTLP/HTTP or the Collector file exporter).

## For teams

`spendd` is free and open source, and it stays that way. If you would like help with it, its author
offers a fixed-price AI spend audit through DoneRight: spend by team, service and model, reconciled
against your provider bill, with the likely causes of the unattributed gap. `spendd` is early, so
the first audits cost less, in return for permission to publish anonymised numbers from them.
See [spendd for teams](https://doneright.dev/for-teams/spendd/).

## License

Apache-2.0. See [LICENSE](LICENSE).
