# AGENTS.md

## Scope

This repository owns the user-controlled MALT local data runtime: CLI, local
daemon, accepted-root policy, UnixFS application semantics, Merkle DAG import
compatibility, pluggable transport capabilities, and payload-byte verification.
It also owns the reusable node and storage implementations and the optional
single-owner Gateway. Reproducible measurement drivers, replay
workers, experiment protocols, and accounting policy live in `malt-evaluation`
and consume public node/runtime capabilities.

## Boundaries

- Do not define MALT protocol, authentication proof, commitment, CID, schema, or canonical
  graph semantics here; use the `malt-core` module.
- Keep `module github.com/dewebprotocol/malt-client` and the release-tag block
  intact until a dedicated pre-v1 namespace-cutover PR satisfies
  `docs/runtime-module-namespace.md`; a repository rename is not authorization
  to reuse historical Core's module path. The active all-tag GitHub ruleset is
  the primary control; the workflow is defense in depth, not ref protection.
- Keep generic ArcTable, KV, CAS, node execution, and single-owner serving
  here. Keep hosted accounts, tenant authorization, quotas, and production
  deployment in the managed Gateway. The runtime must build independently of
  the managed service.
- Treat gateway responses as untrusted and verify against caller-selected
  roots locally.
- Never promote a mutation result to a trusted root without explicit local
  acceptance or an independent root-publication policy.
- Keep application separators and UnixFS path rules in this repository. Pass
  typed segment arrays to MALT core.
- Keep IPFS-style Merkle DAG import and compatibility policy here. A Merkle DAG
  root is a compatibility output, not a MALT-authenticated root or ProofList.
- Keep benchmark suites, run plans, comparison policy, result schemas, and
  result provenance in `malt-evaluation`. Do not place experiment workers or
  experiment-specific accounting in this node repository. Expose only reusable
  node/runtime capabilities and storage observation needed by external callers.

## Package Ownership

- `storage/` owns backend contracts, KV adapters, ArcTable lineage, CAS,
  native materialization and proof execution, durable files, and the
  materialization cache. Preserve typed Root identity and distinguish
  durable versions from replaceable Head views.
- `node/` provides reusable authentication and CAS services. `node.Open`
  composes a single-owner node over caller-owned stores. Keep generic
  profiles, scope, proof workers, observations and HTTP values under `node/`.
  `node/history` persists signed commits, refs and Push receipts for one
  Bucket and owner. Publication never updates client trust.
- `gateway/` serves the single-owner Bucket HTTP API. Keep it separate from
  the private daemon control API. Hosts that implement their own authorization
  and publication policy can compose the node services directly.
- `nodeapi` owns URL-free, route-free, trust-free semantic ports
  and untrusted authentication/dataset results shared by Gateway, local, peer, and
  hybrid implementations. `nodeapi/nodetest` owns the reusable adapter
  contract, `transport/local` owns the bounded durable local CAS, and
  `transport/hybrid` owns Gateway-primary/read-through-CAS policy. Hybrid `Has`
  remains primary-authoritative and every cache body is CID-verified. Local
  CAS reads reject unsafe metadata without modifying it; runtime composition
  must shard by digest bytes, preserve owned local directory handles, report a
  failed release, and retry cleanup until a confirmed close. Mounts must hold
  one read-side View lease and release the last dataset/branch reference after
  detach and binding cleanup, including failed mounts. A release-pending route
  must reject new acquisitions rather than revive a partially closed service.
  `os.File.Close` errors are terminal diagnostics: discard the invalid handle
  and never attempt I/O through it. Do not automatically chmod or replace an
  unreadable shard directory; require explicit offline owner/`0700` repair so
  unrelated blocks remain intact. The root
  `transport` package is the current Gateway HTTP adapter plus compatibility
  DTOs. None may import `trust`, `unixfs`, or `merkledag`. Do not expose
  evaluation instance credentials, bootstrap controls, unchecked raw-CAS
  reads, or selective-CAR routes here.
- `trust/` is the only package that persists observed heads, locally verified
  candidates, and accepted roots. These are separate v2 state types:
  observations cannot enter the candidate path, and neither observations nor
  candidates promote without their own explicit local acceptance action. The
  package must not depend on network or application packages. Any local
  classification whose correctness depends on one accepted root must use the
  same process and cross-process promotion fence as the trust store.
