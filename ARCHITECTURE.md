# MALT Local Runtime Architecture

## Boundary

This repository contains the user-controlled local runtime and the reusable
MALT node. The CLI, foreground mode and local API share application services.
The daemon runs local jobs and mounts. A separate command serves a private
Bucket using the same node services that a Go host can embed.

It owns:

- the `malt` CLI and local daemon lifecycle;
- trusted/candidate root state and explicit acceptance;
- managed-Bucket base/remote/stash state and stash-before-fetch synchronization;
- public `nodeapi` service capabilities shared with Gateway and its HTTP adapter;
- node authentication, CAS, persistent ArcTable versions and KV adapters.
- single-owner history and an optional loopback HTTP Gateway.
- UnixFS path, manifest, fixed-list payload, import, and range-body semantics;
- IPFS-compatible Merkle DAG UnixFS import as an alternative runtime target;
- local replay verification for gateway Merkle DAG compatibility reads;
- application-level payload-byte verification.
- indexed local workspaces, signed snapshots, verified checkout, restore and scheduling.

Benchmark process adapters, replay workers, experiment fixtures, accounting,
plans, suites and provenance belong in `malt-evaluation`. Its adapters exercise
this node through public capabilities at a pinned module version. This runtime
and Gateway provide edge and cloud node implementations; measurements remain
outside the node implementation.

It depends on `github.com/dewebprotocol/malt-core` for canonical graph types,
typed query/candidate/batch contracts, local verification, CID rules, and
commitment implementations. It must not copy or redefine those contracts.

`nodeapi` owns the transport-independent contract above Core. Clients can
reach a self-hosted or managed Gateway through `transport.Client`. Local and
hybrid CAS adapters implement the immutable-byte ports. Clients verify the
results against their selected Roots regardless of where proofs are computed.
See [Public Node API](docs/node-api.md) for the capability matrix and shared
conformance suites.

## Embedded node and self-hosting

`node.Open` borrows an exclusively held KV namespace and an optional blob
store. The caller owns store lifetimes. The node uses the native store for
blobs by default. Opening a node starts no listener and reads no client trust
state. Hosts with their own access and publication policies can compose
`node.Authentication` and `node.NewCAS` with scoped stores.

The single-owner composition binds its history to the owner `self`, Bucket ID
and layout. Before publication, `node/history` verifies the signed Push,
checks that any referenced change set is present and prepares the candidate
Root for publication. It writes the commit, ref and
receipt in one KV batch. Repeating the operation with the same intent returns
its receipt. A divergent update from a known base goes to a read-only
conflict ref. A new writable branch can point at that commit. This mode
performs no automatic merge.

Durable ArcTable versions retain their physical lineage independently of the
commit graph. The node materializes the current Head after publication and can
restore that view on reopen or retry. A stale receipt cannot roll back a
newer Head. Client acceptance remains a separate local operation.

`malt gateway serve` opens a private Badger store and serves one Bucket on
loopback using bearer authentication. This process exposes no daemon control
routes. See [Self-hosting](docs/self-hosting.md).

## Data flow

```text
UnixFS path / local files
          |
          v
  MALT local runtime application adapter
          |
          | Core query/candidate/batch values and node CAS/dataset requests
          v
  public nodeapi capability
          |
          v
 Gateway HTTP (self-hosted or managed) / Local CAS / Hybrid / future Peer
          |
          | result + ProofList + payload bytes
          v
  local MALT core verification
          |
          v
accepted application result or candidate root
```

Application separators are parsed here. MALT core receives typed segment
arrays and resolves canonical arcs; HTTP uses JSON arrays rather than assigning
core semantics to `/`, `.`, or `[]`.

Native UnixFS supports `flat-v1` (default) and `rooted-v1`. Flat authenticates
all paths at the top Root. Rooted authenticates immediate children at each
directory. Managed Bucket metadata determines the layout for that Bucket.

`unixfs/planner.Prepare` opens only directories needed by ordered filesystem
intent. It retains verified immutable Core Writers by exact Root in a per-planner
LRU bounded to 64 Roots and a conservative 64 MiB charge. Untouched subtrees retain
their authenticated bindings without a recursive audit during a local edit.
Candidate export remains complete under the current Core wire contract.

