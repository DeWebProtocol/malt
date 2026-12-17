// Package observability provides process-local, monotonic gateway metrics.
// The counters deliberately have no reset operation: benchmark runners sample
// two snapshots around a run instead of mutating service state.
package observability

import (
	"sync/atomic"
	"time"

	"github.com/dewebprotocol/malt-client/storage"
)

const Profile = "gateway.metrics/v0alpha1"

// OperationSnapshot is the cumulative accounting for one gateway operation.
type OperationSnapshot struct {
	Requests      uint64 `json:"requests"`
	Errors        uint64 `json:"errors"`
	DurationNanos uint64 `json:"duration_nanos"`
	ProofBytes    uint64 `json:"proof_bytes"`
	EvidenceBytes uint64 `json:"evidence_bytes"`
}

// CASSnapshot accounts for immutable blob backend operations.
type CASSnapshot struct {
	PutRequests uint64 `json:"put_requests"`
	GetRequests uint64 `json:"get_requests"`
	HasRequests uint64 `json:"has_requests"`
	Errors      uint64 `json:"errors"`
	BytesPut    uint64 `json:"bytes_put"`
	BytesGet    uint64 `json:"bytes_get"`
}

// ArcTableSnapshot accounts for untrusted materializer operations.
type ArcTableSnapshot struct {
	GetRequests      uint64 `json:"get_requests"`
	BatchGetRequests uint64 `json:"batch_get_requests"`
	UpdateRequests   uint64 `json:"update_requests"`
	SnapshotRequests uint64 `json:"snapshot_requests"`
	IterateRequests  uint64 `json:"iterate_requests"`
	Errors           uint64 `json:"errors"`
}

// Snapshot is a point-in-time copy of all monotonic process counters.
type Snapshot struct {
	Profile       string                   `json:"profile"`
	GeneratedAt   time.Time                `json:"generated_at"`
	Resolve       OperationSnapshot        `json:"resolve"`
	Read          OperationSnapshot        `json:"read"`
	CompatResolve OperationSnapshot        `json:"merkledag_resolve"`
	CompatRead    OperationSnapshot        `json:"merkledag_read"`
	Mutation      OperationSnapshot        `json:"mutation"`
	Structure     OperationSnapshot        `json:"structure"`
	CAS           CASSnapshot              `json:"cas"`
	ArcTable      ArcTableSnapshot         `json:"arc_table"`
	Storage       *backend.StorageSnapshot `json:"storage,omitempty"`
}

type operation struct {
	requests      atomic.Uint64
	errors        atomic.Uint64
	durationNanos atomic.Uint64
	proofBytes    atomic.Uint64
	evidenceBytes atomic.Uint64
}

// Recorder owns the monotonic counters for one gateway process.
type Recorder struct {
	resolve       operation
	read          operation
	compatResolve operation
	compatRead    operation
	mutation      operation
	structure     operation
	casPut        atomic.Uint64
	casGet        atomic.Uint64
	casHas        atomic.Uint64
	casErrors     atomic.Uint64
	casBytesPut   atomic.Uint64
	casBytesGet   atomic.Uint64
	arcGet        atomic.Uint64
	arcBatchGet   atomic.Uint64
	arcUpdate     atomic.Uint64
	arcSnapshot   atomic.Uint64
	arcIterate    atomic.Uint64
	arcErrors     atomic.Uint64
}

func observe(op *operation, duration time.Duration, proofBytes, evidenceBytes int, err error) {
	op.requests.Add(1)
	op.durationNanos.Add(uint64(max(duration, 0)))
	if proofBytes > 0 {
		op.proofBytes.Add(uint64(proofBytes))
	}
	if evidenceBytes > 0 {
		op.evidenceBytes.Add(uint64(evidenceBytes))
	}
	if err != nil {
		op.errors.Add(1)
	}
}

func (r *Recorder) ObserveResolve(duration time.Duration, proofBytes int, err error) {
	if r != nil {
		observe(&r.resolve, duration, proofBytes, 0, err)
	}
}

func (r *Recorder) ObserveRead(duration time.Duration, proofBytes int, err error) {
	if r != nil {
		observe(&r.read, duration, proofBytes, 0, err)
	}
}

