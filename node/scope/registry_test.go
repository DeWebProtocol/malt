package scope

import (
	"context"
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
)

func TestRegistryPersistsMonotonicLifecycle(t *testing.T) {
	store := memory.New()
	registry, err := NewRegistry(store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	created, err := registry.Ensure(ctx, "default")
	if err != nil || created.State != StateActive {
		t.Fatalf("Ensure() = %#v, %v", created, err)
	}
	readOnly, err := registry.Transition(ctx, "default", StateReadOnly)
	if err != nil || readOnly.State != StateReadOnly {
		t.Fatalf("Transition() = %#v, %v", readOnly, err)
	}
	if !errors.Is(registry.RequireWritable(ctx, "default"), ErrReadOnly) {
		t.Fatal("read-only scope allowed write")
	}
	if err := registry.RequireReadable(ctx, "default"); err != nil {
		t.Fatalf("read-only scope rejected read: %v", err)
	}
	if _, err := registry.Transition(ctx, "default", StateActive); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("reverse transition = %v", err)
	}
	if _, err := registry.Transition(ctx, "default", StateArchived); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(registry.RequireReadable(ctx, "default"), ErrArchived) {
		t.Fatal("archived scope allowed read")
	}
	reopened, err := registry.Ensure(ctx, "default")
	if err != nil || reopened.State != StateArchived {
		t.Fatalf("Ensure reopened archived scope: %#v, %v", reopened, err)
	}
	values, err := registry.List(ctx)
	if err != nil || len(values) != 1 || values[0].ID != "default" {
		t.Fatalf("List() = %#v, %v", values, err)
	}
}
