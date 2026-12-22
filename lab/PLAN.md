# Validation lab — plan

Status: **done**. Preflight and all three days are done, and Anthropic's bill matches the ledger
for each day and model. Counting from spans, spendd matches the bill for Sonnet on every day and is
about 27% low for Haiku, all of it from the one service that keeps 10% of its traces, which spendd
warns about. Versions and library behaviour were checked against PyPI, registries
and source on 2026-11-14; anything marked *unverified* was read from source and has not been
confirmed here yet.

## What a run costs and touches

- **Spend:** about $3 expected (the driver's dry run says $2.20, and the runs cost about 30%
  more), $11.40 if every call hits every limit, **$15 hard cap** enforced by the traffic driver. One paid step per command; none runs without you.
- **Provider:** Anthropic only. `claude-haiku-5-5` for most calls, `claude-sonnet-5-5` for contrast.
- **Days:** traffic on three separate UTC dates, then up to a day for the bill to settle.
- **Keys:** read only from `lab/.env` (gitignored). `SPENDD_LAB_API_KEY` goes to the services,
  `SPENDD_LAB_ADMIN_KEY` only to the bill fetcher. Neither is printed, logged or committed.
- **Outbound traffic:** not restricted. The containers sit on an ordinary Compose network with
  internet access; by configuration the services and the gateway call only `api.anthropic.com`,
  but no proxy or firewall enforces it. Telemetry goes only to the Collector, which writes files
  on the machine. Building the images also fetches packages from PyPI and images from registries.

## Services

Seven service containers, a traffic driver and a Collector. Six services originate model calls;
each isolates one hazard.

| | `service.name` | Stack (exact versions) | Signals | Hazard it exercises |
|---|---|---|---|---|
| a | `invoice-summarizer` | `anthropic` 2.8.0, its built-in OTel tracing | spans | Baseline. One span per call, current attribute names, input reported *including* cache tokens. |
| b | `support-rag` | `langchain-anthropic` 1.7.10, `langchain-core` 1.8.0, `opentelemetry-instrumentation-langchain` 0.63.0, `opentelemetry-instrumentation-anthropic` 0.63.0, `anthropic` 2.8.0 | spans, metrics | Framework and SDK both instrumented: a `ChatAnthropic.chat` span and the SDK's span carry usage for one call. Also whether OpenLLMetry's suppression of its own SDK-level span holds. |
| c | `search-api` | `anthropic` 2.8.0 pointed at the gateway | spans | The caller in "two services, one call". Cost must land here. |
| c | `llm-gateway` | LiteLLM `ghcr.io/berriai/litellm:v1.108.9`, `callbacks: ["otel"]`, metrics on | spans, metrics | The gateway: deprecated `gen_ai.system`, no cache attributes on its span, its own response id. Must be charged nothing. |
| d | `research-agent` | `strands-agents` 1.65.0 with its Anthropic model, `anthropic` 2.8.0 | spans, metrics | Agent loop with tools, prompt caching and thinking: an `invoke_agent` parent carrying the *sum* of its turns, cache-read, cache-write and reasoning tokens. |
| e | `legacy-batch` | `opentelemetry-instrumentation-anthropic` 0.47.5 (2025-10-24), `anthropic` 0.71.0 | spans, metrics | Deprecated names: `gen_ai.system`, `gen_ai.usage.prompt_tokens`, `gen_ai.usage.completion_tokens`, and cache keys spelled `cache_read_input_tokens`. |
| e | `chat-frontend` | `opentelemetry-instrumentation-genai-anthropic` 1.3b0 (the official OTel package), `anthropic` 2.8.0 with built-in tracing off | spans at 10%, metrics at 100% | Sampled traces next to complete metrics. |

Common to all Python services: Python 3.13 (`python:3.13-slim`, pinned by digest), `opentelemetry-sdk`
and `opentelemetry-exporter-otlp-proto-http` 1.45.2, OTLP/HTTP to the Collector. `legacy-batch` is
the exception at 1.43.0: OpenLLMetry 0.47.5 imports a module that 1.44.0 removed. Each image is
built from a committed lock file generated from these top-level pins by `pip-compile
--generate-hashes`, and installed with `--require-hashes`, so a changed package fails the build.

Thinking is on by default on both models and counts against `max_tokens`. The single-call
services ask for low effort and get `max_tokens` 512 so that a reply survives it; the agent asks
for medium effort so that reasoning tokens show up.

