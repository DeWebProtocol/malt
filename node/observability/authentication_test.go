package observability

import (
	"context"
	"testing"

	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/maltcid"
)

type nilOpeningBackend struct{ commitment.Backend }

func (*nilOpeningBackend) PrepareOpening(commitment.Value, []commitment.Cell) (commitment.Opening, error) {
	return nil, nil
}

func TestObservationPreservesNilOpeningForCoreValidation(t *testing.T) {
	backend := ObserveBackend(context.Background(), &nilOpeningBackend{}, maltcid.IPA256)
	root, err := commitment.NewValue(maltcid.IPA256, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	opening, err := backend.(commitment.PreparedProver).PrepareOpening(root, nil)
	if err != nil || opening != nil {
		t.Fatalf("wrapper hid invalid nil opening: opening=%v err=%v", opening, err)
	}
}
