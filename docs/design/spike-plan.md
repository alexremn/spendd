# Spike plan

Goal: a 2-minute demo on fixture data that answers "which team, service and model spent what on
LLM tokens, and how much of the invoice is unattributed?" Design decisions live in
[ARCHITECTURE.md](../../ARCHITECTURE.md); market position in [landscape.md](landscape.md).

## Decisions taken up front

| Decision | Choice | Why |
|---|---|---|
| Language / deps | Go 1.27, `go.opentelemetry.io/collector/pdata` for OTLP, `go.yaml.in/yaml/v3`, stdlib otherwise | pdata is the reference OTLP JSON + protobuf decoder (hex IDs, string int64s); hand-rolling it is the risky part |
| CLI | stdlib `flag`, subcommands `analyze`, `reconcile`, `version` | three commands do not need a framework |
| Money | `math/big.Rat` | exact and order-independent → deterministic golden files |
| Semconv pin | commit SHA of `semantic-conventions-genai` | upstream has no release yet |
| Token metric | new `gen_ai.client.inference.usage.*` counters first, `gen_ai.client.token.usage` as deprecated fallback | the original spec's metric was removed from the pinned spec |
| Billing export | Anthropic cost report JSON + a normalised CSV | best-documented provider export has no CSV; the CSV schema is ours so nothing is guessed |
| FOCUS | v1.4 columns + `x_` columns | latest ratified; 1.5 (AI columns) is only a candidate |
| `teams.yaml` | cardinalityd's format: its `internal/attribution` copied unchanged | one file format for both tools; copied, not imported, as the original spec asks. The spike began with its own format because cardinalityd did not exist yet |
| Toolchain | everything through `make` in Docker | no host Go |

## Milestones

Each ends with `make check` green and a commit.

1. **Skeleton** — module, Makefile (Docker), CI, package stubs, docs.
   → verify: `make check` passes on an empty tree.
2. **Vertical slice** — `spendd analyze --source otlp-file` → table. Span extraction, count-once
   for spans, pricing, teams.
   → verify: unit tests per package + one end-to-end run on a fixture.
3. **Metrics** — new counters, deprecated histogram, embeddings histogram; delta + cumulative;
   per-service signal selection.
   → verify: table tests for temporality, resets, re-delivery, family preference.
4. **Outputs** — versioned JSON, FOCUS-style CSV, `--group-by`.
   → verify: golden files.
5. **OTLP/HTTP source** — bounded capture on loopback, protobuf + JSON, gzip, size limits.
   → verify: in-process receiver test posting both encodings.
6. **Reconcile** — Anthropic cost report + normalised CSV → attributed vs unattributed by model and day.
   → verify: unit tests + golden.
7. **Golden suite** — fixtures: new names, old names, retry storm, unpriced model, agent parents,
   content canary.
   → verify: `make check`; `make golden-update` regenerates.
8. **Hardening** — Go + security review, fix findings, fuzz the decoders briefly.
9. **Exit** — `make demo`, README, [spike-result.md](spike-result.md).

## Out of scope (per the original spec)

GPU collection (interface only), `spendd diff` / budgets, serve mode, UI, enforcement, any storage
of prompt or completion content.
