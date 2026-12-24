# Contributing to spendd

Thanks for helping. spendd puts numbers in front of people who pay bills, so getting a
total right, and saying loudly when it cannot be right, matters more than features.

## Before you start

- For a bug, open an issue with the command, the source and the output. For a total that looks
  wrong, use the "Wrong total" template: say which instrumentation library emitted the telemetry
  and what you compared it with. A small OTLP file that reproduces it helps most; remove every
  prompt, completion and other piece of content from it first.
- For a feature or a behaviour change, open an issue first, so we can agree on the shape before
  you write the code. The JSON output (`spendd/v1alpha1`), the FOCUS-style columns, `teams.yaml`,
  the price table format and the exit codes are public contracts, and changes to them are made
  with care.
- For a vulnerability, do not open an issue: see [SECURITY.md](SECURITY.md).

## Development

Everything runs in Docker; no Go toolchain on the host. The Go image is pinned by digest
in the Makefile (`GO_IMAGE`).

```bash
make check                 # the gate: gofmt, vet, staticcheck, tests with -race, shellcheck, actionlint
make test                  # tests only; PKG=./internal/source/... narrows it
make fmt FILES="a.go dir/" # gofmt your own files only
make golden-update         # regenerate golden files after an intended output change
make fuzz                  # fuzz the OTLP decoders (FUZZTIME=30s per target)
make demo                  # the 2-minute demo on fixture data
make example-check         # the Kubernetes capture example against the fixtures
make lab-test              # free: the validation lab's tests and config checks, no key
make prices-check          # the price table against LiteLLM's price list (needs network)
make build                 # ./bin/spendd for this machine
make dist                  # release archives + checksums.txt in dist/
```

## Ground rules

- **Tests first.** Write a failing test, then the change. A bug fix starts with a test that
  reproduces the bug. `make check` must pass before every commit.
- **No prompt content in fixtures.** Test data must not contain real prompts, completions or
  any other content from production telemetry: use synthetic values, and the canary string
  where a test checks that content is never read.
- Review golden-file diffs as carefully as code: they are the output users see.
- **Prices come from the provider's pricing page**, not from another tool's list. A weekly
  workflow runs `make prices-check`, which compares the table with LiteLLM's list and fails on
  any rate that disagrees; confirm the rate on the page in the entry's `source`, then change
  `internal/pricing/prices.yaml` and its `version`.

Design and the reasons behind it: [ARCHITECTURE.md](ARCHITECTURE.md); how the project got here:
[docs/design/](docs/design/).

## Pull requests

- One change per pull request, with a test that fails without it.
- Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/):
  `feat: …`, `fix: …`, `docs: …`, `test: …`, `ci: …`, `chore: …`.
- Update the README or the docs when the behaviour a user sees changes, and add a line to the
  `Unreleased` section of [CHANGELOG.md](CHANGELOG.md).
- No new dependency without a reason; ARCHITECTURE.md justifies each one.
- CI must be green before review.

By contributing, you agree that your contribution is licensed under the
[Apache License 2.0](LICENSE), as the rest of the project is.

## Code of conduct

Participation is governed by the [Code of Conduct](CODE_OF_CONDUCT.md).