func (r *Recorder) ObserveMerkleDAGResolve(duration time.Duration, evidenceBytes int, err error) {
	if r != nil {
		observe(&r.compatResolve, duration, 0, evidenceBytes, err)
	}
}

func (r *Recorder) ObserveMerkleDAGRead(duration time.Duration, evidenceBytes int, err error) {
	if r != nil {
		observe(&r.compatRead, duration, 0, evidenceBytes, err)
	}
}

func (r *Recorder) ObserveMutation(duration time.Duration, err error) {
	if r != nil {
		observe(&r.mutation, duration, 0, 0, err)
	}
}

func (r *Recorder) ObserveStructure(duration time.Duration, err error) {
	if r != nil {
		observe(&r.structure, duration, 0, 0, err)
	}
}

func (r *Recorder) ObserveCASPut(bytes int, err error) {
	if r == nil {
		return
	}
	r.casPut.Add(1)
	if bytes > 0 {
		r.casBytesPut.Add(uint64(bytes))
	}
	if err != nil {
		r.casErrors.Add(1)
	}
}

func (r *Recorder) ObserveCASGet(bytes int, err error) {
	if r == nil {
		return
	}
	r.casGet.Add(1)
	if bytes > 0 {
		r.casBytesGet.Add(uint64(bytes))
	}
	if err != nil {
		r.casErrors.Add(1)
	}
}

func (r *Recorder) ObserveCASHas(err error) {
	if r == nil {
		return
	}
	r.casHas.Add(1)
	if err != nil {
		r.casErrors.Add(1)
	}
}

const (
	ArcGet = iota
	ArcBatchGet
	ArcUpdate
	ArcSnapshot
	ArcIterate
)

func (r *Recorder) ObserveArcTable(kind int, err error) {
	if r == nil {
		return
	}
	switch kind {
	case ArcGet:
		r.arcGet.Add(1)
	case ArcBatchGet:
		r.arcBatchGet.Add(1)
	case ArcUpdate:
		r.arcUpdate.Add(1)
	case ArcSnapshot:
		r.arcSnapshot.Add(1)
	case ArcIterate:
		r.arcIterate.Add(1)
	}
	if err != nil {
		r.arcErrors.Add(1)
	}
}

// ObserveArcTableError records an asynchronous iterator error without adding
// a second operation request. Iterator construction is counted separately.
func (r *Recorder) ObserveArcTableError(err error) {
	if r != nil && err != nil {
		r.arcErrors.Add(1)
	}
}

func snapshotOperation(op *operation) OperationSnapshot {
	return OperationSnapshot{
		Requests: op.requests.Load(), Errors: op.errors.Load(), DurationNanos: op.durationNanos.Load(),
		ProofBytes: op.proofBytes.Load(), EvidenceBytes: op.evidenceBytes.Load(),
	}
}

// Snapshot returns a race-free point-in-time copy of all counters.
func (r *Recorder) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{Profile: Profile, GeneratedAt: time.Now().UTC()}
	}
	return Snapshot{
		Profile:     Profile,
		GeneratedAt: time.Now().UTC(),
		Resolve:     snapshotOperation(&r.resolve), Read: snapshotOperation(&r.read),
		CompatResolve: snapshotOperation(&r.compatResolve), CompatRead: snapshotOperation(&r.compatRead),
		Mutation: snapshotOperation(&r.mutation), Structure: snapshotOperation(&r.structure),
		CAS:      CASSnapshot{PutRequests: r.casPut.Load(), GetRequests: r.casGet.Load(), HasRequests: r.casHas.Load(), Errors: r.casErrors.Load(), BytesPut: r.casBytesPut.Load(), BytesGet: r.casBytesGet.Load()},
		ArcTable: ArcTableSnapshot{GetRequests: r.arcGet.Load(), BatchGetRequests: r.arcBatchGet.Load(), UpdateRequests: r.arcUpdate.Load(), SnapshotRequests: r.arcSnapshot.Load(), IterateRequests: r.arcIterate.Load(), Errors: r.arcErrors.Load()},
	}
}
