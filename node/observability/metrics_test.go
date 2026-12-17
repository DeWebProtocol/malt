package observability

import (
	"errors"
	"testing"
	"time"
)

func TestRecorderUsesMonotonicSnapshots(t *testing.T) {
	recorder := new(Recorder)
	recorder.ObserveResolve(2*time.Millisecond, 17, nil)
	recorder.ObserveResolve(time.Millisecond, 0, errors.New("boom"))
	recorder.ObserveCASGet(23, nil)
	recorder.ObserveArcTable(ArcGet, nil)

	got := recorder.Snapshot()
	if got.Resolve.Requests != 2 || got.Resolve.Errors != 1 || got.Resolve.ProofBytes != 17 {
		t.Fatalf("resolve metrics = %#v", got.Resolve)
	}
	if got.CAS.GetRequests != 1 || got.CAS.BytesGet != 23 || got.ArcTable.GetRequests != 1 {
		t.Fatalf("backend metrics = %#v %#v", got.CAS, got.ArcTable)
	}
}
