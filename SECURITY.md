# Security Policy

## Supported Versions

spendd is pre-1.0. Only the latest tagged release receives security fixes.

| Version | Supported |
|---------|-----------|
| latest release | yes |
| older tags | no |

## Reporting a Vulnerability

Report it privately through GitHub: **Security → Report a vulnerability** on this repository
([private vulnerability reporting](https://github.com/alexremn/spendd/security/advisories/new)).
Do **not** open a public issue for a vulnerability.

Say which version, command and source you used, what an attacker controls (a span or metric
attribute, an OTLP request, `teams.yaml`, a price table, a billing export), and what they gain.
A reproduction helps most. You will get an answer as early as possible, within a week at the
latest; a fix and an advisory follow once the problem is confirmed.

## Scope

- **The OTLP/HTTP receiver (`--source otlp-http`) is unauthenticated and plaintext by
  design.** Anyone who can reach it can add usage to the result or exhaust its memory. It
  listens on loopback by default and is meant for loopback or a network you trust; exposing
  it elsewhere is outside the threat model. Request size limits (4 MiB on the wire, 16 MiB
  decoded) and refused-request reporting are in scope: a way around them is a vulnerability.
- **Telemetry, `teams.yaml`, price tables and billing exports are untrusted input.** A crash,
  hang, unbounded memory use or a wrong total that can be triggered by crafted input in any
  of them is a vulnerability.
- **Prompt and completion content must never be stored or printed.** Any path by which
  content from a span, event or log payload reaches an output, an error message or a file
  is a vulnerability.
- The validation lab (`lab/`) is a test harness, not part of the released binary or image.