- `cache/` owns non-authoritative payload-cache metadata and bodies. Every
  verified hit must bind dataset, branch, selected root, revision, payload CID,
  and encryption epoch, recheck the CID, and invoke a local proof verifier.
  Dirty-body recovery and range reads must preflight metadata and actual file
  size, then verify the CID over the same bounded or streamed bytes they
  classify or return. Cache state must never import or mutate trust, transport,
  or application policy.
- `journal/` owns transport-neutral ordered local operation intent, retry
  identity, offline/pending/conflict state, and crash replay metadata. It may
  record a candidate/result root but cannot accept it and must not import trust,
  transport, UnixFS, or application packages.
- `filesystem/service` owns platform-neutral stat, readdir, open, and read
  semantics over a caller-selected immutable dataset view. It may compose the
  verified UnixFS reader and non-authoritative cache, but it must not import a
  concrete transport, trust store, HTTP route, or platform mount driver.
- `filesystem/staging` owns the platform-neutral read-your-writes overlay and
  locally durable whole-file/offset write, truncate, mkdir, rename, unlink, and
  fsync intent for one exact immutable dataset view. It composes `cache`,
  `journal`, and the verified read-only filesystem port, but it must not import
  transport, trust, application, HTTP, or MALT Core packages. It must
  exclusively lease both state paths across processes before reconciling or
  acknowledging intent. Local fsync is not remote persistence, candidate-root
  verification, or accepted-root promotion. Until chunked/sparse staging is
  implemented, reject whole-file materialization above the configured limit
  before remote reads or allocations.
- `application/writeback` owns transport-neutral replay of a leased staging
  batch. It plans before payload publication, uploads only final staged raw
  bodies referenced by the normalized intent, invokes the MALT Core
  typed candidate/batch workflow, verifies the durable receipt, records only a candidate,
  and then completes the exact batch under the accepted-root promotion fence or
  atomically conflicts it. It must not import a concrete Gateway transport or
  expose accepted-root promotion.
- `unixfs/planner` owns flat-v1/rooted-v1 projection from verified
  complete typed candidates plus filesystem intent into exact ordered Core
  candidates. It verifies old/new manifest CIDs and must not import trust,
  filesystem, application, HTTP, or a concrete transport.
- `filesystem/mount` owns durable desired/pending-unmount state and the
  daemon-managed lifecycle contract. One process-held registry lease excludes
  competing managers on supported Linux/macOS/BSD and Windows targets; other
  targets must fail closed before opening the registry. Platform adapters
  receive a filesystem already bound to a locally selected View. The default
  capability is read-only; an explicitly validated write-back Spec may receive
  one session-owned writable binding. Only one write-back mount may reserve a
  dataset/branch at a time. Failed platform detach or binding Close must retain
  retryable cleanup ownership and the relevant leases; confirmed detach must
  become cleanup-only before Close. Adapter Session values must reject typed
  nil and capture one stable completion channel. Adapters must not resolve
  trust aliases, observe heads, call transports directly, or own the binding
  lifetime.
- `filesystem/platform/fuse` is the outermost Linux syscall adapter. It may
  import go-fuse and `filesystem/mount`, but not trust, transport, cache,
  application, or Gateway packages. Recovery unmount must verify the exact
  MALT-owned mount identity, remain usable for disconnected FUSE roots, and
  refuse foreign or ambiguous stacked filesystems. Read-only Specs must keep
  the kernel mount read-only even if a wider dynamic capability is supplied.
  Write syscalls require both an explicit write-back Spec and a matching
  `WritableFilesystem`; their handles use the current overlay rather than a
  pinned pre-write read handle. Mount-local logical inode paths must update
  atomically with rename, and an orphaned inode must never fall back to a path
  that can be reused. A forgotten node cannot be revived by a new operation,
  while an already-open handle remains registered until release and follows
  atomic renames; unlink or overwrite-rename of an open target fails with
  `EBUSY` until object-identity-based staging exists. `Flush` cannot claim
  remote persistence, and `Fsync` succeeds only after `Sync` confirms local
  durability without accepted-root promotion.