`writeplan` collects local blocks, ordered candidates, base/final Roots and,
for write-back, journal transaction identity before remote writes. Native
add/rm and encrypted snapshots share its exact-CID/Root persistence executor;
ordinary native writes use a private disk spool, encrypted backups retain their
existing ciphertext spool. The executor preserves optional CAS batch writes,
bounded to 4,096 blocks and 8 MiB of decoded bodies, with larger individual
blocks using the single-block port. Every block acknowledgement is checked
before candidate installation. Write-back uses the atomic authentication batch
receipt. Initial/import candidate installation remains child-before-parent,
with individual acknowledgements and no cross-object atomicity claim.
Publication and candidate/accepted-root policy remain outside this package.

For `malt add --target merkle-dag`, the runtime uses Boxo to construct explicit
dag-pb UnixFS blocks and writes those immutable blocks through the same untrusted
gateway CAS. That path returns a Merkle DAG CID and does not invoke MALT
resolve/read/proof semantics. Supporting both targets is a runtime feature, not
an indication that Merkle DAG semantics belong in core.

The gateway may execute Merkle DAG traversal as a compatibility service. In
that flow it returns every touched CID-bound block. The local runtime hashes
each block and independently replays UnixFS traversal from the caller-selected
Merkle DAG root. This is Merkle DAG authentication, not MALT authentication,
and uses `merkledag.resolve/v0alpha1` and `merkledag.read/v0alpha1`, never a
ProofList. Resolve replay also follows DAG-CBOR/DAG-JSON map/list coordinates that
terminate at CID links; successful read replay still requires a UnixFS file.
The compatibility wire contract carries coordinates as a typed `segments`
array. Each segment is opaque UTF-8 data rather than a URL or filesystem path
component, so values such as `.`, `..`, `a/b`, the empty string, and U+0000 are
looked up exactly. Only the CLI's optional UnixFS string path applies `/`
splitting and portable path restrictions.

## Application, transport, and trust policy

The dependency direction is deliberate:

```text
cmd/malt and internal/daemon -> application use cases
cmd/malt gateway serve -> gateway -> node -> storage / nodeapi / MALT Core
application -> unixfs / merkledag / trust narrow ports
application/backup -> workspace / bucketsync / unixfs / unixfs/encrypted / trusted-root narrow ports
unixfs     -> MALT core verifier + narrow transport ports
merkledag  -> CID/link replay + fixed profile transport
trust      -> accepted/candidate root persistence
transport  -> Gateway/local/hybrid adapters; never imports unixfs, merkledag, or trust
bucketsync -> nodeapi.DatasetBranch + independent durable synchronization metadata
malt-evaluation adapters -> public nodeapi / runtime capabilities (external dependency)
```

`transport.Client` is one reusable HTTP connection, but consumers depend on
the narrow `Authentication`, `AuthenticationWriter`, `AuthenticationBatch`, `CAS`, or `Diagnostics` interfaces rather
than a single mega-interface. Merkle DAG compatibility is exposed only through
the fixed `PostMerkleDAGResolve` and `PostMerkleDAGRead` capabilities; there is
no arbitrary profile-route escape hatch. Transport results remain untrusted.
The public transport also does not expose evaluation instance credentials,
bootstrap control, unchecked raw-CAS reads, or the selective-CAR route. Those
disposable-Gateway capabilities live under `malt-evaluation/internal/nodeeval`
and can only be composed by evaluator adapters.

`transport/local` is a bounded, atomic, owner-private durable CAS and verifies
the complete body on both `Get` and `Has`. `transport/hybrid` is transport-level
policy: Gateway is the persistence primary, a local CAS is a non-authoritative
read-through cache, and primary bytes are independently CID-verified before
return. Cache presence can never satisfy primary `Has`. The default runtime
configuration remains `gateway`. The `local` CAS policy supports local-only
Merkle-DAG import. Native Bucket clients use `gateway` or `hybrid` even when
connecting to a server on the same machine. `nodeapi/nodetest` runs the same CAS
contract against mock, Gateway HTTP, local, hybrid, and a peer-loopback adapter;
the loopback proves the port boundary without declaring a P2P wire profile.