Capture: `otel/opentelemetry-collector-contrib:0.165.0`, OTLP/HTTP receiver, one `file` exporter
per signal, one directory per run day.

Resource attributes and teams (`lab/teams.yaml`, three teams, a different match key each):

| Service | `k8s.namespace.name` | `service.namespace` | environment | Team | Matched by |
|---|---|---|---|---|---|
| `invoice-summarizer` | `payments` | `finance` | `prod` | payments | `k8s.namespace.name` |
| `legacy-batch` | `billing-batch` | `finance` | `prod`, sent as the old `deployment.environment` key | payments | `k8s.namespace.name` glob |
| `support-rag` | `support` | `cx` | `prod` | support | `service.name` glob |
| `chat-frontend` | `web` | `cx` | `staging` | support | `service.name` |
| `search-api` | `search` | `cx` | `prod` | support | `service.name` |
| `llm-gateway` | `gateway` | `platform` | `prod` | platform | `service.namespace` |
| `research-agent` | `agents` | `platform` | `dev` | platform | `service.namespace` |

`llm-gateway` and `search-api` are on different teams on purpose: if the gateway is charged, the
platform total shows it.

## Traffic

The driver calls each service's `/run` endpoint; the service makes the provider call and returns
only token counts. Prompts are synthetic and carry a canary string (see Privacy).

| Scenario | Service | Model | Calls on a base day | Shape |
|---|---|---|---|---|
| summarize | a | haiku | 300 | ~1,400 in, ~150 out |
| summarize | a | sonnet | 20 | same |
| rag answer | b | haiku | 200 | 2,000-token cached prefix, ~100 fresh in, ~150 out |
| rerank | c | haiku | 150 | ~600 in, ~100 out, through the gateway |
| rerank | c | sonnet | 30 | same |
| research | d | sonnet | 15 runs | 3,000-token cached prefix, 3 tools, 3 to 5 turns, thinking on |
| research | d | haiku | 15 runs | same |
| classify | e legacy | haiku | 100 | ~500 in, ~60 out |
| classify, cached | e legacy | haiku | 100 | 1,000-token cached prefix (the minimum is 512), ~100 fresh in, ~60 out |
| chat reply | e sampled | haiku | 500 | ~400 in, ~120 out |

Day multipliers are 1.0, 0.6 and 1.4, so a day assigned to the wrong UTC date is visible.

Expected spend at list price (Haiku 5.5 $0.10 / $0.50, Sonnet 5.5 $2 / $10 per 1M; cache read
$0.01 / $0.10; 5-minute cache write $0.125 / $2.50):

| Run | Jobs | Expected | Worst case |
|---|---|---|---|
| Preflight | 10 | $0.03 | $0.20 |
| Day 1 (×1.0) | 1,430 | $0.72 | $3.74 |
| Day 2 (×0.6) | 858 | $0.43 | $2.24 |
| Day 3 (×1.4) | 2,002 | $1.01 | $5.23 |
| **Three days with preflight** | | **$2.19** | **$11.41** |

These are the driver's own dry-run figures (`python -m driver run --day n --dry-run`); the runs
cost about 30% more. The worst case prices every prompt at its size bound as a cache write, every reply at `max_tokens` and
every agent run at its turn limit; it is what the driver reserves, not what it expects. Most of
the dollars are the Sonnet agent; most of the calls are Haiku. A repeat day after a fix fits
under the cap at expected cost; in the worst case the driver stops when the cap is reached.

## Budget enforcement

The driver is the only thing that starts work, and it counts from the usage each service returns.

- A ledger file (`lab/.work/ledger.jsonl`) holds every call the lab ever made, preflight included.
  Spend is recomputed from it at start, so the cap is cumulative across days and restarts.
- Before each job the driver reserves its worst case (prompt size bound, `max_tokens`, turn limit,
  priced at list with cache writes) and refuses to start if `spent + reserved > $15`.
- `max_tokens` and the turn limit are sent by the driver in each request; services have no
  defaults of their own to drift from.
- A response without usage, or naming a model the lab has no price for, aborts the run: what
  cannot be counted cannot be capped. So does a job that costs more than its reserve.
- The reserve is written to the ledger before the request. A job that fails, or a reserve left
  open by a killed driver, may still have been billed, so its full reserve counts against the
  cap from then on.
