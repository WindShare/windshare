# Native output

Windows, Linux, and macOS share one best-effort resume lifecycle in `osfs/internal/output`. Partial data and the task journal live under `<destination>/.windshare-tmp/<operation-id>/`. Platform files supply atomic no-replace publication (`renameat2`/`renameatx_np`/`NtSetInformationFile`), exclusive OS locks (`flock`/`LockFileEx`), no-follow directory traversal, and handle-bound timestamps. Publication verifies the staging entry against the open writer. Windows renames the verified handle. Unix checks the entry before rename and the destination afterward. A displaced stage blocks that file without a receipt. Recovery requires no hard links or extended attributes. A busy or unreadable result folder leaves the task resumable.

A reserved result folder is checked by file number when available. Linux FAT/exFAT assigns new numbers across mounts, so only those directory downloads create one temporary `.windshare-tmp.<reservation-id>.root` file in the result folder. Keep it with the folder until completion or discard. A missing or replaced folder blocks writes. Restoring the original folder and its evidence allows retry. Cleanup removes only a matching marker.

Two-level locking coordinates concurrent receivers: a short-lived destination-container lock (`flock` on the destination directory on Unix; a container-identity `Local\` named mutex on Windows) serializes `.windshare-tmp` lookup, creation, and removal without leaving lock files behind, while each active task holds an exclusive `<operation-id>/task.lock` that the kernel releases automatically on crash.

Each operation keeps an append-only, CRC32-checksummed `state.log` (automatically compacted as records churn) recording the frozen intent, compatible-name mappings, partial range progress, and delivery receipts. Continuation skips files already delivered by that task even if their public copies were moved, deleted, replaced, or the source changed. Reopening a source file reuses partial ranges when comparison metadata agrees and blocks only affected files on observed change or unavailable evidence.

Staged `.part` checkpoints verify size bounds and bounded O(1) content samples on resume across all filesystems; invalid or corrupted stages are retired and redownloaded cleanly without rereading full payloads. Pending durable publications also bind the writer's persistent native file identity on supported local filesystems so restart recovery infers a missing delivery receipt only for that exact published object; volumes without persistent file identities (such as FAT/exFAT, FUSE, or network mounts) report a destination collision instead of inferring delivery or rereading the file.

Durability is tiered by file size to avoid small-file I/O amplification while protecting large transfers across restarts:

- **One-shot small files (`< 8 MiB`)**: staged in `.windshare-tmp/<op>/`, published via one atomic no-replace rename with zero per-file `fsync`, and logged to `state.log` (flushed in batches every 64 files / 2 seconds and on pause/exit).
- **Large files (`>= 8 MiB`)**: range checkpoints flush `.part` data before updating `state.log` on `Accept` once 8 MiB accumulates or 2 seconds elapse since the previous checkpoint, and on explicit checkpoint/pause/commit (no background idle timer).
- **Guarded retries** after a stage was displaced or a pending publication went missing require exclusive creation. The first write checkpoints the new stage immediately. Empty files use the publishing intent instead.

`get` automatically continues a matching task. `get --redownload` reserves a separate collision-safe destination and leaves the original continuation target intact; `resume retry --operation <id>` selects either task. Completion or `resume discard` removes `.windshare-tmp/<op>/` (and `.windshare-tmp/` when empty) while preserving all published and unrelated files in the destination.

Source names are preserved when the destination accepts them. Names rejected by the destination or colliding with `.windshare-tmp*` at the destination container root receive a stable compatible spelling retaining usable extensions; saved mappings are persisted in `state.log`, reused on resume, reported as a bounded summary of materialized items in receive results, and emitted via structured diagnostics when applied during a run without writing report files beside the destination.

See [CLI recovery](cli.md#resume) and [validation](validation.md).