The local CAS pins its boundary with descriptor/handle-relative no-follow
operations. Verified reads reject unsafe ownership, permissions, links, or
reparse metadata and unreadable or non-regular target objects without modifying
the inode; only an atomic protected `Put`
can repair an exact target. Block directories are selected from the first
multihash digest byte, not the shared multihash algorithm header. An unreadable
shard is corruption but is not automatically chmodded or replaced because it
may contain unrelated blocks; repair current-user ownership and `0700` mode
offline before retrying. Runtime CAS
creation confirms the boundary and walks descriptor-relative parent handles to
sync every ancestor directory entry outward to the filesystem root; retries
repeat that chain after any failed directory sync. Runtime CAS
composition preserves explicit resource ownership: plan services and CLI
operations close after use, writable bindings close on detach, and the read-side
router closes during mount-manager shutdown. Failed releases remain observable
and higher-level cleanup remains retryable. Platform `os.File.Close` calls are
terminal even when they report an error, so invalid handles are discarded and
never reused while the diagnostic is still surfaced. The first local-CAS
`Close` attempt also terminally disables all later I/O; a retry may only finish
cleanup ownership.
Each platform mount also owns one reference-counted read-side View lease. Normal
unmount, failed mount rollback, unexpected session exit, and shutdown release it
after detach/write-binding cleanup; the router closes the service at the last
reference and retains failed release ownership for retry.
While the last release is pending, new mounts fail rather than reviving a
partially closed service; after cleanup they open a fresh route.
The `application` layer supplies the caller-selected root, composes verified
UnixFS or Merkle DAG reads, records mutation results as candidates, and exposes
explicit candidate acceptance for both CLI and daemon adapters. The `trust`
package alone persists accepted roots and performs promotion.

`bucketsync` is separate from `trust`. The caller captures the exact Bucket
commit/root/revision before materialization and stages the candidate against
that base before any remote fetch. Push refuses candidates without this durable
binding. Fetch updates observed remote metadata without changing that stash. A
subsequent push can therefore be fast-forwarded, merged, or preserved by the
Gateway without silently replacing local work. Neither pull nor push promotes
a Gateway head into trusted-root policy.

An explicit CID is parsed before any accepted-root alias lookup. Consequently,
explicit-CID resolve/read/write operations do not require the alias store to
exist or be readable; only alias selection opens that local state. The application selects a creation profile and computes typed candidates locally.
Directory payloads use an explicit system binding; Positional file payloads
carry authenticated chunk geometry. Existing Root updates preserve their
descriptor. The transport returns an exact batch receipt, which is checked
against the locally computed base, Root, transaction and digest.

## Verified UnixFS facade

`unixfs` owns the transport-neutral native reader/writer facade. Its remote
port contains typed MALT authentication queries; CAS and candidate
materialization are separate narrow capabilities. The facade:

1. parses `/` as UnixFS application syntax;
2. constructs requests from a caller-selected trusted root;
3. verifies every resolve/read result locally;
4. requires primitive list reads to start at the verified resolve target;
5. checks raw blocks and directory manifests against authenticated CIDs;
6. checks list-range segments and the assembled body; and
7. returns removal output only as an unaccepted candidate root.

`Stat` uses a bounded one-byte measured-list query to authenticate size and
chunk metadata without returning an O(file-size) segment list. Actual range
reads carry their own exact range proof.

## Daemon

The daemon is a local control plane for trusted-root state. It listens only on
a user-owned Unix socket with mode `0600`, or an owner/system-only Windows
named pipe derived from the state path. It does not expose a public proof
verification endpoint and does not make a gateway-generated root trusted. A
managed background daemon is bound to its state file by a random lifecycle
instance token; `stop` and `restart` signal a PID only after the private
identity endpoint authenticates that same instance. Daemon API calls and
foreground CLI commands share a cross-process trust-store lock and reload the
latest state before every read or mutation, so neither can overwrite a newer
explicit trust decision with a stale in-memory snapshot. Candidate creation
and acceptance also carry the accepted base root: if that root has advanced,
the operation fails as stale instead of applying a sibling transition.

