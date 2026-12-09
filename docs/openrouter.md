# Checking spendd against an OpenRouter bill

spendd has not been run on OpenRouter data yet. This guide gets you to a first `reconcile`; where it
goes wrong is worth a [Wrong total](https://github.com/alexremn/spendd/issues/new?template=wrong_total.md)
issue. What OpenRouter sends and bills is taken from its documentation, linked in each step, and
has not been checked against a real account.

You need an OpenRouter account with traffic, a **management key** (for the bill), Docker, `jq`,
and a way for OpenRouter to reach a Collector over HTTPS: a host with TLS, or a tunnel such as
`cloudflared` or `ngrok` to your machine.

## 1. Capture OpenRouter's traces

OpenRouter's [Broadcast](https://openrouter.ai/docs/guides/features/broadcast/overview) sends a
trace of every request to destinations you configure, without changing your applications. One
destination is an [OpenTelemetry Collector](https://openrouter.ai/docs/guides/features/broadcast/otel-collector).

Save as `otelcol.yaml`:

```yaml
extensions:
  bearertokenauth:
    token: ${env:OTLP_TOKEN}

receivers:
  otlp:
    protocols:
      http:
        endpoint: 0.0.0.0:4318
        auth:
          authenticator: bearertokenauth

exporters:
  file/spendd:
    path: /data/genai.jsonl
    format: json
    append: true

service:
  extensions: [bearertokenauth]
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [file/spendd]
```

Run it, with a token of your own:

```sh
mkdir -p capture && chmod a+w capture   # the Collector runs as an unprivileged user
export OTLP_TOKEN=$(openssl rand -hex 24)
docker run -d --name spendd-otelcol -p 4318:4318 -e OTLP_TOKEN \
  -v "$PWD/otelcol.yaml":/etc/otelcol-contrib/config.yaml:ro -v "$PWD/capture":/data \
  otel/opentelemetry-collector-contrib:0.165.0
```

Expose port 4318 over HTTPS, then in OpenRouter open **Settings → Observability**, enable
Broadcast and add an OpenTelemetry Collector destination:

- **Traces endpoint:** `https://<your host>/v1/traces`
- **Headers:** `{"Authorization": "Bearer <OTLP_TOKEN>"}`
- **Privacy Mode: on.** Without it the spans carry prompts and completions, and they end up in
  `capture/genai.jsonl`. spendd never reads them, but the file would hold them.
- Leave the metrics endpoint empty: spans are enough, and a service is counted from spans or
  metrics, never both.

**Test Connection** must pass before the destination saves. Then let it collect over at least one
whole UTC day, since the bill is per UTC day.

## 2. See what spendd makes of it

```sh
spendd analyze --group-by provider,model capture/genai.jsonl
```

Expect the cost to be **unpriced** at first. OpenRouter names models by its own slugs (such as
`anthropic/claude-sonnet-5.5`), and the embedded price table has only first-party names (such as
`claude-sonnet-5-5`). The `UNPRICED` warnings name each provider and model exactly as they
arrived, and the table lists them.

OpenRouter [does not mark up](https://openrouter.ai/docs/faq) the providers' prices, so copy each
model's list price from the provider into a price file, `openrouter-prices.yaml`, under the names
from the warnings:

```yaml
version: "openrouter-2026-12"
currency: USD
unit: per_1m_tokens
models:
  # provider and model exactly as the UNPRICED warning names them; prices per 1M tokens
  - {provider: anthropic, model: anthropic/claude-sonnet-5.5, input: 2, output: 10, cache_read: 0.10, cache_write: 2.50}
```

A rate left out is reported as unpriced, not as zero. Run `analyze` again with
`--prices openrouter-prices.yaml` until nothing is unpriced.

Team breakdowns are unlikely to mean much here: the spans describe OpenRouter's side of each call,
not the service that made it, so `teams.yaml` rules on `service.name` will probably not match.
Per-team cost needs your own applications instrumented, with their own `service.name`.

## 3. Get the bill

[`GET /api/v1/activity`](https://openrouter.ai/docs/api/api-reference/analytics/get-user-activity)
returns spend for the last 30 completed UTC days, one row per day and **endpoint**, so rows are
summed per day, provider and model. `usage` is what was paid from OpenRouter credits and
`byok_usage_inference` what was paid with your own provider keys; the sum is the total.

```sh
curl -s https://openrouter.ai/api/v1/activity \
  -H "Authorization: Bearer $OPENROUTER_MANAGEMENT_KEY" > activity.json

jq -r '["date","provider","model","cost_usd"],
  (.data
   | group_by([.date[0:10], (.provider_name | ascii_downcase), .model])[]
   | [.[0].date[0:10], (.[0].provider_name | ascii_downcase), .[0].model,
      (map(.usage + (.byok_usage_inference // 0)) | add)])
  | @csv' activity.json > bill.csv
```

Before reconciling, compare the `provider` and `model` columns of `bill.csv` with the names from
step 2. `reconcile` matches on both, case-insensitively. If they differ, edit the CSV. A different
model name shows the same spend twice, once as `no_telemetry` and once as `not_billed`; a
different provider leaves the telemetry out of the comparison, with a warning.

## 4. Reconcile

```sh
spendd reconcile --billing bill.csv --prices openrouter-prices.yaml capture/genai.jsonl
```

Days the CSV has no rows for are not reconciled, so pick a window both files cover.
OpenRouter's fee for buying credits is charged at top-up and is not in the activity rows, so it
is not part of the comparison.

## What is likely to need a fix

These are the open questions a first run answers. Please report what you see, with the warnings
spendd printed:

- **Provider name.** OpenRouter's documentation names the provider attribute
  `gen_ai.provider.name` on one page and `gen_ai.system` on another, and gives no value for the
  former. spendd reads both; the value decides which price entry and bill rows match.
- **Model name.** spendd uses `gen_ai.response.model`, falling back to `gen_ai.request.model`.
  The bill's `model` is the slug you requested; the response may carry a dated version.
- **Cached and reasoning tokens.** OpenRouter documents cache-write attributes as
  `gen_ai.usage.input_tokens.cache_write` and variants, and other per-type breakdowns without
  naming them all. spendd reads the semantic-convention names
  (`gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_write.input_tokens`), so cache
  tokens under other names are priced at the plain input rate, or missed if OpenRouter leaves
  them out of `gen_ai.usage.input_tokens`.
- **OpenRouter's own cost.** Spans carry `gen_ai.usage.total_cost`, OpenRouter's charge for the
  call. spendd does not read it yet; it would be a per-call check of spendd's own pricing.

When you are done: `docker rm -f spendd-otelcol`, and remove the destination in OpenRouter.
