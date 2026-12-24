# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- [`examples/kubernetes-capture`](examples/kubernetes-capture/README.md): a Collector that captures
  a copy of a cluster's GenAI telemetry for `spendd`, without prompts or completions.

## [0.1.8] - 2026-12-22

### Added

- Prices for Claude Opus 5.6, Claude Sonnet 5.6 and GPT-6.3 Astra, and cache-write prices for
  GPT-6 Sol and the GPT-5.6 models. The table was checked against the providers' pages again.
- A warning counts the calls whose prompt is long enough for the provider to charge more than the
  table's price (Claude Haiku 5.5 over 100,000 tokens, most OpenAI models over 272,000). Price files
  can set the size with `long_context_over`.
- The cost check also covers calls through LiteLLM, against the token costs that its default
  OpenTelemetry integration puts on its spans.
- With `--count-from spans`, a warning names each service that reports tokens only in metrics and
  is therefore left out, and spans are checked against metrics as in `auto`: a sampled service was
  silently too low.

### Fixed

- A gateway's record that names no provider (LiteLLM's) was counted next to its caller's when
  trace context between the two was lost. The response ID now joins them.
- Cached tokens of calls through a gateway whose span has no attribute for them (LiteLLM's) were
  priced as plain input: for Claude, cache reads at 10 to 40 times their price. They are now taken
  from the calling span when both report the same input. When the totals agree but it is not known
  which call the cached tokens belong to, a warning says so. Before 0.1.7 calls through LiteLLM were
  unpriced, with a warning; 0.1.7 priced their cached tokens too high without one.
- Writes to Anthropic's 1-hour cache that the Anthropic SDK's own tracing reports
  (`anthropic.usage.cache_creation.ephemeral_1h_input_tokens`) are priced at the 1-hour rate, not
  the 5-minute one.

## [0.1.7] - 2026-12-21

### Added

- `spendd reconcile` reads responses of Anthropic's Usage and Cost Analytics API
  (`--billing-format anthropic-analytics-cost`, detected automatically). It has the current day as
  well as ended ones, and `reconcile` warns when the account is charged something other than list
  price or when the bill's last day may still be missing calls.

### Fixed

- A gateway's record that names no provider takes the provider of the calling span around it.
  LiteLLM sends `gen_ai.system` as an empty string, so calls through it were left unpriced.
- Cache tokens under OpenLLMetry's older names, `gen_ai.usage.cache_read_input_tokens` and
  `gen_ai.usage.cache_creation_input_tokens` (still sent by 0.47.x), are read as cache reads and
  writes. They were priced as plain input.
- The check of spans against a service's metrics no longer warns falsely when the two name the
  provider in different case (OpenLLMetry 0.47.5: `Anthropic` and `anthropic`), when the
  service reports one response on two spans (LangChain's and the SDK's), or when its metrics
  leave cached tokens out of input while its spans include them.

## [0.1.6] - 2026-12-18

### Changed

- The OpenRouter guide's bill step renames the bill's providers (routing slugs such as
  `amazon-bedrock`) to the names in the spans, and keeps only the days the capture covers. It was
  checked against a real bill, which `reconcile` matched in full.

### Fixed

- Writes to Anthropic's 1-hour cache are priced at their own rate, twice the input price, not at
  the 5-minute cache-write rate (1.25x). They have a new token type, `cache_write_1h`, and price
  tables a matching `cache_write_1h` rate; spendd reads the count from OpenRouter Broadcast
  (`gen_ai.usage.input_tokens.cache_write_1h`). Without that rate they are reported as unpriced.
  The embedded table has it for every Anthropic model, and its version is now 2026-12-18.

## [0.1.5] - 2026-12-16

### Added

- A cost check: spendd prices each call that reports its own cost (`gen_ai.usage.total_cost`, sent
  by OpenRouter Broadcast) and compares the two. The table shows a `Cost check:` line, the JSON a
  `cost_check` object, and calls more than 0.1% off are warned about per provider and model.

## [0.1.4] - 2026-12-16

### Fixed

- Cached input tokens sent through OpenRouter Broadcast (`gen_ai.usage.input_tokens.cached`,
  `gen_ai.usage.input_tokens.cache_write`) are priced as cache reads and writes, not as plain
  input. On a real capture this overstated cached Claude calls by 48%.

### Changed

- `docs/openrouter.md` follows a first real capture: rows are named by the provider OpenRouter
  routed to, and price entries come from the spans' own rates.

## [0.1.3] - 2026-12-16

### Security

- Built with Go 1.27.5, which fixes denial-of-service advisories in `net/http` and
  `encoding/json` (GO-2026-7038, GO-2026-7049, GO-2026-7051, GO-2026-7052).

### Changed

- `go.opentelemetry.io/collector/pdata` 1.72.0 → 1.73.0.

## [0.1.2] - 2026-12-09

### Added

- `docs/openrouter.md`: checking spendd against an OpenRouter bill, from Broadcast traces and
  the activity API.
- `make prices-check`, run weekly in CI: every rate in the embedded price table compared with
  LiteLLM's price list, failing on any that disagrees.

### Fixed

- Claude Fable 5 and Claude Mythos 5 cache reads are priced at $1 per 1M tokens, as Anthropic
  lists them, instead of $0.25 (the 5.1 rate). Price table version `2026-12-09`.
- The Homebrew cask's quarantine step uses `postflight_steps` instead of the deprecated
  `postflight` (as cardinalityd does).

## [0.1.1] - 2026-12-09

### Added

- Each release archive has a build provenance attestation (`gh attestation verify`), and a
  release updates the Homebrew cask (`brew install alexremn/tap/spendd`).
- Release notes are this file's section for the tag.

### Fixed

- `teams.yaml`: a fractional `version` such as `1.9` is refused instead of being read as `1`
  (re-synced with cardinalityd v0.2.1).

## [0.1.0] - 2026-12-06

### Added

- `spendd analyze`: cost by team, service, model and token type from OpenTelemetry GenAI
  spans and metrics, read from Collector file-exporter output (gzip and stdin work) or a
  bounded OTLP/HTTP capture; `table`, `json` (`spendd/v1alpha1`) and FOCUS-style `focus-csv`
  output.
- `spendd reconcile`: telemetry cost against the provider bill (Anthropic cost report, or a
  `date,provider,model,cost_usd` CSV), with the unattributed gap per model and day.
- Tokens counted once: re-delivered spans, wrapper spans, duplicate response IDs and
  span-versus-metric overlap are excluded and every exclusion is reported; what cannot be fixed
  (sampling, backwards counters, refused requests) is a warning with the numbers.
- Team attribution from a `teams.yaml` in cardinalityd's format; an embedded, dated price
  table that `--prices` can override or extend; cache-read, cache-write and reasoning tokens
  priced as their own types.
- Prompt and completion content is never stored or printed: only an allowlist of attributes
  is kept from each span or data point.
- `spendd version` prints the pinned GenAI semantic conventions, price table and FOCUS version.
- Release archives for Linux, macOS and Windows with `checksums.txt`, and a multi-arch
  container image at `ghcr.io/alexremn/spendd`.

### Fixed

Found by the pre-release audit of 2026-12-06.

- `focus-csv` no longer drops warnings: they go to stderr as `spendd: warning: …`.
- Deprecated `gen_ai.client.token.usage` points are ignored only for the token kinds that
  current-generation metrics report, instead of for every kind.
- Re-delivered span copies that disagree give the same result in any input order; identical
  metric points dropped as re-deliveries, several cumulative values at one instant and counters
  without a start time are warned about; several values at one instant are no longer collapsed.
- A span ending exactly at midnight is booked on the day that ended, as metric points are.
- Reconcile: telemetry on credit rows is totalled (`credit_attributed_usd`); identical CSV rows
  are warned about; a row with unpriced tokens is never `matched` (new `partially_unpriced`);
  zero-cost bill lines without telemetry get no row; a BOM before a JSON cost report is accepted.
- File input limits each request to 16 MiB decoded (a small gzip file could use gigabytes), skips
  a request cut off at the end of a file and empty files with a warning.
- The OTLP/HTTP receiver reads a body (at most 16 at once) before it waits for a decode slot,
  counts every refused request, accepts `Content-Encoding` in any case and `x-gzip`, and holds at
  most 1 million records.
- `--prices` refuses YAML aliases, a second document, an empty table and absurd rates; an undated
  entry replaces every embedded entry of its model; only real dates are stripped from model names.
- Errors about `teams.yaml` and price files no longer quote file content.
- Flags may follow FILE arguments; `--version` and `help COMMAND` work; `go install` builds report
  their module version.
- `teams.yaml` handling re-synced with cardinalityd `b3171ff` (owner names over 1,024 bytes refused).
- Price table: 22 models added (Claude Fable 5/5.1, Mythos, Opus 4–5, Sonnet 4–5; GPT-6.2, GPT-5.6,
  GPT-5.1/5.2), all rows re-verified on 2026-12-06.
