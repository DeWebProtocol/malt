package observed_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	"github.com/dewebprotocol/malt-client/storage/arctable/versioned"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

type forwardingProbeArcTable struct {
	arctable.ArcTable
	budgetSnapshots int
}

func (p *forwardingProbeArcTable) SnapshotWithWorkBudget(
	_ context.Context,
	_ string,
	_ cid.Cid,
	budget arctable.WorkBudget,
) (arcset.ArcSet, error) {
	p.budgetSnapshots++
	if err := budget.Spend(1); err != nil {
		return nil, err
	}
	return arcset.NewSet(), nil
}

type oneUnitBudget struct {
	spent uint64
}

func (b *oneUnitBudget) Spend(work uint64) error {
	b.spent += work
	return nil
}

func TestIteratorRecordsAsynchronousErrorExactlyOnce(t *testing.T) {
	base, err := versioned.NewArcTable(versioned.WithKVStore(memory.New()))
	if err != nil {
		t.Fatal(err)
	}
	recorder := new(observability.Recorder)
	table := observed.New(base, recorder)
	ctx, cancel := context.WithCancel(t.Context())
	iterator := table.Iterate(ctx, "default", cid.Undef)
	cancel()
	if _, _, ok := iterator.Next(); ok {
		t.Fatal("canceled iterator returned a value")
	}
	if err := iterator.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("iterator error = %v", err)
	}
	_ = iterator.Err()
	iterator.Close()

	got := recorder.Snapshot().ArcTable
	if got.IterateRequests != 1 || got.Errors != 1 {
		t.Fatalf("ArcTable metrics = %#v", got)
	}
}

func TestSnapshotWithWorkBudgetForwardsAndRecordsMetrics(t *testing.T) {
	base, err := versioned.NewArcTable(versioned.WithKVStore(memory.New()))
	if err != nil {
		t.Fatal(err)
	}
	probe := &forwardingProbeArcTable{ArcTable: base}
	recorder := new(observability.Recorder)
	table := observed.New(probe, recorder)
	budget := new(oneUnitBudget)

	snapshot, err := table.SnapshotWithWorkBudget(t.Context(), "default", cid.Undef, budget)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot == nil || probe.budgetSnapshots != 1 || budget.spent != 1 {
		t.Fatalf("snapshot = %#v, calls = %d, spent = %d", snapshot, probe.budgetSnapshots, budget.spent)
	}
	got := recorder.Snapshot().ArcTable
	if got.SnapshotRequests != 1 || got.Errors != 0 {
		t.Fatalf("ArcTable metrics = %#v", got)
	}
}
