# Spike result and next steps

**Recommendation: conditional go, on a narrower product than the original spec.** Build it as a
stateless *reconciled AI cost statement* CLI — OTel in, FOCUS-shaped and CI-friendly out — and
make `spendd diff` (budgets as code) the next feature. Do not position it on "proxy-less
ingestion" or "reconciliation" alone; both exist. Before more code, run it on real telemetry from
two or three teams: when this was written, everything below was proven on synthetic fixtures only.
What has been checked since is under [Known limits](#known-limits-of-the-spike).

## What exists

- `spendd analyze` — OTLP file or bounded OTLP/HTTP capture → cost by team / service / model /
  token type; table, versioned JSON, FOCUS v1.4-style CSV.
- `spendd reconcile` — the same cost against an Anthropic cost report (or a normalised CSV) →
  attributed vs unattributed by model and day.
- Counting once across re-deliveries, agent parents, framework wrappers, gateways, duplicate
  responses, and spans vs metrics; cache-read, cache-write and reasoning priced separately;
  unknown models loud and unpriced; every exclusion counted, every known hazard a warning.
- `make demo` (about two minutes), `make check`, golden tests over seven synthetic fixtures, fuzz
  targets for the decoders, and three independent reviews (Go, security, adversarial cost
  correctness) whose confirmed findings are fixed.

## What was harder than expected

1. **The spec moved while the original spec was being written.** GenAI conventions left the core semconv
   repository; the new one has no release, so the pin is a commit. `gen_ai.client.token.usage`,
   the metric the original spec names, is gone from it — replaced by five counters split by modality.
   Supporting "old and new names" turned out to mean two metric generations with different
   instrument types, not a rename table.
2. **"Count once" is five problems, not one.** Exporter re-delivery, agent spans that sum their
   turns, framework-wraps-SDK double instrumentation, application-calls-gateway (two services
   describing one call — and the cost must land on the caller's team, not the gateway's), and
   choosing between spans and metrics. The last is the hard one: spans can be de-duplicated but
   are usually sampled; metrics are complete but cannot be de-duplicated, and their resource
   attributes often differ from the trace pipeline's, so "the same service" has to be matched
   leniently or every call is counted twice. The tool picks one signal per service and uses the
   other as a cross-check. An adversarial review of the first implementation found ten ways to
   get a wrong number out of realistic telemetry; all were in this area or in reconciliation
   totals, none in parsing or arithmetic. Real data will find more.
3. **Inclusive vs exclusive token totals.** The spec says input includes cached tokens and output
   includes reasoning. Providers do not agree (Anthropic reports input excluding cache, Gemini
   reports output excluding thoughts), so instrumentation in the wild does both. The tool infers
   the convention per instrumentation source from its own data — a subset larger than its total
   is proof — and says so when it deviates from the spec. It cannot be certain when the data
   never shows that proof.
4. **No provider has a well-documented billing CSV.** The best-documented export is Anthropic's
   cost report API: structured model and token type, explicit units. It is marked legacy; its
   replacement is beta. OpenAI's Costs API has no model field at all — the model is embedded in a
   display string. A general "bring your bill" story needs one adapter per provider and will need
   maintenance.
5. **List prices are not the bill.** Cache TTL, long-context tiers, batch and priority tiers, data
   residency uplifts and negotiated discounts all change the price, and telemetry carries almost
   none of those dimensions. Reconciliation to within 1% will be rare; the useful outputs are the
   size and direction of the gap, and which models have no telemetry at all.
6. **The landscape was less empty than the pitch.** See below.
7. **cardinalityd did not exist yet** when the layout was chosen, so spendd started with its own.
   `teams.yaml` started as spendd's own format and now is cardinalityd's: its
   attribution package is copied in unchanged.

## Which gap is defensible

| Gap | Verdict | Why |
|---|---|---|
| 1 Proxy-less OTLP | **Not by itself** | Langfuse and OpenLIT already price third-party OTLP spans. What they lack is a stateless, scriptable form and team mapping from resource attributes. |
| 2 Reconciliation | **Yes, as open source** | Vantage ships it commercially with its own input schema; LiteLLM has an OpenAI-only ratio from gateway logs. Nothing open-source does an OTel-driven diff by model and day. |
| 3 GPU idle next to tokens | **Open, expensive** | OpenCost is close on the GPU half. Needs cluster access and DCGM semantics; it is a second product. |
| 4 Budgets as code | **Most defensible** | Open against all seven tools, natural for a CLI, and it reuses this engine unchanged: an eval run already emits the telemetry, so a PR gate needs no new instrumentation. |

The moat is not any single gap. It is the combination — OTel-native input, exact and auditable
counting, reconciliation, and a CI gate — in something that runs without a server.

## Go / no-go

**Go**, if the next two weeks show:

- on real telemetry from at least two services, span-derived cost lands within ~10% of the
  provider bill for the same days, or the tool explains the gap (sampling, missing services,
  tiers);
- the attributes it depends on are actually emitted: `gen_ai.response.id`, cache and reasoning
  token counts, and a usable `service.name` on both signals.

**No-go**, if:

- real instrumentation is too inconsistent to count once without per-library special cases;
- FOCUS 1.5 plus provider-native FOCUS exports make "reconciled AI cost by team" a checkbox in
  tools people already pay for — then only gap 4 is worth keeping, as a much smaller tool.
  FOCUS 1.5 was ratified on 2026-12-03; its AI Model Billing feature describes tokens with the
  existing cost and usage columns rather than new ones. As of 2026-12-07 neither Anthropic nor
  OpenAI exports FOCUS, so this condition is half met.

## Next steps, in order

1. **Real data.** Run `analyze` and `reconcile` on two or three production services. Expect to fix
   the signal-selection and inclusive/exclusive heuristics.
2. **`spendd diff` + `.ai-budget.yaml`.** Baseline JSON vs PR JSON → cost per request and projected
   monthly cost; non-zero exit over budget. Needs a request count, i.e. counted spans or the
   operation-duration histogram count.
3. **OpenAI reconciliation adapter** (Costs API grouped by `line_item`), then Bedrock via CUR 2.0.
4. **Pricing dimensions**: service tier and cache TTL when telemetry carries them; a refresh
   script for the embedded table so it does not rot.
5. **FOCUS 1.5 output**: token rows in 1.5's AI Model Billing terms instead of v1.4 columns plus
   `x_` columns.
6. **GPU collector** behind the existing interface — only if a design partner asks.

## Known limits of the spike

- Checked against two real bills: OpenRouter's, and Anthropic's for three days of lab traffic from
  six instrumented services ([VALIDATION.md](../VALIDATION.md)), where span-derived cost met the
  first go criterion, for the sampled service only because spendd explained the gap. The second is
  met in part: some libraries leave out the response ID, the provider, cache counts or token
  metrics. Several libraries needed special handling (LiteLLM, OpenLLMetry), which is the first
  no-go condition in a mild form. Not yet run on a production trace.
- The embedded price table was read from vendor pricing pages (last on 2026-12-22) and has no
  history. Since 2026-12-09 a weekly `make prices-check` compares it with LiteLLM's price list;
  it reports disagreements and does not edit the table.
- OTLP/gRPC is not supported; use OTLP/HTTP or the Collector file exporter.
- The join between bill and telemetry is by exact model name; a dated snapshot on one side and an
  alias on the other show up as two rows.
- Lost trace context cannot be detected: two spans for one call in different traces are both
  counted unless they share a response ID. Metrics from two instrumentation layers are both
  counted, with a warning.
- The HTTP receiver is for a trusted network. Its limits bound a hostile peer's damage; they do
  not make it safe to expose.