- One retry per job; five consecutive failures abort the run. Only one driver runs at a time, and
  only one stack: `lab-selftest`, `lab-preflight` and `lab-run` take `lab/.work/run.lock` before
  the stack comes up, refuse while another holds it, and release it once their stack is down.
- Every provider client makes one attempt per call: SDK and gateway retries are off, with a
  120-second timeout. A retry the driver cannot see would be spend it cannot count.
- The services reject `max_tokens` above 1,024 and `max_turns` above 5 whoever asks.
- If the ledger is missing while earlier lab output exists, paid runs refuse to start: without
  it the spend can no longer be bounded.

What the driver cannot check is the price list it multiplies by. The two models' prices were
read from Anthropic's pricing page and the SDK reference on 2026-11-14 and are tested against
spendd's own table. The first bill is the real check: day 2 does not start until the day 1 bill
is within 20% of the ledger. The driver enforces the wait: `run --day n` for n > 1, dry run
included, refuses unless `lab/.work/bill/day{n-1}.ok` exists. `make lab-bill` writes that file once
the day's UTC date is over, the ledger's tokens are in the bill, and every model's bill is within
20% of the ledger; it removes the file if a later poll disagrees. A date's bill covers all of its
calls, so preflight counts with the day that shares its date.

- The driver refuses to start within 45 minutes of UTC midnight, and refuses a `DAY` whose UTC
  date another day already used.

Recommended second lock, yours to set: a $15 spend limit on the lab workspace in the Console.

### Partial runs

A run that stops before its last job exits 3 and says it is partial: the next job's reserve no
longer fits under the cap, or the clock reached the margin before UTC midnight. Every job it
started is settled and recorded, so the ledger is exact for what ran; only the jobs never started
are missing. A lab-check failure in the same run wins: the exit status is then lab-check's.

- Stopped at a cap lowered with `LAB_BUDGET_USD`: raise it (at most $15) and run the same `DAY`
  again on the same UTC date; done jobs are skipped.
- Stopped at the $15 cap or at the midnight margin: the day stays partial. It cannot be finished
  on a later date (a day's traffic sits on one UTC date), so don't try. Check its bill as for any
  day, run `make lab-bill`, and go on to the next day.
- Comparisons treat a partial day like a full one: ledger, spendd and bill are compared per UTC
  date and model over the calls that were made, so a missing tail changes volume, not agreement.
  Only the day-multiplier check weakens: for a partial day, compare a date's volume with the
  ledger's call count for that day, not with the plan's multiplier.

## Privacy and keys

- Content capture is off in every library: the SDK's default `metadata_only`,
  `TRACELOOP_TRACE_CONTENT=false` (OpenLLMetry defaults to **on**), LiteLLM
  `turn_off_message_logging: true` (default **on**), Strands redaction via
  `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_unredacted_attributes=` (default **unredacted**),
  `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=NO_CONTENT`.
- Every sentence of every prompt, system prompt, tool argument and tool result carries a
  `SPENDD-CANARY-…` string, so a truncated fragment still matches. The model is asked to put a
  marker at the start and the end of its reply.
- `make lab-check` fails if any canary, or any `sk-ant-` string, appears in the capture (traces,
  metrics and logs), the ledger, the container logs, the driver's own output (saved to the run's
  log), the output directory or the bill directory (once it exists), or if the run's own trace
  file or log is missing or empty. A leak is reported as a leak even when something else is wrong
  too. It runs after preflight and after every day, also when the run was interrupted. A failure
  leaves a marker that blocks every later paid run until you have looked and removed it.
- Limits of the check: it matches plain bytes, so text inside a base64 attribute value would not
  match; and reply text is only recognisable by its marker.
- A reply that never contained its canary proves nothing about leaked completions, so each
  service reports whether the reply echoed it, as a boolean. Preflight fails if any service had
  no echoed reply.
- Each container gets one key at most: the gateway and the five services that call Anthropic
  directly get the API key, the bill tool the admin key, and `search-api`, the driver and the
  Collector none. `lab-selftest` sets both keys empty, so its stack holds none even when
  `lab/.env` exists. No container mounts the repository.
- The gateway uses LiteLLM's bundled price list; by default it would fetch one from GitHub at
  startup.
- Raw captures, bills and the ledger stay in `lab/.work/` (gitignored). Only sanitized fixtures
  (trace, span, response, request, organization and workspace IDs replaced) and aggregates are
  committed.

## Billing source

Decision: **add the Usage and Cost Analytics API as the primary bill, keep the legacy cost
report as a cross-check.**

