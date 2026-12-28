# Performance diagnostics

Performance reports are local diagnostics. Correctness and release remain owned by the gates in
[Validation](validation.md).

## Run

From the repository root:

```powershell
$env:GOWORK = 'off'
go -C internal/perfevidence run ./cmd/perfevidence -list
go -C internal/perfevidence run ./cmd/perfevidence -workloads ready-real-disk -samples 5 > performance.json
```

Disabling ambient Go workspaces keeps the isolated evidence module's dependency graph reproducible;
the runner applies the same setting to benchmark child processes. The developer provides the local Go
toolchain; the runner does not install or update it. Use
`-repository` only when the repository cannot be resolved from the current directory. An empty
`-workloads` value runs all seven maintained workloads. Each sample directly executes:

```text
go test -run '^$' -bench '^BenchmarkName$' -benchmem -benchtime=... -count=1 -timeout=15m ./package
```

The workloads cover liveshare ready scaling and real-disk readiness, file-local content, multi-lane
transfer, wide catalog materialization, relay registration wire cost, and Pion chunk transfer. Exact
benchmark rows, metrics, and behavioral oracles are versioned with the runner.

Cache insertion timing excludes prior capacity admission and partitioning.
Multi-lane timing includes those costs and attempt settlement, at 64 KiB and the
default 1 MiB block size. Adaptive duplicate fetches are reported; retained
plaintext must reach zero after all attempts settle. Native plaintext budgets
charge each attempt, cached block and delivery by logical file bytes. Shared
views can retain a record prefix and allocator padding until the last reader
releases them. Use heap profiles for live memory and B/op for cumulative allocations.
These in-memory workloads exclude network and disk throughput.

## Native relay throughput

Build the release relay and run the opt-in real-socket benchmark with both Go
endpoints at their default receive capacities:

```powershell
Push-Location relay-rust
rustup run stable cargo build --release --locked -p windshare-relay-native --bin relay-native
Pop-Location
$env:WINDSHARE_RELAY_BENCH_BINARY = (Resolve-Path relay-rust/.target/release/relay-native.exe).Path
go test ./relay-rust/tests/_goclient -run '^$' -bench '^BenchmarkNativeRelayThroughput$' -benchtime=8192x -count=4
```

On Linux, use the binary path without `.exe`. Each sample verifies payload bytes
and FIFO order over 8,192 frames, in both directions at 16 KiB and 64 KiB.
Treat the first sample of each case as warmup and report all remaining samples
and their median. Compare identical release relay binaries and benchmark drivers.
The metrics include feedback controls per data frame and sends exceeding 1 ms;
send duration includes socket work and credit waits, not just credit waits.
Run the same command with `-bench '^BenchmarkNativeRelaySignalingLatency$'` to measure delivery of one 2 KiB frame at a time.
This isolates transport into memory, without encryption, disk output or WAN
latency. In `./core/content/records`, `BenchmarkFileLocalBlock` measures direct
record preparation, an in-memory payload fill and owned decode. Compare it with
`BenchmarkPrepareAndFillBlock` to isolate decode cost. `BenchmarkDecodeBlockCopy`
measures the defensive-copy API for reusable inputs.

## Native relay reconnects

Use the release binary and `WINDSHARE_RELAY_BENCH_BINARY` above. Each topology
starts a private loopback relay and waits for its next minute-level load summary.

```powershell
go test ./relay-rust/tests/_goclient -v -count=1 -run '^TestNativeRelayReconnect$' -reconnect-shares=32 -reconnect-waves=50
go test ./relay-rust/tests/_goclient -v -count=1 -run '^TestNativeRelayReconnect$/^distributed$' -reconnect-shares=512 -reconnect-waves=4
```

The trusted loopback proxy header models one shared IP or distinct IPs under
the same anonymous limits. Leave room for six extra senders during setup.
Each wave measures two fresh registrations, two JOINs to live shares and two
independent STOPs, first with idle senders online and again alongside simultaneous
RESUMEs. Set `-reconnect-offline=2s` to delay recovery after disconnect.

Compare first-attempt success rates before reading success-only P50/P95/P99
from the shared start. JOIN checks the descriptor and STOP requires a durable
receipt. Short runs show very few tail samples. Match failures against the
process-wide refusal counts. TCP dial failures can precede relay admission.
Setup and paced repairs are excluded. This workload omits client retry policy,
TLS, proxy overhead and WAN latency.

## Native receive continuation

Run the opt-in workload with Go and stable Rust installed. It uses the native integration
fixture's loopback relay and real filesystem output.

```powershell
go -C internal/perfevidence run ./cmd/perfevidence -workloads native-receive-continuation -samples 3 > native-receive.json
```

