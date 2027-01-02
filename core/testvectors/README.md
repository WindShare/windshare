# Cross-runtime contracts

This directory contains interoperability contracts for wire messages, bootstrap
descriptors, content payloads, capability links, paths and diagnostics.
Go generates protocol vectors; TypeScript and Rust consume the relevant cases.

Scheduling and retry policies belong to each receiver. Their regressions live in
`core/transfer/lanescheduling/` and `web/test/content/`, without requiring identical
forecasts or timing. Authentication, revision identity and the meaning of completed
or recoverable output remain correctness requirements in every runtime.

Browser output bindings, persistence records and UI policies belong to `web/`.
Their fixtures live in `web/test/fixtures/output/`; native checkpoint behavior is
tested in `osfs/`.

## Generate and verify

Run `make vectors-update` to regenerate shared vectors, then `make vectors` for
non-mutating verification. `inventory.txt` is the exact, sorted JSON allowlist.
Web consumers run under `make web`; Rust consumers run under `make rust`.

## Contract families

- `receiver-recovery.json` separates the current link's `decision` from the original checkpoint's
  `progress`. Each key in `current.outcomes` names a candidate in one attempt. A null `original`
  means the checkpoint has no saved scope. `refusalReason` pins feedback when routes agree.

- `v2-*`: capability links, signed bootstrap descriptors, authenticated sessions,
  canonical content payloads and protocol semantics.
- `pairing.json` covers pickup codes, frontend discovery, service endpoints, SPAKE2 role identities,
  and the service/slot binding for the `w` salt and confirmation AAD (base64).
- `pairing-wire.json` pins the four directions of the pairing service protocol
  (hex), including malformed frames. Browsers consume only the two `/join` directions.
- `pairing-derive.json` pins [v1 password scalars](../../docs/plans/short-code-pairing/plan.md#协议与授权)
  as 32-byte big-endian hex, calculated independently with Python hashlib and integer arithmetic.
- `spake2-points.json` pins the WindShare edwards25519 peer point policy for both roles.
- `spake2-rfc9382.json` pins the four [RFC 9382 Appendix B](https://www.rfc-editor.org/rfc/rfc9382.html#appendix-B)
  transcripts and confirmation outputs independently of the Go generator.
- `ed25519-acceptance.json`: independent public-key and signature acceptance decisions
  shared by Go, TypeScript and Rust.
- `diagnostic-correlation-v1.json`: protocol/session/path/lane identities and their
  canonical diagnostic projections.
- `turn-control.json`, `path-policy.json` and `envelope-sample.json`: TURN control
  bodies, Unicode 15 logical path policy and vector envelope conventions.

Byte representations follow each file's established encoding. Integers beyond
JavaScript's safe range use decimal strings. The envelope `version` describes the
fixture format; each case's `kind` identifies the contract.