| | Legacy `cost_report` | `analytics/cost` (beta, `analytics-usage-cost-2026-08-24`) |
|---|---|---|
| Status | legacy, raw HTTP only | current, in the SDKs |
| Model and token type | parsed out of a `description` string | structured `model`, `cost_type`, `token_type` |
| Amount | billed, cents | `amount` (after discounts) **and** `list_amount`, cents with six decimals |
| Cache TTL, context window, tier | no | dimensions |
| Granularity | daily | 1m, 1h, 1d |
| Freshness | stops at the last UTC midnight | typically 4 hours, up to 24; `data_refreshed_at` says how far |

`list_amount` next to `amount` separates "telemetry disagrees with the price list" from "the
account has a discount", which the legacy report cannot. So `spendd reconcile` has a second
format, `anthropic-analytics-cost`; the existing adapter stays.

`make lab-bill` saves, for the run dates (and refuses if more than one workspace has spend on them): `analytics/cost` by model, day,
cost type and token type; `analytics/usage` by model and day (billed *tokens*, which separates a
counting gap from a pricing gap); and the legacy `cost_report`. Every poll appends
`data_refreshed_at` and the day totals to a poll log, which is how the lag gets measured.

## What is measured

Three independent numbers per day and model:

| Source | Granularity | Role |
|---|---|---|
| Ledger: usage returned by the API to each service | call, service | ground truth for tokens, per service |
| spendd on the capture, in `auto`, `spans` and `metrics` modes | service, model, day, token type | the thing under test |
| Bill | model, day, token type | ground truth for dollars |

Ledger against bill checks the lab itself. spendd against ledger shows which hazard breaks
counting, per service. spendd against bill is the criterion in
[docs/design/spike-result.md](../docs/design/spike-result.md).

Pass, from that document: span-derived cost within about 10% of the bill per model and day, or spendd
explains the gap; and the libraries emit `gen_ai.response.id`, cache and reasoning counts, and a
usable `service.name` on both signals.

## What is expected to break

Read from library source, to be confirmed or refuted by the run:

1. **Cache tokens priced as plain input, three ways.** OpenLLMetry 0.47.5 spells the keys
   `gen_ai.usage.cache_read_input_tokens`; LiteLLM's span has no cache attributes at all; the
   only token *metric* any of these libraries emits has just `input` and `output`. All three
   report input including cache tokens, so spendd will over-attribute cached traffic.
2. **The gateway's span is the innermost one**, so spendd takes its token record, which is the
   one without the cache split, although the caller's span has it.
3. **No library emits the token counters spendd reads first.** All of them still emit the
   `gen_ai.client.token.usage` histogram that the pinned conventions removed.
4. **Sampled service under-counts in `auto` mode** by about 90%, with a warning. Whether the
   warning is enough, or `auto` should switch to metrics, is a decision the data should make.
5. **Reasoning tokens** come only from the SDK and the official OTel package. Strands and
   OpenLLMetry omit them. No cost impact, since they are priced as output.
6. **Provider spelled `Anthropic`** by OpenLLMetry 0.47.5: priced correctly, but likely a
   separate row from `anthropic` in reconciliation.
7. **Strands emits deprecated and current token names on the same span**, and cache tokens under
   two spellings at once. Expected to be fine: current names win.

Not expected to break: agent parents, framework wrappers, charging the caller instead of the
gateway.

## Interfaces

Every model-calling service is an HTTP server on port 8080 in the compose network.

- `GET /healthz` → `200 {"service": "<service.name>"}`.
- `POST /run` with `{"scenario", "model", "max_tokens", "max_turns", "seq", "canary"}` →
  `200 {"calls": [{"model", "response_id", "echoed", "usage": {"input_tokens", "output_tokens",
  "cache_read_input_tokens", "cache_creation_input_tokens", "thinking_tokens"}}]}`, one entry per
  provider call, token counts exactly as the API returned them (`input_tokens` excludes cache;
  cache counts are 0 when absent; `thinking_tokens` is null when the library hides it).
  `research-agent` returns one entry per run with summed usage, `"aggregated": true`, `n_calls`
  and no response id, because Strands keeps only totals. Never any prompt or completion text.
  Errors are `400 {"error": "bad_request"}` or `5xx {"error": "<type>"}`, with no content.