The same private HTTP-over-socket control plane accepts manual backup
requests and runs configured interval jobs. Manual and scheduled executions
share one serialized runner. The scheduler reloads configuration and persists
its last check, attempt, success, error, and candidate result in a `0600` local
history file. A cross-process operation lock also excludes the advanced
foreground bypass from a concurrent daemon backup. CLI restore remains a
foreground operation because the caller must explicitly select a trusted root
and a destination filesystem path.

The plan index records the local snapshot, independently of the remote
tracking ref and accepted Root. After online initialization of the branch,
commitment profile and signing identity, a client can commit while offline.
One unpublished commit per plan freezes its payloads, candidate, original
parent and client signature in local state. A timeout or lost
Gateway response can replay the same push. The index and pending snapshot
are private client data. The index includes plaintext path and file metadata
even for an encrypted Bucket.

Fetching a new ref leaves the edit base unchanged until the corresponding
version is installed. Checkout journals changed paths, keeps untouched
files in place and retains displaced originals beside the working directory.

The daemon exposes its management API only over the private socket or pipe.
Starting the optional Bucket HTTP server leaves that boundary intact. A GUI
may use the private management API while backup, trust and key policy remain
in the runtime.

## Encrypted filesystem backup boundary

At bind time the client pins the Bucket layout and encryption. Ordinary Flat
and Rooted UnixFS map one working directory to the Bucket root. The ordinary
path uses no backup encryption keys. An explicitly encrypted Flat Bucket
stores the source tree as the runtime-owned
`malt.encrypted-unixfs/v1` application profile. Dataset, directory, and file
nodes are MALT Maps. Their `@payload` bindings authenticate encrypted
manifests; regular file roots additionally authenticate `@content`, which is a
raw ciphertext block or a MALT List of fixed-size ciphertext chunks. Directory
Map keys are HMAC-derived opaque tokens. Plaintext names live only in the
encrypted parent manifest, which is the shared `readdir` description for the
daemon, filesystem adapter, local API, and authorized browser code.

The enforced read sequence is:

```text
caller-selected accepted/explicit root
    -> locally verified path ProofList
    -> authenticated opaque-token target and payload CID
    -> CID-verified encrypted manifest or file chunk
    -> XChaCha20-Poly1305 decryption with bound context
    -> verified directory view, file range, or safe materialization
```

MALT proofs authenticate the selected relation, CIDs bind the returned
ciphertext bytes, and AEAD rejects a wrong key, nonce, context, or modified
ciphertext. An untrusted Gateway head, unchecked raw-CAS read, cache-presence
shortcut, or decryption before ProofList/CID verification must never enter this
path.

The local keyring stores one master key per epoch with mode `0600`. A
domain-separated HMAC-SHA-256 derivation produces a per-Bucket key in memory.
Plaintext tree fingerprints used for automatic change detection remain in
local history and are never uploaded. Original source names are inside
encrypted manifests, although ciphertext size, update timing, opaque-token
relations, and access patterns remain visible. The epoch-1 namespace key keeps
tokens stable across later content-key rotations. This is a runtime application
profile; it does not change MALT Core or the existing plaintext semantics of
`malt add`.

## Packages

- `cmd/malt`: CLI, daemon and self-hosted Gateway process lifecycle.
- `node`: authentication and CAS services and single-owner composition.
  `node/profile` contains native capabilities, `node/httpapi` the shared HTTP
  values and `node/history` the single-owner signed history.
- `storage`: backend contracts, KV adapters, ArcTable, CAS, native execution,
  materialization cache and durable file helpers.
- `gateway`: single-owner HTTP adapter and loopback server.
- `application`: reusable trusted-root, UnixFS, and Merkle DAG use cases shared
  by command and daemon adapters.
