# Checking spendd against an OpenRouter bill

This guide gets you to a first `reconcile`; where it goes wrong is worth a
[Wrong total](https://github.com/alexremn/spendd/issues/new?template=wrong_total.md) issue. What
the traces and the bill carry was checked against a real account, where
`reconcile` matched the bill on every provider and model.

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
- **Cost data: on.** The spans then carry the rate and the charge of each call; step 2 reads the
  rates.
- Leave the metrics endpoint empty: spans are enough, and a service is counted from spans or
  metrics, never both.

**Test Connection** must pass before the destination saves. Then let it collect over at least one
whole UTC day, since the bill is per UTC day.

## 2. See what spendd makes of it

```sh
spendd analyze --group-by provider,model capture/genai.jsonl
```

Each request arrives as three spans, and spendd counts the one that carries token usage. Expect
the cost to be **unpriced** at first. A row is named by the provider OpenRouter routed the request
to, as OpenRouter names it in `gen_ai.provider.name` (such as `aws.bedrock`, `azure` or
`claude-on-aws`), and by the model slug you requested (such as `anthropic/claude-haiku-5.5`); the
embedded price table has neither.

OpenRouter's price for a model depends on the provider that served it, and each span carries the
rates it was charged at, in USD per token. This prints a price entry for every provider and model
in the capture, per 1M tokens:

```sh
jq -rs 'def per1m: if . == null then null else (. * 1e12 | round) / 1e6 end;
  [.[] | .resourceSpans[]?.scopeSpans[]?.spans[]?
   | reduce .attributes[]? as $a ({}; .[$a.key] = ($a.value | to_entries[0].value))
   | select(.["gen_ai.usage.input_tokens"] != null)
   | {provider: .["gen_ai.provider.name"],
      model: (.["gen_ai.response.model"] // .["gen_ai.request.model"]),
      input: (.["trace.metadata.openrouter.input_unit_price"] | per1m),
      output: (.["trace.metadata.openrouter.output_unit_price"] | per1m)}]
  | unique[]
  | "  - {provider: \(.provider), model: \(.model), input: \(.input), output: \(.output)}"' \
  capture/genai.jsonl
```

Put them in a price file, `openrouter-prices.yaml`:

```yaml
version: "openrouter-2026-12"
currency: USD
unit: per_1m_tokens
models:
  - {provider: aws.bedrock, model: anthropic/claude-haiku-5.5, input: 0.1, output: 0.5, cache_read: 0.01, cache_write: 0.125, cache_write_1h: 0.2}
```

A model printed twice was charged at two rates during the capture: keep the one for the window you
reconcile. The spans carry no cache rates: for a model that caches, add `cache_read` and
`cache_write` from its page on OpenRouter, and for Anthropic models `cache_write_1h`, twice the
input rate. A rate left out is reported as unpriced, not as zero. Run `analyze` again with
`--prices openrouter-prices.yaml` until nothing is unpriced.

Then read the `Cost check:` line. spendd prices every call on its own and compares it with what
OpenRouter charged for it (`gen_ai.usage.total_cost`, sent with cost data on). A `COST CHECK`
warning names each provider and model whose calls are more than 0.1% off: its price entry is
wrong, or spendd counts its tokens differently from OpenRouter.

Team breakdowns do not mean much here: every span carries `service.name` `openrouter`, not the
service that made the call, so `teams.yaml` rules on `service.name` do not match.
Per-team cost needs your own applications instrumented, with their own `service.name`.

## 3. Get the bill

[`GET /api/v1/activity`](https://openrouter.ai/docs/api/api-reference/analytics/get-user-activity)
returns spend for the last 30 completed UTC days, one row per day and **endpoint**, so rows are
summed per day, provider and model. `usage` is what was paid from OpenRouter credits and
`byok_usage_inference` what was paid with your own provider keys; the sum is the total.

The bill names providers by their routing slug, such as `amazon-bedrock` or `doubleword/mxfp4`,
which the spans carry as `trace.metadata.openrouter.provider_slug`; spendd names them by
`gen_ai.provider.name` (`aws.bedrock`, `doubleword`). The command below renames the bill's
providers from your capture, and keeps only the days from `FROM`, the first whole UTC day the
capture covers.

```sh
curl -s https://openrouter.ai/api/v1/activity \
  -H "Authorization: Bearer $OPENROUTER_MANAGEMENT_KEY" > activity.json

FROM=2026-12-01  # the first whole UTC day your capture covers
jq -r --arg from "$FROM" --slurpfile capture capture/genai.jsonl '
  ([$capture[] | .. | objects | select(has("attributes"))
    | reduce .attributes[]? as $a ({}; .[$a.key] = $a.value.stringValue)
    | select(.["trace.metadata.openrouter.provider_slug"] and .["gen_ai.provider.name"])
    | {(.["trace.metadata.openrouter.provider_slug"]): .["gen_ai.provider.name"]}] | add // {}) as $names
  | ["date","provider","model","cost_usd"],
    (.data
     | map(select(.date[0:10] >= $from) | .provider_name |= ($names[.] // .))
     | group_by([.date[0:10], .provider_name, .model])[]
     | [.[0].date[0:10], .[0].provider_name, .[0].model,
        (map(.usage + (.byok_usage_inference // 0)) | add)])
  | @csv' activity.json > bill.csv
```

The bill's `model` is the undated slug, the same as `gen_ai.response.model`. Before reconciling,
compare the `provider` and `model` columns of `bill.csv` with the names from step 2. `reconcile`
matches on both, case-insensitively. A provider the capture never saw keeps its slug; if one
still differs, edit the CSV. A different model name shows the same spend twice, once as
`no_telemetry` and once as `not_billed`; a different provider leaves the telemetry out of the
comparison, with a warning.

## 4. Reconcile

```sh
spendd reconcile --billing bill.csv --prices openrouter-prices.yaml capture/genai.jsonl
```

Days the CSV has no rows for are not reconciled, and days before `FROM` are left out of it, so
the comparison covers the days both files do. The bill's amounts are cut to six decimals, so a
row can show a few millionths of a dollar as over-attributed.
OpenRouter's fee for buying credits is charged at top-up and is not in the activity rows, so it
is not part of the comparison.

## What the first capture showed, and what is open

Please report what you see, with the warnings spendd printed.

- **Provider.** `gen_ai.provider.name` is the provider that served the call, in OpenRouter's
  own naming (`aws.bedrock`); `gen_ai.system` is the model's maker (`anthropic`). spendd uses the
  former. The bill uses the routing slug (`amazon-bedrock`), which step 3 maps back.
- **Model.** `gen_ai.response.model` and the bill's `model` are both the undated slug. The spans
  also carry a dated one (`span.metadata.openrouter_generation.model`, such as
  `moonshotai/kimi-k3.1-pro-20261023`), as the bill's `model_permaslug` does.
- **Cached tokens.** OpenRouter sends `gen_ai.usage.input_tokens.cached` and
  `gen_ai.usage.input_tokens.cache_write`, both included in `gen_ai.usage.input_tokens`. spendd
  reads them since 0.1.4; earlier versions price them at the plain input rate.
  Writes to Anthropic's 1-hour cache (`gen_ai.usage.input_tokens.cache_write_1h`) cost twice the
  input rate, more than 5-minute ones; since 0.1.6 spendd prices them at `cache_write_1h`, and
  earlier versions at `cache_write`.
- **Reasoning tokens** are part of `gen_ai.usage.output_tokens` and priced as output, as
  OpenRouter charges them.
- **OpenRouter's own cost.** Spans carry `gen_ai.usage.total_cost`, OpenRouter's charge for the
  call, and spendd checks its own price of each call against it. On the checked requests, with
  and without cache hits, every call matched exactly.
- **The bill.** Over three providers, `reconcile` attributed all of it.
  Open: calls on your own provider keys (BYOK), which were not part of the check.

When you are done: `docker rm -f spendd-otelcol`, and remove the destination in OpenRouter.
