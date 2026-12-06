# Contributing to spendd

Thanks for helping. spendd puts numbers in front of people who pay bills, so getting a
total right, and saying loudly when it cannot be right, matters more than features.

## Development

Everything runs in Docker; no Go toolchain on the host. The Go image is pinned by digest
in the Makefile (`GO_IMAGE`).

```bash
make check                 # the gate: gofmt, vet, staticcheck, tests with -race
make test                  # tests only; PKG=./internal/source/... narrows it
make fmt FILES="a.go dir/" # gofmt your own files only
make golden-update         # regenerate golden files after an intended output change
make fuzz                  # fuzz the OTLP decoders (FUZZTIME=30s per target)
make demo                  # the 2-minute demo on fixture data
make lab-test              # free: the validation lab's tests and config checks, no key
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

## Commits & PRs

- Conventional commits (`feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`, `ci:`).
- CI must be green before review.
- By contributing you agree your contribution is licensed under Apache-2.0.