- `workspace`: local file index and working-tree change detection.
- `application/backup`: ordinary and encrypted workspace operations, Bucket
  publication, verified checkout and restore, history and automatic scheduling.
- `application/add`: reusable ignore-aware local-input staging, symlink policy,
  Flat and Rooted MALT materialization, Merkle DAG import, and candidate recording.
- `application/writeback`: transport-neutral replay over an exact leased
  staging batch. It verifies payload-store CIDs, obtains a bounded verified
  typed candidate graph, delegates only canonical intent planning, verifies the
  exact durable receipt, records a candidate, and atomically completes or
  conflicts the batch. It has no accepted-root promotion method and imports no
  concrete transport.
- `transport`: untrusted Gateway HTTP adapter and narrow capability interfaces;
  `transport/local` provides durable local CAS, `transport/hybrid` owns
  Gateway-primary/read-through policy, and `nodeapi/nodetest` provides
  adapter conformance.
- `bucketsync`: durable Bucket base/remote/stash state and push orchestration.
- `trust`: observed, candidate, and accepted root policy plus durable local
  persistence.
- `cache`: non-authoritative payload bodies and metadata bound to exact
  dataset/branch/root/revision/CID/encryption-epoch identity; verified hits
  recheck the CID and locally revalidate cached proof evidence. Candidate
  bodies remain local non-authoritative state and cannot enter verified reads.
  Dirty-body recovery preflights metadata and actual file size, streams CID
  verification, and supports bounded full/range reads without an unbounded
  `os.ReadFile` allocation.
- `journal`: ordered local filesystem-operation intent, immutable retry
  identity, and offline/pending/conflict/completed replay state; it has no root
  acceptance capability.
- `filesystem/service`: platform-neutral read-only filesystem semantics over
  an immutable caller-selected dataset/root/revision/encryption view. It
  uses the payload-lazy `unixfs.LookupReader` to revalidate projection on each
  read, uses the cache only for raw CID-bound payloads, and keeps List payloads
  on the authenticated range path.
- `filesystem/staging`: a platform-neutral local dirty overlay over the
  verified read-only service. It records whole-file/offset write, truncate,
  mkdir, rename, and unlink intent against an exact immutable View, pins local
  file handles to a payload CID, exclusively leases both cache and journal
  paths across processes, survives restart through those stores, and reports
  only local journal durability from `Fsync`. Its upload-batch methods freeze
  exact replay identities and atomically complete or conflict the batch, but it
  performs no network I/O, candidate-root computation, or trust mutation.
  The current whole-file overlay defaults to a 256 MiB staged-file ceiling and
  rejects a larger existing file, offset end, truncate size, or replacement
  body before remote or local body materialization. Restart reconciliation
  preserves an oversized dirty record but returns the typed limit error after
  metadata/file-size preflight and streaming verification. Chunked/sparse
  staging is a later implementation step rather than an implied unbounded allocation.
- `filesystem/mount`: durable desired/pending-unmount records, restart
  reconciliation, a process-held exclusive manager lease, immutable local-View
  selection, and narrow read-only plus opt-in writable platform contracts. A
  write-back Spec defaults to Flat and preserves local conflicts. It receives
  a session-owned writable binding only when the composed application
  service implements it. The complete Spec and selected accepted View bind the
  layout, staging state, and trust identity; the registry reserves at most one
  writer per dataset/branch. An adapter that returns a partial session or a
  binding whose `Close` fails leaves a cleanup-only, non-active lifecycle entry;
  mount/unmount/shutdown retries retain ownership until detach and Close both
  succeed. The package does not implement trust or network access. Targets
  without a kernel-backed, process-released lease fail closed before opening
  the mount registry.
