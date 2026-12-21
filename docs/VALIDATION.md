# Validation against a real bill

spendd was run on telemetry from six services built with current and older instrumentation
libraries, which made real calls to Anthropic's API on three separate UTC days. Its results were
compared with the usage each call returned and with Anthropic's bill for the same days. This page
says how, what matched, what did not and why, and how to repeat it. The lab itself is described in
[lab/PLAN.md](../lab/PLAN.md).

## Verdict

- **Counting from spans, the default:** spendd matched the bill exactly for Sonnet on every day.
  For Haiku it was about 27% low on every day. All of that gap is one service that keeps 10% of
  its traces, and spendd warned about that service by name in every run.
- **The five services that keep every trace** matched the usage returned by the API exactly, on
  every day, for every model, including a gateway in the path, an agent loop with prompt caching,
  a framework wrapped around an instrumented SDK, and a library more than a year old with deprecated
  attribute names.
- **Counting from metrics alone is not good enough** with today's libraries: three of the six
  services emit no token metrics spendd can use, the gateway's carry no provider, and the
  libraries' metrics treat cached tokens inconsistently.

That meets the pass mark set in [docs/design/spike-result.md](design/spike-result.md): span-derived
cost within about 10% of the bill per model and day, or spendd explains the gap.

## Method

Three numbers for each day and model, from independent sources:

| Source | What it gives | Role |
|---|---|---|
| Ledger: the usage the API returned to each call, written by the traffic driver | tokens and cost per call and service | ground truth per service |
| spendd on the captured telemetry, counted from spans, from metrics and in `auto` | cost per service, model and day | under test |
| Anthropic's Usage and Cost Analytics API, cross-checked with the legacy cost report | cost and tokens per model and day | ground truth for dollars |

The ledger against the bill checks the lab. spendd against the ledger shows, per service, which
instrumentation breaks counting. spendd against the bill is the pass mark. The bill has no
services, so that comparison is per model and day.

The six services, each isolating one hazard:

| Service | Instrumentation | Hazard |
|---|---|---|
| `invoice-summarizer` | Anthropic SDK, built-in tracing | baseline |
| `support-rag` | LangChain and the SDK, both instrumented by OpenLLMetry | two spans for one call; cached prefix |
| `search-api` and `llm-gateway` | SDK calling through LiteLLM | the gateway's span must cost nothing; the caller pays |
| `research-agent` | Strands Agents | agent parent carrying the sum of its turns; cache reads and writes; reasoning |
| `legacy-batch` | OpenLLMetry 0.47.5 with an older SDK | deprecated attribute and cache names |
| `chat-frontend` | the official OpenTelemetry instrumentation | traces sampled at 10%, metrics complete |

Days ran at three different volumes, so a call counted on the wrong day would show. Two models,
Haiku for most calls and Sonnet for contrast, at list price on the standard tier.

## Results

### The lab against the bill

The ledger matched the bill to the cent and to the token for both models on all three days. Calls
that ended in a connection error, which the ledger keeps apart as unconfirmed, did not appear on
the bill. The legacy cost report agreed with the analytics API on every day.

### spendd against the bill

Difference from the bill, per model and day:

| Mode | Model | Day 1 | Day 2 | Day 3 |
|---|---|---|---|---|
| spans | Sonnet | 0.0% | 0.0% | 0.0% |
| spans | Haiku | −26.7% | −26.3% | −26.6% |
| auto | Sonnet | 0.0% | 0.0% | 0.0% |
| auto | Haiku | −26.7% | −26.3% | −26.6% |
| metrics | Sonnet | no telemetry | no telemetry | no telemetry |
| metrics | Haiku | −45.5% | −45.4% | −45.5% |

`auto` chose spans for every service, so it matches spans. It warned that `chat-frontend`'s spans
report about a tenth of the tokens its metrics do, and suggested `--count-from metrics`.

### spendd against the ledger, per service

| Service | spans | metrics |
|---|---|---|
| `invoice-summarizer` | 0.0% every day | no token metrics |
| `support-rag` | 0.0% every day | −12.4%, −12.3%, −11.6% |
| `search-api` | 0.0% every day | no token metrics |
| `llm-gateway` | charged nothing, as it should be | tokens without a provider, so unpriced |
| `research-agent` | 0.0% every day | Strands' own metric names, not read |
| `legacy-batch` | 0.0% every day | +22.7%, +23.7%, +24.8% |
| `chat-frontend` | −91.6%, −87.9%, −89.2% (sampled; warned) | 0.0% every day |

Why the metrics are off: `legacy-batch`'s metrics count cached tokens as plain input, so they are
priced too high; `support-rag`'s leave cached tokens out, so they are priced too low. Neither
metric says which tokens were cached.

### What the libraries emit

- `gen_ai.response.id`: on every call span, except Strands' agent and loop spans, which carry
  only totals.
- Cache tokens: on the spans of every service that uses caching. LiteLLM's span has none, which
  does not matter because the gateway is not charged.
- Reasoning tokens: from the SDK, the official instrumentation and LiteLLM. OpenLLMetry and
  Strands leave them out on some or all spans. No cost effect, since they are priced as output.
- `service.name`: set and usable on every service's spans and on every metric that was emitted.
- Token metrics: only `gen_ai.client.token.usage`, the histogram the current conventions replace,
  from three of the services and the gateway. No library emits the newer token counters.

## Problems found and fixed

All are in [v0.1.7](../CHANGELOG.md):

- LiteLLM sends the provider as an empty string on the gateway's span, which left calls through
  it unpriced. A record without a provider now takes the provider of the calling span around it.
- OpenLLMetry 0.47.x names cache tokens `gen_ai.usage.cache_read_input_tokens` and
  `gen_ai.usage.cache_creation_input_tokens`. They were priced as plain input; they are now read
  as cache reads and writes.
- The check of spans against metrics warned falsely when the two signals spell the provider in
  different case, when one response appears on two spans, and when metrics leave cached tokens
  out of input. Only the real sampling warning is left.
- `spendd reconcile` reads the Usage and Cost Analytics API, which has structured cost types,
  list price next to the billed amount, and the current day. It warns when the account is not
  charged list price and while the bill's last day may still be missing calls.

## Limits

- **Not production telemetry.** The traffic was synthetic and small, from Python services built
  for the lab, over three days. Volume, concurrency and long-running services were not tested.
- **One provider, one account, two models**, at list price on the standard tier. Batch, priority
  tier, discounts and other providers' bills were not part of it. spendd's OpenRouter path was
  checked separately against a real OpenRouter bill ([docs/openrouter.md](openrouter.md)).
- **The bill has no services**, so per-service accuracy rests on the ledger, not the bill.
- **Sampled traces are only warned about.** Whether `auto` should count a service from its
  metrics when its spans look sampled is open; with today's metrics that would trade one error
  for another on services that use caching.

## Repeating it

Everything runs in Docker through `make`. Without a key: `make lab-build lab-test lab-selftest`.
With a funded Anthropic account, an API key and an Admin API key in `lab/.env`
(see `lab/.env.example`):

1. `make lab-preflight`: one call per scenario and model.
2. `make lab-run DAY=1`, then `make lab-bill` after that UTC date ends, until it writes
   `lab/.work/bill/day1.ok`. Days 2 and 3 the same way; each refuses to start without the
   previous day's file.
3. `make lab-reconcile` once day 3's bill is in: the tables above, saved under
   `lab/.work/reconcile/`.

Each paid step is one command, capped by the driver at $15 in all. Expected spend is in
[lab/PLAN.md](../lab/PLAN.md).
