# Cloudflare relay host

`entry.mjs` serves the receiver frontend and routes `/v2/ws?share_id=...` to a SQLite
`ShareRelayObject`. A separate console origin reaches the SQLite `AccessObject` authority.
The shared `relay-access` crate owns credential and enrollment transitions; `relay-core`
consumes one-operation registration grants without knowing about HTTP or accounts.

On `full` deployments, `/v2/pairing` uses a separate SQLite `PairingObject`.
Access checks the sender's device on connection and revalidates long-lived sockets
before their five-minute grant expires. Receivers need no credentials.

Fresh REGISTER supplies `Authorization: Bearer <access_key>`. The edge stores only its
digest on the socket; admission checks current credential status for every fresh registration.
Committed registrations retain principal and credential attribution. RESUME and signed STOP
keep independent authority, and frame forwarding performs no account lookup. Revocation can
also queue durable termination of the credential's existing shares, preventing later RESUME.
The share object retires stale credential mappings asynchronously after a failed registration,
STOP, or grace expiry. Each storage lifetime has a distinct epoch so delayed cleanup
cannot retire a later registration.

A new socket alone creates no share table. Registration persists the endpoint identity
and connection allocator before consulting Access. Session watermarks and established
socket attachments survive hibernation. Opaque payloads never enter SQLite.
Alarms expire STOP receipts and reclaim idle storage once sockets, authority and
registration cleanup are gone. Administrative revocation fences remain durable.
Each share has two sender slots (active owner plus replacement overlap), seven receiver slots, and a separate eight-socket control reserve.
Do not delete storage to update code.

## Deployment and local validation

Use the [GitHub Actions deployment guide](../../../docs/deploy/cloudflare-relay.md).
It provisions separate console/receiver origins, installs `OWNER_PASSWORD`, and prints
`wind relay onboard <url>`. Password rotation invalidates administrator sessions, preserving
client credentials. Discovery is at `/.well-known/windshare`.

With Go, the Rust Wasm target and `worker-build` installed, run from this directory:

```sh
npm ci
npm run test:access
```

This builds the actual Wasm host and uses local workerd/SQLite to test approval, cancellation,
request isolation, credential revocation, password rotation, automatic client installation,
and administrative termination through production Go protocol clients. `make rust` covers
kernel/native tests, coverage, Clippy and Wasm builds; `make hygiene` covers deployment contracts.
The opt-in [live deployment smoke](../../../docs/validation.md#ordinary-github-ci) checks both
hosting modes and retained credentials/storage across updates.

Browser recovery scenarios remain opt-in:

```sh
cd ../../../web
pnpm exec playwright test --config playwright.cloudflare.config.ts
```

They own isolated Workers, temporary credentials and SQLite, exercise receiver isolation,
reset/redeployment during downloads, and remove their resources afterward. Evidence is stored
under `web/test-results/cloudflare/`. See [Preview evidence](tests/preview-evidence.md),
[capacity evidence](tests/capacity-evidence.md) and the [Preview runbook](../../../docs/skills/cloudflare-worker-previews-skill.md).
The test-only `tests/entry.mjs` adds authenticated observation/reset endpoints; production
entrypoints never expose them. Preview probes use a console-created access key in
`WINDSHARE_RELAY_ACCESS_KEY` and the separate test secret in `WINDSHARE_RELAY_PREVIEW_SECRET`.
