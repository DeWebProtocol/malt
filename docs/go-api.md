# Go API and CLI contracts

This document describes the pre-release integration surface owned by the MALT
local runtime. Its Go module still uses the
`github.com/dewebprotocol/malt-client` namespace during the initial refactor.
MALT protocol and ProofList schemas remain defined by the MALT Core repository.
This module is intentionally untagged after historical runtime `v0.0.1` while
the [runtime namespace decision](runtime-module-namespace.md) is deferred; pin
current integrations to an exact reviewed commit.

## Public Node API

The transport-independent service contract lives in
`github.com/dewebprotocol/malt-client/nodeapi`. Gateway in-process services,
the HTTP client, local/hybrid CAS and synchronization consume these same narrow
capabilities. See [Public Node API](node-api.md) for ownership, adapter rules,
conformance tests and implementation limits.

```go
var queries nodeapi.Authentication = remote
var writer nodeapi.AuthenticationWriter = remote
var batches nodeapi.AuthenticationBatch = remote
var blocks nodeapi.CAS = remote
var dataset nodeapi.DatasetBranch = remote

observed, err := dataset.ObserveHead(ctx)
if err != nil { return err }
result, err := dataset.ApplyCandidate(ctx, nodeapi.ApplyRequest{
    OperationID: "device-operation-id",
    BaseCommit: observed.CommitID, BaseRoot: observed.Root,
    BaseRevision: observed.Revision, CandidateRoot: candidate.String(),
    MergePolicy: "preserve",
})
```

These interfaces have no URL, HTTP request, daemon control, account DTO, or
trust-store method. Core owns the authentication request/candidate/receipt
values. Successful materialization acknowledges persistence at the chosen
service; publication and accepted-root promotion are separate operations.
`ObservedHead` and `ApplyResult` remain untrusted observations.

## Gateway HTTP adapter

The root `transport` package is currently the managed Gateway HTTP adapter.

Import `github.com/dewebprotocol/malt-client/transport` and construct a validated
transport:

```go
remote, err := transport.New(transport.Options{BaseURL: "https://gateway.example"})
```

Select authenticated managed-Bucket routes with:

```go
remote, err := transport.New(transport.Options{
    BaseURL:          "https://gateway.example",
    TenantBearerToken: os.Getenv("MALT_GATEWAY_API_KEY"),
    BucketID:          "bkt_...",
})
head, err := remote.BucketHead(ctx)
result, err := remote.PushBucket(ctx, transport.BucketPushRequest{
    PushID: "device-operation-id", BaseCommit: head.CommitID,
    BaseRoot: head.Root, BaseRevision: head.Revision,
    CandidateRoot: candidate.String(),
})
```

