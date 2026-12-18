# Native output

Windows, Linux, and macOS share one best-effort resume lifecycle in `osfs/internal/output`. Partial data and the task journal live under `<destination>/.windshare-tmp/<operation-id>/`. Platform files supply atomic no-replace publication (`renameat2`/`renameatx_np`/`NtSetInformationFile`), exclusive OS locks (`flock`/`LockFileEx`), no-follow directory traversal, and handle-bound timestamps. Publication verifies the staging entry against the open writer. Windows renames the verified handle. Unix checks the entry before rename and the destination afterward. A displaced stage blocks that file without a receipt. Recovery requires no hard links or extended attributes. A busy or unreadable result folder leaves the task resumable.

Reserved result folders use a native ID (on Windows, the volume serial and full 128-bit file ID when available). Linux FAT/exFAT and Windows directories without a usable ID, including ReFS with only a legacy index, use one temporary `.windshare-tmp.<reservation-id>.root` marker. Keep it with the folder until completion or discard. Restoring the original folder and evidence resolves a conflict. Cleanup removes only a matching marker.

Two-level locking coordinates concurrent receivers: a short-lived destination-container lock (`flock` on the destination directory on Unix; a container-identity `Local\` named mutex on Windows) serializes `.windshare-tmp` lookup, creation, and removal without leaving lock files behind, while each active task holds an exclusive `<operation-id>/task.lock` that the kernel releases automatically on crash.

Each operation keeps an append-only, CRC32-checksummed `state.log` (automatically compacted as records churn) recording the frozen intent, compatible-name mappings, partial range progress, and delivery receipts. Continuation skips files already delivered by that task even if their public copies were moved, deleted, replaced, or the source changed. Reopening a source file reuses partial ranges when comparison metadata agrees and blocks only affected files on observed change or unavailable evidence.

Recovery checks the size, bounded samples and any available persistent ID of each private `.part` file. Downloads can restart automatically if the file is missing or was truncated to zero bytes. An ID conflict or unverifiable non-empty file blocks that item and excludes its checkpoint from staged bytes. Restoring the original lets retry reuse verified ranges. After a rename without a delivery receipt, recovery requires matching samples and a persistent ID (on Linux, filesystem ID, inode and reported birth time). A missing or conflicting destination preserves this evidence until a new checkpoint supersedes it. Unverified checkpoints do not count toward saved progress but still trigger confirmation before the desktop discards them.

Durability is tiered by file size to avoid small-file I/O amplification while protecting large transfers across restarts:

- **One-shot small files (`< 8 MiB`)**: staged in `.windshare-tmp/<op>/`, published via one atomic no-replace rename with zero per-file `fsync`, and logged to `state.log` (flushed in batches every 64 files / 2 seconds and on pause/exit).
- **Large files (`>= 8 MiB`)**: range checkpoints flush `.part` data before updating `state.log` on `Accept` once 8 MiB accumulates or 2 seconds elapse since the previous checkpoint, and on explicit checkpoint/pause/commit (no background idle timer).
- **Guarded retries** keep the displaced path protected and write to a separate, exclusively created stage. The first write checkpoints it immediately. Empty files use the publishing intent instead.

A failed rename checkpoints one-shot files for retry. Pause removes verified creations without replayable progress. Failed journal rollback stops writes and rename attempts until reopen.

The journal keeps cleanup evidence for superseded stages, blocked removals and the first large-file write. These records never count as progress. Discard checks the managed name, size, samples and available identity. An interrupted writer can leave a tail up to the source size. A clean pause records the closing extent.

`get` automatically continues a matching task. `get --redownload` reserves a separate collision-safe destination and leaves the original continuation target intact; `resume retry --operation <id>` selects either task. Completion and `resume discard` remove task controls and verified stages. Unrelated entries stay in place. Failed removals remain retryable. While unverified stages await review, a compact delivery summary preserves the result across restarts without blocking a new download. Discard also tries to remove a verified result root containing only empty directories if the task delivered no files.

Source names are preserved when the destination accepts them. Names rejected by the destination or colliding with `.windshare-tmp*` at the destination container root receive a stable compatible spelling retaining usable extensions; saved mappings are persisted in `state.log`, reused on resume, reported as a bounded summary of materialized items in receive results, and emitted via structured diagnostics when applied during a run without writing report files beside the destination.

See [CLI recovery](cli.md#resume) and [validation](validation.md).