- `filesystem/platform/fuse`: Linux-only FUSE syscall translation. Read-only
  is the default and remains kernel-enforced. An explicit write-back mount with
  a matching View-bound capability maps create, offset write, truncate, mkdir,
  rename, unlink, rmdir, and local fsync while continuing to reject unsupported
  metadata, xattr, link, device, and allocation operations. Writable handles
  use direct I/O and re-open the current overlay for reads so write-after-read
  cannot expose a pinned pre-write body. Mount-local stable logical paths move
  atomically with rename; orphaned nodes never reuse a recreated path, and
  forgotten nodes cannot be revived by new operations. Existing open handles
  remain registered through release and follow atomic renames. Unlink or
  overwrite-rename returns `EBUSY` for an open target until the staging layer
  gains stable object handles. `Flush` adds no durability claim;
  `Fsync` requires local durability and rejects accepted-root claims. Exact
  `/proc/self/mountinfo` ownership is still verified before recovering even a
  disconnected stale mount. The adapter has no trust or transport access.
- `localapi`: reusable client for the private daemon control plane, shared by
  the CLI and future thin GUI adapters without direct trust-store mutation.
- `internal/runtime`: process-independent composition of local accepted-root
  selection, per-dataset Gateway verified readers, non-authoritative cache,
  durable mount lifecycle, and the outer platform adapter. For an explicit
  write-back Spec it also owns the concrete per-dataset/branch binding of
  staging state, Flat and Rooted UnixFS planning, isolated MALT Core Writer state,
  the untrusted Gateway typed candidate transport, and candidate-only trust policy.
  Before replay it durably freezes the selected layout for that state directory;
  remounting the same dataset/branch with a different profile fails closed.
  Candidate recording and exact journal completion share the accepted-root
  promotion fence, and post-lease initialization errors return a cleanup-only
  binding to the manager. The binding keeps local journal durability, verified
  remote persistence, and accepted-root promotion separate. Non-Linux targets
  leave mount control unconfigured until a native adapter exists.
- `merkledag`: isolated compatibility profile adapter and local CID/link replay.
- `merkledag/importer`: IPFS-compatible UnixFS DAG construction.
- `internal/daemon`: local Unix-socket/Windows-pipe runtime control API,
  including optional mount lifecycle routes backed by the shared manager.
- `internal/keyring`: runtime-owned backup epoch keys and per-Bucket derivation.
- `internal/durablefile`: platform-specific parent-directory synchronization
  after security-sensitive atomic state replacement.
- `internal/filelock`: blocking, timed, and immediate cross-process locks for runtime-owned state
  transitions, with stateful idempotent unlock/close release so an unlock error
  retains a retryable descriptor and a completed unlock is never repeated on an
  invalid handle.
- `internal/securefile`: owner-only Unix file modes and protected
  owner-and-SYSTEM Windows file DACLs.
- `internal/cas`: runtime-side CAS helpers and byte verification.
- `unixfs/model`: UnixFS application values and path rules.
- `unixfs`: verified UnixFS reader/writer facade, staging, materialization,
  and payload verification.
- `unixfs/encrypted`: runtime-owned encrypted dataset/directory/file manifest
  profile, opaque namespace tokens, AEAD chunking, owner-local snapshot CAS,
  local KZG/IPA Prefix/Positional computation, exact remote-publication checks,
  verified full/range reads, and rooted plaintext materialization; it imports
  no trust or concrete transport package.
- `unixfs/planner`: flat-v1/rooted-v1 filesystem-intent projection over
  verified complete typed candidates. It reconstructs and validates the existing
  manifest/tree projection, applies ordered journal intent, uploads canonical
  manifests with exact returned-CID checks, and emits child-before-parent
  exact candidate batches computed by Core. It has no trust, filesystem,
  HTTP, or concrete transport capability.

The `internal` packages are not compatibility promises. The public
`application`, `application/writeback`, `bucketsync`, `cache`, `filesystem/service`,
`filesystem/staging`, `filesystem/mount`, `journal`, `localapi`, `transport`,
`nodeapi`, `node`, `storage`, `gateway`, `trust`, `unixfs`, `unixfs/encrypted`, `unixfs/planner`, and
`merkledag` packages are the intended pre-release integration surface; their
profiles remain experimental until a release policy is published.
Architecture tests fail if production packages import evaluation support, if
`cmd/` gains a non-product binary, if public transport regains an evaluation
control-plane escape hatch, or if Merkle DAG compatibility begins to depend on
transport implementation types or MALT ProofList contracts.
