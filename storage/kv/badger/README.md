# Badger atomic batches

`KV.Batch().Commit` is one atomic, durable logical operation. A batch that fits
in a Badger transaction uses the normal synchronous transaction path. When
Badger reports `ErrTxnTooBig`, the adapter validates the entire batch, splits
it using Badger's own byte and entry-count checks, and uses an undo journal:

1. Write the original values (including missing versus empty values) to a
   checksummed sidecar file, sync it, rename it to `.malt-batch-undo.pending`,
   and make that rename durable.
2. Commit bounded synchronous Badger transactions while holding the adapter's
   write lock. New readers and other writers wait. Existing iterators retain
   their original Badger MVCC snapshot.
3. Durably rename the journal to `.malt-batch-undo.committed`.
   This is the durable commit decision. Remove the committed journal afterward.

A failed or cancelled batch restores its before-images before releasing the
lock, then durably retires its pending journal to the same completed name.
On reopen, a pending journal is validated in full and rolled back before the
store becomes available; completed and unprepared temporary journals only need
cleanup. A pending journal takes precedence over stale completed cleanup from
an earlier batch. Recovery is idempotent. If rollback fails or the commit decision
has uncertain durability, the adapter rejects new reads and writes until a
successful close/reopen recovery. An in-memory store uses its original MVCC
snapshot for rollback and does not create journal files.

On Unix, durable rename uses `os.Rename` followed by directory sync. On Windows,
it uses `MoveFileEx` with `MOVEFILE_WRITE_THROUGH` and replacement semantics;
Windows directory handles cannot be synced. Pending journals are never retired
by deletion alone. Removal of completed or temporary files is cleanup, so their
reappearance after a crash cannot undo a later acknowledged write.

The journal is private backend data in the database directory, outside the KV
keyspace. Preserve the entire directory when preserving an interrupted store.
Logical keys, values, and ArcTable commit boundaries are unchanged. Journal IO
and rollback IO are additional backend costs, not extra logical KV operations.
Large commits temporarily delay new readers and require space for before-images;
individual keys and values must still meet Badger's own entry limits. Increasing
the memtable budget is not required, and `WriteBatch` is not used as a substitute
for atomicity.

Disk databases opened with `WithSmallFootprint` use 8 MiB value-log segments.
Badger maps 16 MiB for the active segment. A value larger than a segment, up
to Badger's normal single-value limit, is synced under `.malt-large-values/`
before its SHA-256 digest is published in a tagged Badger row. A batch journals
the original logical values. Overwrite and deletion reclaim unreferenced files
after active iterator snapshots finish. Opening the database also collects
files left by an interrupted write after resolving its journal. Preserve this
directory together with the rest of the database.