Both scenarios transfer the same deterministic 16 MiB file with a fresh receiver and destination.
`uninterrupted` measures published file bytes per second from job start to publication.
`reopened` retires the handle and cuts the relay connection after the first accepted range.
It measures the time from the cut to the first authenticated payload accepted by the range sink,
the checkpoint bytes readmitted, and the received prefix bytes delivered again. The byte count
covers application payload, with the cut placed between ranges to avoid in-flight fragments.
Every iteration verifies the published file.

For a before/after comparison, run the same workload from both revisions with the test harness
present in each checkout. Save each report with its `git rev-parse HEAD` and keep the toolchain,
relay build profile, and output volume fixed. Compare the median `MB/s` from `uninterrupted`
and the three recovery metrics from `reopened`.

## Progressive discovery

Each directory generation commits immutable wire-encoded pages and sender-private `NodeRecord` entries directly in memory under bounded process, share, and session budgets, without temporary disk files or external spill storage.

When a folder download pauses, compare file-queue starvation with directory request latency.
A completed-file count equal to the discovered-file count can mean discovery has fallen behind;
it does not imply the entire selected folder is complete.

## Content paths

Go and Web replay the same [delivery workloads](../testdata/transfer/delivery-workloads.json)
with virtual clocks. Run `go test ./core/session/internal/sessioncore -run TestDeliveryWorkloads`
and `pnpm -C web exec vitest run test/content/delivery-workloads.test.ts`.
Folder deadlines cover opening files, transferring data and simulated publication.
Web uses the actual transfer job so revision lookahead affects lane selection.
For 200 and 300 files, `webPipelineMaxMs` requires at least a 25% reduction
from the pre-lookahead times of 10,785 and 15,604 ms, respectively.
Narrow links also bound payload queueing after the response delay. Stream and isolated
reply cases bound redundant fragment bytes. The parallel case must beat the
fastest link alone. These budgets allow different routing decisions and exclude real I/O.

Route permission controls which paths may carry content. A receiver-wide allocator assigns different
queued blocks using measured throughput and outstanding bytes. A 10% cost premium favors direct
paths for close estimates. With only a lone small reply, a bulk trial needs a measured
queue long enough to cover stream startup and the trial's full reservation. Web
includes observed latency beyond the reservation cap. A slower partial sample
does not bypass this rule. This also applies to probes. Overlapping replies grow credit
by at most the smaller payload. Only an ordered reply accounting for the entire
interval's payload can price pending and new work against a measured stream or live prefix.
Web separates startup from payload time and bounds ranking by the shortest observed
first receipt. Bulk trials keep the stream's own first-fragment delay. Overlapping
replies can grant credit even when staggered starts obscure the delivery rate.
The last timed pair on an idle path can price one revalidation at a penalty.
On Web, replies separated by a single clock tick can support a trial but cannot
establish a slow bulk rate. A pending stream can defer a competing allocation
until its original bootstrap deadline. Other ready work continues.
Web uses spare capacity for ordinary read-ahead only when the block can arrive
before consumption. With fresh rates on both paths, it must also arrive by the
time the primary path could finish the requested range. Probes use the same
range estimate, allowing longer ranges to absorb a failed probe and redelivery.
Probes use read-ahead or another file's frontier, reserving the two oldest frontiers per priority
for normal allocation. Preview frontiers never become probes. When a measured stream
is out of credit, Web includes earlier eligible frontiers in the cost of waiting
before probing a path with timed replies.
Only one exploratory allocation can be active. Ordinary probes share a five-second interval.
If a competing request wins before first receipt, the losing lane may retry sooner on a measured
stream's read-ahead beyond the next output block. The shared interval still applies.
Normal allocation does not require a successful sample.

Optional direct-path trials grant 12 seconds of accelerated sampling. Already assigned work
may settle for up to 12 additional seconds; expiry never renews the sampling grant.
Inconclusive trials retry after 15, 30, then at most 60 seconds. Baseline path replacement,
progress-counter reset, or 10 seconds without network demand rearms exploration; a measured
result clears inconclusive history. Initial connectivity and recovery keep their own policy.

Each lane starts with one cold request. While all paths are receiving small samples,
Web can use the top-ranked direct path immediately if it has credit and its live
pace would finish the block before the forecast becomes overdue. Overlapping replies
can grow the window by one reply at a time, bounded by their spacing. Only timed continuation
bytes establish throughput. Short tails accumulate across responses, excluding idle time.
Ranking retains observed latency when reservations reach the bootstrap cap.
Cold starts can add one response round trip before filling a fast lane. Idle lanes use their
last measured rate at a penalty for one revalidation. Cancellation releases queued admission
without starting a protocol inactivity deadline. Browser `content_scheduling.admission`
records include the wait, unfinished bytes and receipt-based admission estimate.
Fragment accounting wakes admission only on a blocked-to-ready
transition; completion, capacity release, and route changes retain their own notifications.