- `localapi/` owns reusable clients for the private daemon control plane. CLI
  and future GUI adapters may use it, but it must not import trust, transport,
  cache, UnixFS, application, or Gateway packages.
- `application/` owns reusable accepted-root selection, observation/candidate recording,
  explicit acceptance, UnixFS use cases, bulk local-input staging, and Merkle
  DAG import/read orchestration shared by CLI and daemon adapters. It depends
  on narrow ports, not Cobra or arbitrary transport routes.
- `application/backup.BatchRunner` owns plan selection, batch execution, and
  typed partial-failure aggregation. Foreground, daemon, and scheduled adapters
  must use that same runner contract.
- `bucketsync` uses the transport-neutral dataset branch capability. The old
  concrete Gateway DTO adapter and Open/OpenBranch compatibility entrypoints
  are removed; keep production callers on OpenRemote/OpenRemoteBranch.
- `internal/runtime` is the process-independent composition root. It may bind
  concrete local configuration, transport, trust, keyring, synchronization,
  UnixFS, verified filesystem, cache, and platform-mount capabilities into
  application services; command handlers must not duplicate that composition.
  An explicit write-back mount is bound here from one exact accepted View to
  per-dataset/branch staging, a declared UnixFS planner, an isolated Core
  Writer, untrusted transport capabilities, and candidate-only trust policy.
  It durably freezes the layout profile for that dataset/branch before replay;
  a changed layout must fail closed while the state is retained. Initialization
  after lease acquisition must return a cleanup-only partial binding on error so
  the mount manager can retry release. The binding must never infer remote
  persistence from cache/journal state or promote an accepted root.
- `unixfs/` owns the MALT-authenticated UnixFS facade, staging,
  materialization, and payload/range verification. Keep reusable UnixFS
  behavior here rather than under `cmd/malt`. Its typed authentication adapter
  consumes narrow current authentication capabilities. No legacy Gateway DTO
  or mutation compatibility adapter is retained.
- `merkledag/` owns the compatibility adapter and local CID/link-evidence
  replay; `merkledag/importer` owns import construction. Do not represent this
  evidence as a MALT ProofList.
- `cmd/malt/` is the process/composition adapter. Command handlers should
  select configured runtime services, call `application/` use cases, and
  format results, not become a second UnixFS, trust, or plan-composition
  implementation. `cmd/` contains only the supported `malt` product binary.
- Preserve `internal/architecture` dependency tests when adding packages or
  moving responsibilities.

## Validation

For Go changes, run `gofmt`, `git diff --check`, `GOWORK=off go test ./...`,
`GOWORK=off go vet ./...`, and `GOWORK=off go build -buildvcs=false ./...`
before committing. Also run a Windows cross-build with `GOWORK=off` for changes
to daemon lifecycle, locking, filesystem, or CLI code. Apply the shared host's
resource limits to full-module checks. Documentation-only changes require
relevant content checks and `git diff --check`, not a full Go suite.

For node changes, target `./storage/... ./node/... ./gateway`. Windows
coverage includes `./storage/kv/badger ./storage/arctable/versioned ./node/... ./gateway`.
Run managed integration tests in the service's own checkout.

This repository may be a standalone checkout or a pinned submodule of
`malt-integration`. Follow the parent `AGENTS.md` when present and the
integration guide when working inside that checkout. Its ancestor `go.work`
can substitute local modules, so check `go env GOWORK` and actual module
directories before validation.
The integration repository is the parent checkout, with its workspace at
`../go.work` and its orchestration scripts at `../scripts/`.

Use the integration root's `scripts/verify-go.sh` for pinned Go combinations.
For development branches/worktrees, run the selected evaluator's boundary
checker with absolute `MALT_CORE_REPO`, `MALT_RUNTIME_REPO`, and `GATEWAY_REPO`
paths and `MALT_INTEGRATION_REQUIRED=1`; record HEADs and dirty states.
Standalone runtime checks and Gateway-owned product E2E remain separate
validation boundaries.

Use a topic branch and PR for runtime changes. Create a branch before editing
a detached submodule, push child commits to this repository, and update
integration Git links only in a separate reviewed integration change.