`Options.CommitKey` selects a stable Ed25519 key. For an SSH signer, set
`Options.OpenCommitSigner` to a factory returning a `nodeapi.CommitSigner`
and an error. Use only one option. A Bucket client defaults to a fresh
in-memory key if neither is set. `Options.DeviceName` supplies an optional
display label. See [signed publication](node-api.md#signed-publication)
for supported formats, verification and retries.

`CreateBucketWithFormat` accepts a `transport.BucketFormat`. The zero value
creates an ordinary Flat UnixFS Bucket. An ordinary Bucket can also select
`BucketLayoutRootedV1`. Set `Encryption: transport.BucketEncryptionE2EE` for
end-to-end encryption, which requires Flat. Both `ListBuckets` and `GetBucket`
report the selected format. A bound plan pins that choice locally. Its
operation-scoped client uses `Options.ExpectedBucketFormat` to check the
selected Bucket before sending authenticated data requests. Construction and
offline signing require no metadata request.

`SigningAuthor` reads the authenticated principal from the signing-info
endpoint. `PrepareLocalCommit` can use a previously observed author to sign a
frozen request while offline. When publishing an existing signature, the
client rechecks the author against the live identity before sending the push.

Interactive device login uses `Options.DeviceAuthorizer` instead. The
authorizer adds a fresh proof-of-possession signature after the request body
and URI are final; `TenantBearerToken` and `DeviceAuthorizer` are mutually
exclusive. `internal/deviceauth.FileProvider` is the current CLI-owned
owner-only software fallback. The exported interface allows a hardware-backed
signer to be composed later without exposing private-key storage through
transport.

`BaseRevision` records the main-ref generation observed alongside the captured
base. It is descriptive synchronization metadata, not a client-supplied CAS
token and not an ordering constraint on a replayed push result. Gateway performs
ref CAS against the generation it reads while handling the request.

HTTP `409` from a conflicting push is decoded as a valid `branched`
`BucketPushResult`; it contains the unchanged `main`, the preserved conflict
branch, and coordinates that could not be merged. Every push result explicitly
returns both the submitted `candidate` and the final `commit`: they are equal
for fast-forward and branched results, while an automatic merge returns a
distinct final commit whose head and parent bindings are checked before the
result is exposed. Commit IDs are opaque version identifiers; callers must not
infer semantics from their text format.

`Options` also exposes independent JSON, blob, and error-response byte limits.
Defaults are 96 MiB, 64 MiB, and 1 MiB respectively. Limits apply after HTTP
decompression; oversized and trailing JSON responses are rejected before their
contents are trusted or returned.

The transport exposes `Authenticate`, `AuthenticationCandidate`,
`MaterializeAuthentication`, and `MaterializeAuthenticationBatch`, immutable
CAS ingest and bounded batches, metrics, and isolated Merkle DAG capabilities.
Authentication results are untrusted until verified locally against the
caller-selected Root and exact typed query. Old Resolve/Read, generic semantic
mutation, client-root, and diagnostic verifier methods are removed. No arbitrary
profile-route method is exposed. Managed CAS reads preserve Bucket ownership
and payload CID checks.

## Local and hybrid CAS transports

The local transport is a durable, bounded capability with no trust-store or
application dependency:

```go
blocks, err := local.Open(local.Options{
    Directory: "/home/user/.malt-client/local-cas",
})
var cas nodeapi.CAS = blocks
```

Files are installed atomically below an owner-private store boundary. `Get`
and `Has` read a bounded regular file and recompute the requested CID; local
file presence alone is never accepted as block identity. `PutBatch` and
`HasBatch` implement the optional `nodeapi.BatchCAS` extension. The store
holds platform directory handles so post-open path replacement cannot redirect
I/O, never follows a shard/block symlink or reparse point, and rejects FIFO,
socket, unreadable block, hard-link, wrong-owner, and non-private metadata.
Verified reads do
not rewrite permissions: they reject unsafe metadata, while `Put` repairs the
exact block with a protected temporary file plus atomic replacement. Shard
selection uses the first CID multihash digest byte, so a common hash algorithm
does not collapse every block into one directory. An unreadable shard is
reported as corruption without changing it; quiesce the store and explicitly
restore current-user ownership plus `0700` mode because replacing a shard could
discard unrelated valid blocks. A batch
performs complete input preflight before persistence. Once
persistence starts, an error can leave any verified subset stored and returns
no usable result vector; retry the complete batch, which is safe because each
write is immutable and idempotent. Long-lived embedders should call `Close`
after quiescing operations to release the pinned handles; the product runtime
also releases unreachable stores as a fallback. Unix `Open` confirms the CAS
boundary and walks pinned `..` handles to sync each parent directory entry
through the filesystem root on every attempt, so retry completes a failed
multi-level creation sync without a pathname race.

`internal/runtime.ComposeCAS` returns an owned binding instead of erasing the
close capability. Foreground add, per-operation backup services, read-side
filesystem routers at manager shutdown, and per-mount writable bindings all
release owned local handles on success and construction-error paths. Gateway-
only policy never closes the caller-supplied remote. A failed release keeps its
ownership retryable and remains visible to foreground callers; only a confirmed
service release makes subsequent `Close` calls idempotently successful. Go
defines `os.File.Close` as terminal even when it returns an error: the runtime
surfaces that diagnostic and discards the now-invalid handle instead of trying
to reuse or re-close it. The first `transport/local.CAS.Close` attempt disables
subsequent `Get`, `Has`, and `Put` calls; a later `Close` is cleanup-only.

`filesystem/mount.Manager` detects the optional `ViewLeaseFilesystem` lifecycle
port. It acquires one lease after local accepted-View selection and releases it
only after platform detach and writable-binding cleanup. The Gateway router
reference-counts exact dataset/branch services, closes the last one on normal
unmount or rollback, and retains a failed last-reference release for retry.
An entry in that release-pending state rejects new acquisitions; only completed
cleanup followed by a fresh service open can serve another mount.

Hybrid policy lives under `transport/hybrid`, outside application code:

```go
blocks, err := hybrid.NewCAS(hybrid.CASOptions{
    Primary: gateway,
    Cache:   localBlocks,
})
```

`Primary` is the persistence authority. A write succeeds at the primary before
cache fill, `Has` and `HasBatch` consult only the primary, and `Get` returns a
cache body only after CID verification. Missing or corrupted cache content
falls back to a separately verified primary read. `OnCacheError` can observe
non-authoritative cache failures without changing returned trust semantics.

The generated runtime configuration contains `transport.cas_policy` with
`gateway`, `local`, and `hybrid` values plus `transport.local_cas_dir`. Missing
fields default to `gateway`. Local-only mode currently supports `malt add
--target merkle-dag`; managed native MALT backup, mount, and write-back require
Gateway or hybrid because a local authentication materializer is not yet claimed.
The reusable `nodeapi/nodetest.RunCAS` suite is run against mock,
Gateway HTTP, local, hybrid, and peer-loopback implementations. The peer fixture
defines no network codec, discovery rule, or wire identifier.

The public transport does not expose evaluation instance tokens, bootstrap
control, unchecked raw-CAS reads, or the selective-CAR route. Those
capabilities are private to the process adapters in the separate
`malt-evaluation` repository; they are not a supported node integration surface.

`Metrics` returns inexpensive monotonic counters. `MetricsWithStorage` also
requests Gateway's O(live KV entries) logical scan and should be used only by
controlled evaluation or operator tooling. Construct the transport with
`Options.OperatorBearerToken`; the token is attached only to the logical
storage-metrics request. A credentialed transport requires HTTPS unless its
Gateway host is loopback (localhost, 127.0.0.0/8, or ::1). Credentialed
requests reject redirects instead of forwarding bearer credentials or signed
requests to another URL.

No exported signature contains a type from `internal/`.

Package `bucketsync` provides the durable runtime workflow used by the CLI.
New code constructs it with `OpenRemote` or `OpenRemoteBranch` and a
`nodeapi.DatasetBranch`. The former `Open`/`OpenBranch` Gateway-DTO adapter is removed.
Call `CurrentBase` before materializing local work, then `Stage` the candidate
against that captured commit/root/revision. `Push` refuses unstaged candidates
and submits the original base with a stable push ID. The server checks that
base during publication. A preflight read cannot prevent concurrent updates.
`Pull` updates
the observed remote head but does not replace a base while pending stashes
exist. The message and change-set fields are frozen before the first network
attempt and reused after response loss or process restart. A retry that
explicitly supplies different values fails locally. Malformed push responses
leave the durable stash pending. This metadata is distinct from the accepted
root policy in package `trust`.

The HTTP transport and local history branch implement `nodeapi.RefReader`.
`FetchRefs(ctx, 0)` returns a complete Bucket snapshot with
`default_branch` set to `main`. Pass its revision
to receive either an updated snapshot or `Unchanged`. The HTTP endpoint is
`GET /v1/buckets/{bucket}/branches`, with optional `?since=<revision>`.
The revision advances with every durable ref change, independently of main.
`bucketsync.Observe` caches complete snapshots across restarts and selects
the configured branch from them. It uses `ObserveHead` for capabilities
that only expose a single branch. `PlanService.Fetch` returns a `FetchResult`
with the selected `Head` and the cached `Refs`.

`GET /v1/buckets/{bucket}/head/events` streams an initial Head and updates
over SSE. The optional `branch` query selects the writable branch. The
`head` frame contains the ordinary Head plus `refs_revision`, which can
advance when another branch changes. `Client.StreamRefRevisions` reads a
single bounded connection. Treat notifications as hints to fetch current
refs. A reconnect starts with the current cursor and can skip intermediate
revisions.

An acknowledged Push includes its original `head` and can include a
separate `bucket_head` snapshot of up to 1 MiB. On replay the snapshot
can be newer than the receipt. `bucketsync.Push` checks that the snapshot
covers the receipt and any preserved conflict, then reuses it or fetches
refs separately. The reconciled workspace is available in
`PushOutcome.Observed` for this operation only. Failed post-publication
reads appear in `PushOutcome.FetchError` and leave the receipt intact.

Bucket workspace schema version 3 persists branch-qualified workspace keys and
an explicit boolean `request_frozen` for every stash. Only version 3 is
accepted. Earlier schemas, unknown fields, and missing freeze markers are
rejected without rewriting the state file.

## Reusable application use cases

Package `application` is the composition layer shared by CLI and daemon
adapters:

```go
roots, err := application.NewRoots(policy)
files, err := application.NewUnixFS(reader, writer, roots)
result, err := files.ReadFile(ctx, "accepted-alias", "docs/readme.md")
candidate, err := files.RemovePath(ctx, "accepted-alias", "old.txt")
```

`Roots.Select` treats a CID-shaped positional selector as an explicit CID.
Callers with an explicitly typed alias input must use `Roots.LookupAlias`,
which always consults accepted-root policy even when the alias itself is valid
CID text. `application/add` uses that strict path for `Request.Alias` and the
CLI's `--alias` flag. `AddFile`, streaming add, directory add, and remove
return independently checked candidates. When an alias was selected, the use
case records the candidate against that exact accepted base, but never
promotes it. Promotion requires `Roots.AcceptCandidate`.

`application.MerkleDAG` similarly exposes fixed verified `Resolve`/`Read`
operations and reusable IPFS-compatible `ImportPath`, without exposing HTTP
routes or representing CID/link evidence as a ProofList.

Bulk local-input import is reusable through `application/add`. `add.Run` owns
option normalization, ignore and symlink policy, native layout-aware staging,
Merkle DAG import, accepted-alias selection, and unaccepted candidate
recording. The caller injects a narrow `add.Materializer` typed authentication and creation-profile
capability and CAS; Cobra and concrete Gateway DTOs are not part of this
package. The superseded Gateway DTO aliases and constructors are removed.

`application/backup.PlanStore` persists each Bucket branch's format and
disjoint local bindings. `NewPlainPlanFilesystem` maps the ordinary UnixFS
root to one working directory without a backup keyring. `NewPlanFilesystem`
uses the encrypted filesystem profile and supports multiple bindings.
`PlanService.RestoreTo` restores a complete dataset. `RestoreBranchTo` can
discover the encrypted manifest or establish a single ordinary workspace on
a new device.

Package `policy` resolves local profile settings and chooses actions from
timer, file and remote events. `PlanStore.SetPolicy` saves the device's
profile and local overrides. The daemon runs the resulting policy only
when enabled. See [workspace policies](sync-watch.md#workspace-policies)
and the [local workspace API](local-workspace-api.md).

Under the same plan lease, `PlanService` provides these workspace operations.

- `WorkspaceStatus` compares disk contents with the local index and reports
  the local, remote and accepted states separately.
- `Fetch` updates the observed remote ref and records its Root for review.
  It leaves the working files, original edit base and acceptance unchanged.
- `Commit` freezes one pending signed snapshot and its original parent.
  A plan supports a single unpublished commit. Publish that commit before
  staging subsequent working-tree edits. Initialize the branch, commitment
  profile and signing identity online first. Later commits can use the
  initialized local state offline.
- `Push` replays the frozen snapshot and signature without rescanning files.
  A lost response can be retried with the same publication identity.
  When another device wins an empty branch, accepting its Root leaves
  the signed sibling available for publication on its original base.
  That stale candidate remains ineligible for local promotion.
- `Pull` fetches refs and checks out an accepted head. `Checkout` requires
  an exact previously fetched head. Both preserve unpublished work.
- `Merge` reconciles one preserved conflict. `ResolveConflict` applies an
  explicit resolution. Both stop if rebuilding the manifest would omit
  remote bindings.

`Backup` combines local snapshotting and publication. `Sync` also fetches
the remote ref and checks local acceptance before checkout. Manual and
scheduled sync share this path. A verified checkout updates changed paths
and retains displaced files for recovery. Remote publication alone cannot
authorize a checkout.

`unixfs/encrypted` owns `malt.encrypted-unixfs/v1`. Its local snapshot builder emits encrypted
dataset/directory/file manifests, opaque HMAC-derived Prefix tokens, and
XChaCha20-Poly1305 file chunks stored as raw blocks or fixed Positional ArcSets. The
snapshot publisher compares every untrusted remote result with the locally
computed CID or Root before it can become a Bucket candidate. Its
reader accepts only untrusted typed authentication/CAS capabilities, verifies each query
and ciphertext CID locally, then decrypts manifests or requested chunks. The
API exposes dataset loading, directory enumeration, file open/full/range read,
and safe binding materialization, so daemon, mount, local API, and browser
adapters can share one manifest model without Gateway route types.
`FingerprintSource` provides local-only plaintext change detection, while
`History` implements durable exact-candidate push retries without importing
configuration or transport implementations.

## Verified native UnixFS

Construct a reader using narrow ports:

```go
reader, err := unixfs.NewReader(unixfs.ReaderOptions{
    Remote: remote,
    Blocks: remote,
})
result, err := reader.ReadFile(ctx, trustedRoot, "docs/readme.md")
```

For writing, use the current application adapter with an injected Core engine
and exact profile:

```go
adapter, err := unixfs.NewAuthenticationAdapter(kind, remote, engine, profile)
layout, err := unixfs.NewLayout(kind)
writer, err := unixfs.NewWriter(unixfs.WriterOptions{
    Remote: remote, Blocks: remote, Roots: adapter, Payloads: adapter, Layout: layout,
})
```

This is the typed application projection, not a forwarding Map/List or old
mutation adapter. `NewMutationAdapter` and `NewGatewayMutationAdapter` are
removed. The caller must check construction errors before using the writer.

`unixfs.NewLayout(unixfs.LayoutFlatV1)` and
`unixfs.NewLayout(unixfs.LayoutRootedV1)` return implementations of the
application-level `unixfs.Layout` interface. A nil `WriterOptions.Layout`
selects `flat-v1`. Managed Bucket callers should pass the Bucket's persisted
layout explicitly. The layout is independent of the MALT root CID and does
not alter Core proof or commitment contracts.

`unixfs.NewStagedPathStatter` constructs the locally verified, lightweight
projection used when rebuilding an existing staged tree. It verifies typed traversal
proofs and parent directory manifests but does not fetch retained raw file
payloads or issue List metadata reads.

The public operations are:

- `Resolve(ctx, trustedRoot, path)`;
- `Stat(ctx, trustedRoot, path)`;
- `ReadFile(ctx, trustedRoot, path)`;
- `ReadFileRange(ctx, trustedRoot, path, offset, length)`;
- `ReadPositionalPayloadRange(ctx, trustedListRoot, offset, length)`; and
- `EmptyDirectory`, `AddDirectory`, `AddFile`, `AddFileStream`,
  `AddFileSized`, and `RemovePath` on a writer.

Read results retain their resolve and primitive-read evidence. Raw file and
directory-manifest bytes are rehashed against authenticated CIDs. Measured-list
reads locally verify the exact Positional range evidence, every segment CID, the
traversal-to-range Root binding, and the assembled byte body.

`Stat.Entries` contains the parent-authenticated `name` and `type` (`dir` or
`file`) for immediate children. `Stat.StorageKind` continues to describe the
resolved node's MALT/CAS kind as Prefix/Positional/raw, while `Stat.PayloadKind`
describes the actual raw or measured-list payload. These fields are
independent: in particular, a manifest may project a Prefix-backed node as a file.
`Resolve`, `Stat`, and file reads validate every UnixFS path segment against
the relevant parent manifest and refuse to traverse through an entry projected
as a file.

`RemovePath` rematerializes immutable changed directories and verifies the new
root for internal consistency. Its result always contains `accepted: false`.
Only an explicit trust-store action or independent publication policy can
accept the candidate. The trust store binds every candidate to the accepted
base root and rejects recording or accepting it after that base becomes stale.

`AddFileSized` streams directly into chunk materialization and checks the
declared length. `AddFileStream` accepts an unknown length by spooling to the
writer's configured temporary directory, then uses the same sized path. Both
return an independently checked candidate root with `accepted: false`; they do
not update trusted-root policy.

## Trusted-root policy

Package `trust` owns three durable, disjoint states:

- `ObservedHead` is an untrusted source/dataset/branch observation;
- `CandidateRoot` is a locally computed or strictly verified update rooted at
  one accepted base; and
- `AcceptedRootState` alone is authoritative for reads.

Trust-store schema v2 persists these states separately. `RootState` is the
single read and mutation result model; an observation-only alias has no
`accepted` field. `AcceptedRoot` returns `ErrNoAcceptedRoot` for that alias and
never falls back to an observation or candidate. Mutation and UnixFS writer
results remain candidates until `AcceptCandidate` is called explicitly.
Remote backup heads use `Roots.ObserveHead`; they cannot pass the candidate
acceptance route. A user may explicitly promote only a recorded observation
with `Roots.AcceptObserved` or `malt root accept-observed`.

Use `malt root list`, `malt root state [alias]`, `Store.GetState`, or
`Store.ListStates` to inspect the same structured model. The private daemon API
exposes it at `GET /v1/roots[/{alias}]`; accepted roots appear at
`accepted.root`, and candidate and observation acceptance have separate routes.
Only the current trust schema is accepted. There is no flattened `Record`
adapter, old-state migration, or alternate compatibility endpoint.

Transport does not import or mutate this package.

## Local cache and operation journal

Package `cache` is an additive, non-authoritative local payload cache. A
`cache.Binding` includes dataset, branch, caller-selected MALT root, revision,
payload CID, and encryption epoch. `PutVerified` independently binds bytes to
the CID, but `ReadVerified` still requires a non-nil `ProofVerifier`: every hit
recomputes the payload CID and revalidates the stored opaque proof evidence
against the exact binding before returning bytes. A wrong root, revision, or
epoch is a miss/mismatch, while a missing body, corrupt body, or rejected proof
marks the entry stale. Dirty, pending-upload, candidate, conflicted,
offline-only, stale,
and unmaterialized entries cannot pass the verified-read API. `PutLocal` may
create only dirty or offline-only state; pending/conflict changes use explicit
transitions, and neither `PutLocal` nor `PutVerified` may overwrite an existing
pending or conflict record. Persisted identities and evidence profiles must be
valid UTF-8. Blob deletion happens before its metadata reference is committed
away; failed new metadata commits remove their body immediately, and restart
reconciliation removes crash-orphaned blob/temporary files.

`cache.StateCandidate` marks a locally materialized body associated with a
verified-but-unaccepted candidate. `ReconcileLocalState` is reserved for
cross-store crash repair: under the cache lock it verifies the body size and
exact CID, clears remote proof evidence, and permits only local body states. It
cannot create `StateVerifiedClean`. The bounded variants preflight metadata and
actual regular-file size; `VerifyLocal` and bounded reconciliation stream CID
verification without body materialization, while `ReadLocalBounded` and
`ReadLocalRange` return only bytes from the same CID-verified read. An error
never returns partial range bytes.

Package `journal` is an additive ordered local-operation journal for future
filesystem write-back. It records canonical write, mkdir, rename, and unlink
intent with the locally selected base root/revision, payload CID when relevant,
encryption epoch, and immutable operation/retry identities. A request becomes
`pending_upload` before transport I/O and cannot be demoted to `offline_only`,
because an interrupted request may already have reached its destination.
`Replayable` excludes unresolved conflicts; `Unfinished` exposes them for
inspection. Conflict resolution atomically supersedes the old audit record with
a replacement intent that has new operation and retry identities. Completion
is a separate durable transition; it may retain a canonical candidate result
root but cannot accept it. Completed records and superseded ancestors remain
until their finished chain is explicitly removed with `PruneCompleted`.
Pruning retains durable tombstones for every operation and retry identity, so a
frozen idempotency key can never be rebound to new intent, including after a
restart. Journal identities and paths must be valid UTF-8, and persisted
superseded graphs must remain a single-predecessor chain with the original
conflict identity intact.

`FreezeBatchForUpload`, `MarkBatchConflicted`, and `CompleteBatch` validate the
entire requested identity set before mutating any record and commit one atomic
store replacement. Exact repeated transitions are idempotent; partial or
substituted candidate/conflict outcomes fail without reclassifying the batch.

Package `filesystem/service` is the additive, platform-neutral read-only host
filesystem boundary. A `service.View` fixes dataset, branch, caller-selected
root, revision, and encryption epoch; it must be constructed from local trust
policy rather than an observed remote head. `Stat`, `ReadDir`, `Open`,
`ReadFile`, and `ReadFileRange` consume only the verified `unixfs.Reader`
contract plus its additive `unixfs.LookupReader` capability. `Lookup` proves
the path and parent-manifest projection without fetching the file payload, so
a raw cache hit does not first perform the remote block read it is intended to
avoid. Each read revalidates the current UnixFS projection. Raw payloads may
use the non-authoritative cache, but every hit rechecks the CID, locally
reverifies its stored Resolve proof, and matches the exact view. List-backed
files remain on the authenticated range path and are not cached as if their
reconstructed bytes were one raw block.

The filesystem service is composed into Linux mounts through a View-bound
runtime binding. Read-only is the default. For an explicit write-back Spec,
the runtime wraps the same verified service as the immutable base of a leased
per-dataset/branch staging overlay and supplies the narrow writable mount
capability described below. Existing CLI content reads remain unchanged.

Package `filesystem/staging` is the additive platform-neutral dirty overlay.
It accepts the same immutable `service.View` and a verified read-only base,
then records canonical write, mkdir, rename, and unlink operations in the
durable journal. Write bodies are raw-CID bound in the local cache before the
journal acknowledges intent. `StageWriteAt` atomically reads the latest overlay
body, applies an offset write with zero-filled extension, and records the new
full CID-bound body; `StageTruncate` shrinks or zero-extends under the same
service serialization boundary. `Stat`, `ReadDir`, `Open`, and range reads
provide read-your-writes behavior; an open local handle remains pinned to the
payload CID selected at open time. Operations are isolated by dataset, branch,
base root, revision, and encryption epoch, so selecting another local accepted View
cannot expose dirty bytes from the old View.

`staging.Options.MaxStagedFileBytes` bounds the current whole-file overlay and
defaults to 256 MiB. Replacement bodies, offset ends, truncate sizes, and
existing remote files above the bound return `staging.ErrFileTooLarge` before
remote full-body reads or local allocation. Restart and cache reconciliation
apply the same bound before local dirty-body materialization and use streaming
CID verification. This is an explicit safety limit, not a claim that the final
filesystem design will remain whole-file based.

`staging.New` opens the configured cache directory and journal path only after
acquiring process-held exclusive leases for both. A second Service sharing
either store fails rather than racing the cache-to-journal acknowledgement
window; callers must invoke `Service.Close` to release the leases. Dataset and
branch identities must already be canonical UTF-8 without surrounding
whitespace or NUL.

`staging.Service.Fsync` returns profile `malt.local-journal-fsync/v1` and
confirms only that the selected View's intent and referenced local bytes are
durable and CID-valid. It always reports remote persistence and accepted-root
promotion as false. Restart reconciliation rejects unresolved journal writes
with missing or corrupt bodies and removes unreferenced local cache bodies.
This package has no transport, candidate-root, or trust-store capability and
does not derive remote authority from its cache or journal.

`staging.Service.PrepareUpload` freezes all replayable operations for one exact
View before returning bytes, preserves completed operations needed to rebuild
the full overlay from the same accepted base, deduplicates raw-CID write
payloads, and derives a stable Core-compatible operation identity from the
complete intent snapshot. `CompleteUpload`, `CompleteNoChange`, and
`MarkUploadConflicted` require the exact pending snapshot and atomically
classify the whole batch. Completion uses the non-authoritative candidate cache
state; the no-change form records the verified base as its result identity
without creating a candidate. If the journal outcome was
committed but cache reconciliation or the response failed, repeating the exact
candidate/conflict outcome repairs cache state idempotently; shrinking or
substituting the pending set is rejected. None of these methods perform network
I/O, compute a root, or accept one.

## Verified filesystem write-back orchestration

Package `application/writeback` composes the staging queue with payload,
exact batch materialization, planner, and local root-policy capabilities.
`Service.Replay` checks its accepted View, freezes ordered intent, validates
staged bodies, and asks the typed UnixFS planner for complete exact candidates.
The prepared plan uploads changed manifests and final referenced raw payloads. It submits one
`AuthenticationBatch`, checks the exact receipt, records only a candidate,
and completes under the accepted-root fence. No old UpdateView, semantic
intent, client-root bundle, ComputeResult, or application/clientroot.Remote
remains. See [migration](typed-authentication-migration.md).

The root-policy port deliberately exposes accepted-root lookup and candidate
recording only. `writeback.Result.RootAccepted` is therefore always false. If
the accepted root advances after the remote receipt but before candidate
recording, the exact batch is preserved as a deterministic conflict. A planner
may explicitly report that the complete batch leaves the authenticated
projection unchanged. That exact batch is completed against its verified base
without uploading payloads, submitting a mutation, recording a candidate, or
claiming remote persistence. Completion executes under the same process and
cross-process fence as every accepted-root promotion; if the root already
advanced, the batch is preserved as a conflict. A remote success, payload
upload, or receipt alone never changes the accepted root. The generic
orchestrator and concrete UnixFS planner are implemented; FUSE write
composition is supplied only by the explicit runtime write-back binding
described below.

Package `unixfs/planner` plans flat-v1 and rooted-v1 updates
from bounded complete typed candidates and CID-checked manifests. It verifies
the exact selected Root and loads directory manifests along affected paths.
Verified immutable Writers are retained in a bounded per-planner cache; repeated
plans against the same Root avoid re-downloading and re-importing those states.
Untouched subtrees retain their authenticated bindings without a recursive
consistency audit.

Flat planning produces the exact top Prefix candidate. Rooted planning
emits changed children before parents. New children inherit the selected
profile; existing children retain their verified descriptor. Equal shared
projections reuse one result, while divergent edits copy on write. Canonical
V2 manifest CIDs are checked locally; unchanged manifests are not stored again.
`Prepare` returns a `writeplan.Plan` containing exact Core candidates, final
payload requirements, and local manifest blocks. It performs no remote writes.
`writeplan.PersistBatch` checks local dependencies before uploading, then binds
the exact batch receipt; `Persist` serves native add/rm and encrypted snapshots
using individual candidate acknowledgements. Pass the block writer itself so
its optional CAS batch capability remains available. Batches are bounded to
4,096 blocks and 8 MiB; larger single blocks retain single-block writes. Every
returned CID and batch status is checked before candidate installation.
Neither executor publishes a head or accepts a Root. Candidate wire exports
remain complete, not delta proofs.

Package `filesystem/mount` owns the next outer lifecycle boundary. A durable
`mount.Spec` binds mount ID, dataset, branch, mountpoint, local trust alias,
cache policy, write policy, optional write layout, encryption epoch, and
conflict policy. Read-only remains the default and exposes only
`ReadOnlyFilesystem`. A `write_back` Spec defaults to `flat-v1` and requires
`preserve_local`. Use `rooted-v1` for a Rooted Bucket. The write layout must
match the Bucket metadata. The manager exposes `WritableFilesystem`
only when its application-facing service creates a session-owned binding from
that complete normalized Spec and selected accepted View. The manager closes
the binding only after platform detach is confirmed on mount failure, unmount,
shutdown, or unexpected session exit.
The registry allows at most one write-back mount for a dataset/branch, while
additional read-only views remain valid. Missing or failed writable binding
persists desired state for retry and fails closed before platform I/O. The
manager rejects typed-nil bindings and closes a partial binding returned with
an error. If platform detach or binding Close is not confirmed, it retains a
cleanup-only non-active entry and the resource owner; later mount, unmount, or
shutdown retries cleanup before releasing the binding. A failed shutdown
remains open with its manager lease held so cleanup can be retried. Adapter
Sessions are also typed-nil checked and their `Done` channel is captured once;
after detach succeeds, status becomes cleanup-only before binding Close. The
registry persists desired state before platform mount I/O and persists a
pending-unmount tombstone before unmount I/O. `Manager.Restore` first completes
those idempotent unmounts, then recreates desired sessions using a newly
selected local accepted `service.View`. Graceful `Shutdown` stops sessions but
preserves desired state for daemon restart. A process-held registry lease
excludes a second daemon manager until `Shutdown` or process exit, and a failed
unmount tombstone cannot be revived without first completing cleanup. Registry
replacement uses same-directory rename plus directory sync on Unix and native
replace-existing/write-through semantics on Windows. The lifecycle store is
enabled only on the supported Linux, macOS, BSD, and Windows lock targets;
other build targets return `mount.ErrUnsupportedPlatform` before opening state.
Platform adapters receive only a View-bound filesystem capability; they cannot
select roots, access transport, or own the binding lifetime. Mount `Sync` can
report local durability and a verified remote candidate but is rejected if it
claims accepted-root promotion. The Linux adapter consumes the writable subset
only for an explicit write-back Spec; a wider dynamic type never enables writes
for a read-only Spec. The runtime supplies that binding only after validating
the complete Spec against the locally selected accepted View.
The private daemon API exposes the same manager at `GET/POST /v1/mounts` and
`DELETE /v1/mounts/{id}` when a manager is configured.

Package `filesystem/platform/fuse` provides the first concrete outer adapter
on Linux, pinned to `github.com/hanwen/go-fuse/v2 v2.11.0`. It maps stat,
lookup, readdir, open, and range reads onto the View-bound port. Read-only Specs
retain a kernel `ro` option and return `EROFS` for every mutation even if the
supplied dynamic value has wider methods. An explicit write-back Spec requires
`WritableFilesystem` before mountpoint recovery or mount I/O, exposes fixed
0755/0644 permissions, and maps create, offset write, truncate, mkdir, rename,
unlink, rmdir, and fsync. Writable handles use direct I/O, fetch each read from
the current overlay, and use a mount-locked logical inode path that moves with
rename so an open source handle follows the new path even before go-fuse
updates its tree. An unlinked or overwritten inode is permanently orphaned and
never falls back to a newly reused path. `OnForget` blocks new node operations
from reviving an unregistered inode, while a handle opened before forget keeps
the inode registered through release and continues to follow atomic renames.
Because the current staging API is path-based rather than object-handle-based,
unlink and overwrite-rename return `EBUSY` while the target has an open writable
handle. Successful capability
mutations are already locally durable; `Flush` adds no claim, while `Fsync`
calls `Sync` and fails unless local durability is confirmed. It also rejects
accepted-root promotion and remote persistence without a candidate. Metadata
changes, xattrs, links, symlinks, devices, allocation, copy-range, and flagged
rename remain unsupported. Semantic mount errors map to `EEXIST`, `ENOTEMPTY`,
`EFBIG`, and the local open-target `EBUSY` guard without importing staging into
the adapter. Typed-nil and partial read handles fail closed, partial resources
are closed, and a successful nonempty `WriteAt` result must report a size that
covers the acknowledged range. The adapter refuses
nonempty or symlinked mountpoints and sets a per-mount `malt:<mount-id>` source
identity. Crash recovery parses exact `/proc/self/mountinfo` entries without
touching a possibly disconnected final FUSE root. If mounts are stacked, it
uses `/proc/self/fdinfo` to select the currently visible mount and otherwise
fails closed. `fusermount` runs only when both the FUSE type and exact MALT
source match. Unit tests exercise syscall mapping without a kernel mount, while
the following opt-in tests perform real read-only and writable capability
mounts when the host has FUSE:

```sh
MALT_FUSE_SMOKE=1 go test -run TestLinuxFUSESmoke ./filesystem/platform/fuse
MALT_FUSE_WRITABLE_SMOKE=1 go test -run TestLinuxFUSEWritableSmoke ./filesystem/platform/fuse
```

`internal/runtime.NewMountManager` composes this adapter on Linux with the
owner-private mount registry and cache, a selector that reads only the local
accepted UnixFS root, and per-dataset/branch Gateway readers. Matching remote
observations may supply cache revision metadata but never replace the accepted
root. For `write_back`, it derives one stable state directory from the exact
dataset and branch, opens the leased staging cache/journal, selects the declared
flat-v1 or rooted-v1 planner, and composes the Gateway block/authentication batch ports
with an isolated MALT Core Writer and `application.Roots`. The state directory
also contains an owner-private `layout.json`; it is written durably before any
replay and binds the dataset, branch, and flat-v1/rooted-v1 profile. A mismatch
fails closed so a frozen request identity cannot be recomputed with different
application semantics. If composition fails after staging leases are acquired,
the factory returns a cleanup-only partial binding for manager-owned `Close`
retry. `Sync` first confirms local journal durability, then attempts verified
replay. Candidate recording is followed by journal completion under the same
accepted-root promotion fence; if the root advanced, the pending batch becomes
a durable conflict instead of disappearing from the overlay. Offline/conflict
errors leave the exact batch recoverable; verified change records a candidate
without acceptance; verified no-change and no-pending results make no
remote-persistence claim. `unixfs/encrypted.Reader` now supplies the verified
decryption capability, but nonzero encryption epochs still fail closed until
that capability is routed through `filesystem/service` and the mount factory.
The daemon restores desired mounts on startup,
preserves them through graceful shutdown, and serves the manager through the
private local API. Package `localapi` supplies the reusable control client used
by:

```sh
malt mount add <id> <dataset-id> <mountpoint> \
  --branch main --trust-alias <accepted-root-alias>
malt mount add <id> <dataset-id> <mountpoint> \
  --branch main --trust-alias <accepted-root-alias> \
  --write-policy write_back --layout flat-v1
malt mount list
malt unmount <id>
```

The configuration paths `filesystem.mounts_path` and
`filesystem.cache_dir` are runtime-owned protected local state.
`filesystem.writable_state_dir` holds the separately leased per-dataset/branch
dirty cache, journal, and frozen layout profile, while
`filesystem.max_staged_file_bytes` bounds the current whole-file implementation
and defaults to 256 MiB. A desired mount is
persisted before platform I/O, so a failed mount remains visible and retryable
until explicit `malt unmount`. No WinFsp implementation is claimed; on
non-Linux targets the daemon keeps mount routes unconfigured and continues
serving its other local-runtime APIs.

## Merkle DAG compatibility

The public transport also supports:

- `merkledag.resolve/v0alpha1` at
  `POST /v1/compat/merkledag/resolve`; and
- `merkledag.read/v0alpha1` at `POST /v1/compat/merkledag/read`.

Both wire profiles carry `segments` as an array of opaque UTF-8 coordinates.
The transport and verifier do not split or reinterpret a segment, so
coordinates such as `"."`, `".."`, `"a/b"`, `""`, and `"\u0000"` remain
valid DAG-CBOR or DAG-JSON map keys. An empty array selects the root and is distinct from
an array containing one empty-string coordinate. The profile applies only
segment-count and per-segment byte limits; textual separator policy belongs to
the calling application.

Construct `merkledag.Client` over the shared transport and use
`ResolveMerkleDAGVerified` or `ReadMerkleDAGVerified` for the safe default:

```go
compatibility, err := merkledag.New(remote)
result, err := compatibility.ResolveMerkleDAGVerified(ctx, root, segments)
```

The corresponding `VerifyMerkleDAGResolve` and `VerifyMerkleDAGRead` helpers:

1. bind traversal to the caller-selected root and segment array;
2. recompute every returned block CID;
3. reject missing, duplicate, unreachable, or unsupported evidence blocks;
4. replay dag-pb/raw UnixFS traversal and DAG-CBOR/DAG-JSON CID-link traversal locally;
   and
5. reconstruct and compare requested file bytes and range metadata.

The verifier mirrors the gateway profile limits before allocating replay state:
at most 4,096 evidence blocks, 32 MiB of raw evidence bytes, and 16 MiB of file
data per read response.

Merkle DAG evidence is intentionally not converted into a MALT ProofList.
`VerifyMerkleDAGCARRead` remains a pure local verifier for already obtained
CARv1 evidence, but public transport does not provide the evaluator-only route
that obtains such a bundle.


## CLI output

```text
malt stat <trusted-root|alias> [path]
malt cat <trusted-root|alias> [path]
malt cat <trusted-root|alias> [path] --offset N --length N
malt rm <trusted-root|alias> <path>
malt merkledag resolve <trusted-root-cid> [path]
malt merkledag cat <trusted-root-cid> [path] [--offset N --length N]
malt bucket list
malt bucket create <name> [--layout flat-v1|rooted-v1] [--encryption e2ee]
malt bucket pull
malt bucket status
malt bucket stage <candidate-root-cid> --base-commit <commit> --base-root <root> --base-revision <revision>
malt bucket push <candidate-root-cid> [-m message]
malt bucket branches
malt bucket branch <name> [--from commit-id]
malt workspace status <plan>
malt workspace fetch <plan>
malt workspace commit <plan> [-m message]
malt workspace push <plan>
```

Native `malt add` and `malt rm` first read the selected Bucket's immutable
format, reject encrypted Buckets, materialize with the selected layout, and stage their results
automatically. `resolve`, `stat`, and `cat` use that same selected layout.
An explicit `--layout` that disagrees with the Bucket is rejected before content
work. Without a selected Bucket, content commands default to `flat-v1` and
accept an explicit layout override. `bucket stage` is the explicit bridge for
candidates materialized by another tool; its base values must have been
captured before that materialization, and the external tool remains responsible
for using the Bucket's persisted layout.

- `stat` writes one JSON object containing verified metadata and evidence.
- `cat` writes exact verified bytes only; diagnostics and JSON are not mixed
  into stdout.
- `--offset` and `--length` must be supplied together. Ranges past EOF are
  clipped and a zero length returns an empty body.
- `rm` writes one JSON object with `base_root`, `candidate_root`, and
  `accepted: false`. When the first argument is an alias, the candidate is
  recorded but not promoted.
- `merkledag resolve` writes the locally replayed compatibility response as
  JSON; `merkledag cat` writes exact locally replayed bytes. Both require an
  explicit CID, never consult the MALT trust store, and never claim ProofList
  verification. Their optional CLI `path` is specifically a UnixFS string-path
  adapter: it splits on `/` and rejects empty, `.`, `..`, and NUL path parts.
  Go and JSON integrations that need arbitrary IPLD coordinates should call the
  typed `segments` API directly.