- `POST /selftest` emits one span named `lab.selftest` and makes no provider call.
- `POST /flush` force-flushes spans and metrics and returns when the export finished.

Layout:

```
lab/
  PLAN.md  teams.yaml  compose.yaml  .env.example
  services/<name>/{app.py, requirements.txt, requirements.lock, Dockerfile}
  services/common/        shared HTTP shell, prompt builders with canaries
  gateway/config.yaml     LiteLLM
  collector/config.yaml
  driver/                 plan.yaml, driver, ledger and budget, tests
  tools/                  capture check, bill fetch, comparison, fixture sanitizer
  .work/                  gitignored: capture/, bill/, logs/, ledger.jsonl, out/, run.lock
```

## Targets and schedule

| Target | Paid | What it does |
|---|---|---|
| `make lab-build` | no | Build images from the lock files. |
| `make lab-test` | no | Driver, budget, capture-check and service-shell unit tests (the shell's 1,024 / 5 ceilings run in a service image without network), compose and Collector config validation. |
| `make lab-selftest` | no | Stack up, one non-model span per service through the Collector into the capture, stack down. Needs no key. |
| `make lab-preflight` | yes, cents | One call per scenario and model, then `lab-check` and a first `analyze`. |
| `make lab-run DAY=n` | yes | The day's traffic under the cap, then `lab-check`. |
| `make lab-check` | no | Canary and key scan over capture, ledger, logs and output. |
| `make lab-bill` | no | One poll of the three billing endpoints; once a day's bill is within 20% of the ledger, writes `bill/day{n}.ok`, which day n+1 needs. |
| `make lab-reconcile` | no | spendd in three modes against the ledger (per service) and the saved bill (per model and day); saves each comparison in its own directory under `lab/.work/reconcile/`. |
| `make lab-down` | no | Stop and remove the stack. |

1. Preflight, fix wiring, day 1. `lab-reconcile` and the `anthropic-analytics-cost` format were
   built against the first real responses.
2. Day 2 on a later UTC date, once `make lab-bill` has written `lab/.work/bill/day1.ok`; the
   driver refuses day 2 without it, and day 3 without `day2.ok`. The bill usually lands within 4 hours and can
   take 24, so day 2 may slip a day. Then day 3.
3. Bill polls after each day; reconcile once day 3 is covered by `data_refreshed_at`.
4. Fixes with fixtures from the real capture, then `docs/VALIDATION.md` and the verdict in `docs/design/spike-result.md`.

Built and passing without a key: `lab-build`, `lab-test`, `lab-selftest`, `lab-check`,
`lab-preflight`, `lab-run` and `lab-bill` (these three refuse to start without `lab/.env`), and
`lab-reconcile`, which needs a saved bill. Not built yet: the fixture sanitizer.

## Decisions worth revisiting

- **Strands for the agent**, not Pydantic AI. Strands puts summed usage on the parent span under
  the standard names, which is the hazard spendd must handle; Pydantic AI 2.68 uses separate
  `gen_ai.aggregated_usage.*` names by default, so it would pass without testing anything.
- **Refusal fallbacks are off.** A fallback would serve a request with a different model through
  the beta endpoint, which the instrumentations may not wrap, and would add unplanned bill rows.
- **Server-side API tracing is out.** Anthropic can also export its own spans
  (`service.name=claude-platform`), a third description of each call. It needs a public HTTPS
  OTLP endpoint and an organization-level setting, so it is a separate decision.
- **No mock provider anywhere**, including for wiring tests. The preflight is the wiring test.

## Sources

- Anthropic SDK tracing and span reference: `platform.claude.com/docs/en/manage-claude/opentelemetry/sdk`, `…/api/opentelemetry/spans` (conventions at commit `e57c543b`, 2026-09-24; spendd pins `e6658f14`, 81 commits later).
- Usage and Cost Analytics API: `platform.claude.com/docs/en/manage-claude/usage-cost-analytics-api`.
- Versions: `pypi.org/pypi/<package>/json` for each package above; `github.com/BerriAI/litellm/releases/tag/v1.108.9`; `github.com/open-telemetry/opentelemetry-collector-contrib/releases`.
- Library behaviour: `github.com/traceloop/openllmetry` (tags `v0.63.0`, `v0.47.5`), `github.com/open-telemetry/opentelemetry-python-genai`, `github.com/strands-agents/harness-sdk`, `github.com/langchain-ai/langchain`, `github.com/BerriAI/litellm` at `v1.108.9`.
