# Performance diagnostics

Local benchmarks and runtime performance notes. See [Validation](validation.md) for gates and [Diagnostics](diagnostics.md) for tracing.

## Benchmark runner

`internal/perfevidence` runs Go benchmarks (`GOWORK=off`, fresh `go test -benchmem` per sample) and checks oracles:

```powershell
$env:GOWORK = 'off'
go -C internal/perfevidence run ./cmd/perfevidence -list
go -C internal/perfevidence run ./cmd/perfevidence -workloads ready-real-disk -samples 5 > performance.json
```

Omit `-workloads` for all 7 default Go workloads (pass `-repository` outside the repo).

| Workload | Package | Scope / key oracle |
|---|---|---|
| `ready-scaling` | `core/liveshare` | `0`-`1M` virtual descendants; `descendant-fs-ops/op = 0` |
| `ready-real-disk` | `core/liveshare` | Fresh vs. reused disk readiness (`20x`) |
| `content-file-local` | `core/content/records` | Block prepare/fill/decode (`1 KiB`-`4 MiB`); `1` block/op |
| `multi-lane` | `core/transfer` | `1`-`8` lanes (`64 KiB`/`1 MiB`); `retained-plaintext-B = 0` |
| `wide-catalog` | `core/catalog` | `10k`/`100k` entries; peak/retained bytes |
| `relay-registration-wire` | `transport/relayv2` | Registration wire cost; `3` writes / `2` reads |
| `pion-chunk-transfer` | `transport/webrtc` | Pion framing (`1 KiB`-`4 MiB`) and buffer bounds |
| `native-receive-continuation` | `integration/relayv2` | Opt-in (Go + Rust); loopback relay + real output |

- **Output**: stdout is JSON (env, samples, p50/p95, oracles); stderr is JSONL milestones; any failure exits non-zero.
- **Scope**: In-memory workloads exclude disk/network I/O (heap profiles for live memory, `B/op` for allocations). In `core/content/records`, compare `BenchmarkFileLocalBlock` vs. `BenchmarkPrepareAndFillBlock` for decode cost (`BenchmarkDecodeBlockCopy` for copy decode).
- **Baselines**: Save `git rev-parse HEAD`; keep host, toolchain, build profile, and volume fixed.

## Native relay throughput

Build release `relay-native` and set `WINDSHARE_RELAY_BENCH_BINARY` (omit `.exe` on Linux):

```powershell
Push-Location relay-rust
rustup run stable cargo build --release --locked -p windshare-relay-native --bin relay-native
Pop-Location
$env:WINDSHARE_RELAY_BENCH_BINARY = (Resolve-Path relay-rust/.target/release/relay-native.exe).Path
go test ./relay-rust/tests/_goclient -run '^$' -bench '^BenchmarkNativeRelayThroughput$' -benchtime=8192x -count=4
```

Verifies bidirectional FIFO over 8,192 frames (`16`/`64 KiB`, default capacities); reports feedback/frame and sends `> 1 ms` (socket + credit wait). Drop sample 1 as warmup and compare medians. Swap `-bench '^BenchmarkNativeRelaySignalingLatency$'` for `2 KiB` latency. In-memory only (no crypto, disk, or WAN).

## Native relay reconnects

Uses `WINDSHARE_RELAY_BENCH_BINARY`; loopback proxy header models shared vs. distinct IPs under anonymous limits:

```powershell
go test ./relay-rust/tests/_goclient -v -count=1 -run '^TestNativeRelayReconnect$' -reconnect-shares=32 -reconnect-waves=50
go test ./relay-rust/tests/_goclient -v -count=1 -run '^TestNativeRelayReconnect$/^distributed$' -reconnect-shares=512 -reconnect-waves=4
```

Times `REGISTER`, `JOIN` (descriptor), and `STOP` (durable receipt) against idle senders and `RESUME` storms (`-reconnect-offline=2s` delays recovery). Check first-attempt success before success-only P50/P95/P99, plus relay refusals and dial errors. Excludes retries, TLS, proxy, and WAN.

## Native receive continuation

Opt-in (Go + Rust) over loopback relay and real filesystem output:

```powershell
go -C internal/perfevidence run ./cmd/perfevidence -workloads native-receive-continuation -samples 3 > native-receive.json
```

Transfers and verifies a `16 MiB` file: `uninterrupted` measures published `MB/s`; `reopened` cuts the relay after the first range and reports `resume-ms/op`, `reused-B/op`, and `redownloaded-B/op`.

## Content paths

Go and Web replay [delivery-workloads.json](../testdata/transfer/delivery-workloads.json) on virtual clocks (no I/O) covering folder deadlines, Web lookahead, queueing, duplicates, and multi-path speedup:

```powershell
go test ./core/session/internal/sessioncore -run TestDeliveryWorkloads
pnpm -C web exec vitest run test/content/delivery-workloads.test.ts
```

- **Allocation & frontier**: Eligible lanes are ranked by throughput, latency, and in-flight load (`10%` direct preference). Blocking output frontiers can override ranking (`frontier_basis`). Probes and direct trials stay bounded (one active, rate-limited, backed off when inconclusive; off for previews and idle tasks).
- **Buffers & rescues**: Network slots refill independently of output within read-ahead (`4x` reader concurrency, `64 MiB` output) and a `64 MiB` block pool (cache borrows unreserved space). Stalled frontiers may trigger up to 2 duplicate rescues without extending silence deadlines.
- **Control routing**: Directory, revision, and lease RPCs use a separate latency router (per-kind samples, handshake-seeded on native, plus queue load) and never probe by duplication.
- **Traces**: Check `content_scheduling` / `content_delivery`, `request_scheduling` (native: `protocol_operation.request_scheduling`), and `transfer_progress.received_object_bytes` (only verified writes advance saved progress and ETA).

## Runtime notes

- **Progressive discovery**: Directory generations stay in memory (wire pages + `NodeRecord`s under bounded budgets, no spill files). On stalls, compare file-queue starvation vs. directory latency (`completed == discovered` can mean discovery lags).
- **Browser receive buffer**: Desktop Chromium (Windows/Linux) adds a receive-only `max-bundle` video transceiver (no media) for a larger shared UDP buffer; description errors disable it per session. `receive-buffer` facts report negotiation, not kernel size. Interop check: `pnpm --dir web run test:browser:interop --project chrome --headed`.
- **Browser folder saving**: `4` concurrent reads and `4` revision opens; direct saving holds up to `6` local files through commit (extra slots for single-fragment files) with Web Locks and IndexedDB checkpoints. Sender capacity refusals pause prefetch under a `60 s` probe budget (resets on progress; timeout pauses resumable tasks, fails Portable). Inspect `file_pipeline` and compare identical completion boundaries (download-manager handoff != confirmed save). See [Browser downloads](browser-downloads.md).
- **Windows native output**: Opening a root verifies the handle and probes atomic no-replace rename once (no path cache); child ops use handle-relative `NtCreateFile`. See [Native output](native-output.md).