Network slots refill independently of ordered output. Read-ahead is bounded by four times each
reader's concurrency and a 64 MiB output buffer budget. A separate 64 MiB block buffer pool covers
shared results, request attempts, and idle cache. Cache borrows unreserved space; its retention limit
can be reduced to zero without restricting transfers. Budget offers rotate between readers. A blocked
output frontier can trigger one duplicate rescue. Up to two rescues may run concurrently.
Reply spacing can veto a speculative duplicate without extending the silence deadline.
After twice the initial forecast or bootstrap interval, whichever is longer, an idle
measured lane can rescue a confirmed slowdown early. The expected savings must cover
one full alternative delivery after discounting stale throughput.
Traffic on the same lane defers latency-based first-receipt races without
resetting the block's silence deadline. An overdue stream may try a response-only lane when
its projected wait exceeds twice the elapsed time and no stronger rescue is available.
Canceled attempts retain lease ownership until they settle. Idle downloads generate no probes.

Directory, revision, and lease requests use a separate latency router with per-kind response samples,
pending request reservations, and content queue estimates. Each block reserves its own cost.
Concurrent waits overlap less as unseen bytes approach a full observed reply. Transfer work drains
only on receipt or release. Control requests are never duplicated
for measurement. Inspect `request_scheduling` for request costs/outcomes and `content_scheduling` for
independent allocations and rescues; connection status alone does not identify a transfer bottleneck.
Browser download speed samples received sealed-object bytes, including repeated attempts, separately
from verified output progress. Only new output writes support completion estimates; receipt never
advances saved or resumable coverage. Product receipt updates are limited to four per second, and
`transfer_progress.received_object_bytes` exposes this distinction in traces.

Native control routing seeds each physical lane from its authenticated handshake, then measures
per-kind responses before caller processing. Pending requests and queued content affect selection;
30-second-old response samples return to the handshake estimate without probes or startup waits.
Native `protocol_operation.request_scheduling` records the selected lane's response estimate,
queued content, pending requests, and expected completion time. Explicit operation routes and
content route permissions retain their own authority.

## Browser receive buffer

Desktop Chromium on Windows/Linux negotiates one receive-only video transceiver alongside
the DataChannel, with `max-bundle`, to obtain Chromium's larger shared UDP receive buffer.
It captures and sends no media. This is an implementation-specific compatibility measure;
`receive-buffer` provider facts report selection/negotiation, not a measured kernel buffer size.
Native description failures disable it for subsequent attempts in that receiver session;
ordinary recovery budgets and relay availability still govern progress.
Other browsers/platforms use data-only negotiation. Recheck browser/Pion interop after browser
upgrades (`pnpm --dir web run test:browser:interop --project chrome --headed` selects installed Chrome).

## Browser folder saving

Folder and browser-workspace downloads allow four concurrent file reads and four revision preparations.
Direct folder saving can hold six local files through commit. Only files that fit in a single
fragment can take the extra places, in queue order. Single-block files leave the preparation
window on writer admission, streams after lease handoff. Streams keep their place while retries save new bytes.
At read demand, due retries and checks of early locks, unavailable revisions or
timeouts precede new opens. Prepared files keep writing. If a check overtakes queued
files and still finds a lock, it yields to them before one final check.
Start one file ahead and grow on successful probes. A capacity refusal suspends
prefetch, including during commit. Only refusals at read demand reduce ordinary
parallelism. When all remaining work needs sender capacity, retries share one
backed-off probe and a 60-second budget including probe latency. Local backoff
can shorten once to fit a final round trip, respecting the sender's retry delay.
A usable lease suspends the clock. New bytes or a file commit reset the budget. On timeout,
resumable downloads pause and Portable fails. The `file_pipeline` trace reports
concurrency, capacity wait time, probes and timeouts. `admission_waits` counts
waits for joint read and writer admission, including FIFO blocking.
Direct folder saving uses per-task Web Locks and IndexedDB checkpoints.
Compare runs across the same completion boundary: handing a
ZIP or browser-workspace file to the browser download manager is not equivalent to a folder
confirmed saved on disk.

## Windows native output

Opening an output root verifies the destination handle once and probes atomic no-replace rename
through a temporary directory. Subsequent child operations use handle-relative `NtCreateFile` calls
against open directory handles rather than repeating full-path resolution. Reopening a root repeats
container verification and probing; there is no process-wide path cache.

## Output

Standard output is one schema-versioned JSON report with environment context, command outcomes,
benchmark records, nearest-rank p50/p95 aggregates, and oracle results. Standard error emits JSONL
milestones with stable run, workload, and sample identifiers. Any failed command or oracle is recorded
and makes the runner exit non-zero.

Keep a report only when it helps compare runs from a documented, equivalent environment. Results from
different hosts or toolchains are not directly comparable by default.
