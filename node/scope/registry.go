// Package scope owns the gateway's persistent execution-scope lifecycle.
// Scope metadata never selects or publishes an authoritative MALT root.
package scope

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv"
)

var (
	ErrNotFound          = errors.New("execution scope not found")
	ErrReadOnly          = errors.New("execution scope is read-only")
	ErrArchived          = errors.New("execution scope is archived")
	ErrInvalidID         = errors.New("invalid execution scope ID")
	ErrInvalidState      = errors.New("invalid execution scope state")
	ErrInvalidTransition = errors.New("invalid execution scope transition")
)

var scopePrefix = []byte("gateway/scope/")

type State string

const (
	StateActive   State = "active"
	StateReadOnly State = "read_only"
	StateArchived State = "archived"
)

// ExecutionScope is persistent service metadata for one materialization
// namespace. Root publication and client trust remain separate concerns.
type ExecutionScope struct {
	ID        string    `json:"id"`
	Namespace string    `json:"namespace"`
	State     State     `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Registry persists scope metadata in the gateway KV store. Its mutex makes
// transitions atomic within one process; a future multi-process deployment
// must replace it with transactional compare-and-swap storage.
type Registry struct {
	store        kvstore.KVStore
	mu           sync.RWMutex
	now          func() time.Time
	listenersMu  sync.Mutex
	listeners    map[uint64]func(ExecutionScope)
	nextListener uint64
}

type readLeaseContextKey struct{}

// WithReadLease marks ctx after the caller has acquired a process-local read
// lease for the complete operation. Nested storage adapters use this marker to
// avoid recursively acquiring the same RWMutex while a writer is waiting.
func WithReadLease(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, readLeaseContextKey{}, id)
}

// HasReadLease reports whether ctx carries the lease marker for id.
func HasReadLease(ctx context.Context, id string) bool {
	value, _ := ctx.Value(readLeaseContextKey{}).(string)
	return value != "" && value == id
}

func NewRegistry(store kvstore.KVStore) (*Registry, error) {
	if store == nil {
		return nil, fmt.Errorf("scope registry KV store is nil")
	}
	return &Registry{store: store, now: func() time.Time { return time.Now().UTC() }, listeners: make(map[uint64]func(ExecutionScope))}, nil
}

// Ensure creates the configured scope once. Commitment backends are selected
// from typed roots and are not persistent scope identity.
func (r *Registry) Ensure(ctx context.Context, id string) (ExecutionScope, error) {
	if err := validateID(id); err != nil {
		return ExecutionScope{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	current, err := r.get(ctx, id)
	if err == nil {
		return current, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return ExecutionScope{}, err
	}
	now := r.now()
	created := ExecutionScope{ID: id, Namespace: id, State: StateActive, CreatedAt: now, UpdatedAt: now}
	if err := r.put(ctx, created); err != nil {
		return ExecutionScope{}, err
	}
	return created, nil
}

func (r *Registry) Get(ctx context.Context, id string) (ExecutionScope, error) {
	if err := validateID(id); err != nil {
		return ExecutionScope{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.get(ctx, id)
}

func (r *Registry) get(ctx context.Context, id string) (ExecutionScope, error) {
	raw, err := r.store.Get(ctx, key(id))
	if errors.Is(err, kvstore.ErrNotFound) {
		return ExecutionScope{}, ErrNotFound
	}
	if err != nil {
		return ExecutionScope{}, err
	}
	var value ExecutionScope
	if err := json.Unmarshal(raw, &value); err != nil {
		return ExecutionScope{}, fmt.Errorf("decode execution scope %q: %w", id, err)
	}
	if value.ID != id || value.Namespace != id || !validState(value.State) {
		return ExecutionScope{}, fmt.Errorf("execution scope %q metadata is invalid", id)
	}
	return value, nil
}

func (r *Registry) List(ctx context.Context) ([]ExecutionScope, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	iterator := r.store.NewIterator(ctx, scopePrefix, kvstore.PrefixEnd(scopePrefix))
	defer iterator.Close()
	values := make([]ExecutionScope, 0)
	for iterator.Next() {
		var value ExecutionScope
		if err := json.Unmarshal(iterator.Value(), &value); err != nil {
			return nil, fmt.Errorf("decode execution scope record: %w", err)
		}
		if err := validateID(value.ID); err != nil || value.Namespace != value.ID || !validState(value.State) {
			return nil, fmt.Errorf("execution scope record is invalid")
		}
		values = append(values, value)
	}
	if err := iterator.Err(); err != nil {
		return nil, err
	}
	sort.Slice(values, func(i, j int) bool { return values[i].ID < values[j].ID })
	return values, nil
}

// Transition applies a monotonic state change. Repeating the current state is
// idempotent; archived scopes cannot be reopened.
func (r *Registry) Transition(ctx context.Context, id string, next State) (ExecutionScope, error) {
	if err := validateID(id); err != nil {
		return ExecutionScope{}, err
	}
	if !validState(next) {
		return ExecutionScope{}, ErrInvalidState
	}
	r.mu.Lock()
	current, err := r.get(ctx, id)
	if err != nil {
		r.mu.Unlock()
		return ExecutionScope{}, err
	}
	if current.State == next {
		r.mu.Unlock()
		return current, nil
	}
	allowed := current.State == StateActive && (next == StateReadOnly || next == StateArchived) || current.State == StateReadOnly && next == StateArchived
	if !allowed {
		r.mu.Unlock()
		return ExecutionScope{}, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, current.State, next)
	}
	current.State = next
	current.UpdatedAt = r.now()
	if err := r.put(ctx, current); err != nil {
		r.mu.Unlock()
		return ExecutionScope{}, err
	}
	r.mu.Unlock()
	r.notifyTransition(current)
	return current, nil
}

// SubscribeTransitions registers a process-local lifecycle observer. The
// callback runs synchronously after the persistent transition is committed and
// after the registry lock is released. The returned function is idempotent.
func (r *Registry) SubscribeTransitions(listener func(ExecutionScope)) func() {
	if r == nil || listener == nil {
		return func() {}
	}
	r.listenersMu.Lock()
	id := r.nextListener
	r.nextListener++
	r.listeners[id] = listener
	r.listenersMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.listenersMu.Lock()
			delete(r.listeners, id)
			r.listenersMu.Unlock()
		})
	}
}

func (r *Registry) notifyTransition(value ExecutionScope) {
	r.listenersMu.Lock()
	listeners := make([]func(ExecutionScope), 0, len(r.listeners))
	for _, listener := range r.listeners {
		listeners = append(listeners, listener)
	}
	r.listenersMu.Unlock()
	for _, listener := range listeners {
		listener(value)
	}
}

func (r *Registry) RequireReadable(ctx context.Context, id string) error {
	release, err := r.AcquireReadable(ctx, id)
	if err == nil {
		release()
	}
	return err
}

func (r *Registry) RequireWritable(ctx context.Context, id string) error {
	release, err := r.AcquireWritable(ctx, id)
	if err == nil {
		release()
	}
	return err
}

// AcquireReadable holds a process-local lifecycle lease until release. A
// transition to archived waits for in-flight reads and prevents new ones.
func (r *Registry) AcquireReadable(ctx context.Context, id string) (func(), error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	r.mu.RLock()
	value, err := r.get(ctx, id)
	if err != nil {
		r.mu.RUnlock()
		return nil, err
	}
	if value.State == StateArchived {
		r.mu.RUnlock()
		return nil, ErrArchived
	}
	return r.mu.RUnlock, nil
}

// AcquireWritable holds a process-local lifecycle lease until release. State
// transitions take the exclusive lock, so a successful read-only/archive
// transition is a barrier after which no earlier write can still complete.
func (r *Registry) AcquireWritable(ctx context.Context, id string) (func(), error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	r.mu.RLock()
	value, err := r.get(ctx, id)
	if err != nil {
		r.mu.RUnlock()
		return nil, err
	}
	switch value.State {
	case StateActive:
		return r.mu.RUnlock, nil
	case StateReadOnly:
		r.mu.RUnlock()
		return nil, ErrReadOnly
	case StateArchived:
		r.mu.RUnlock()
		return nil, ErrArchived
	default:
		r.mu.RUnlock()
		return nil, ErrInvalidState
	}
}

func (r *Registry) put(ctx context.Context, value ExecutionScope) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return r.store.Put(ctx, key(value.ID), raw)
}

func key(id string) []byte {
	value := make([]byte, 0, len(scopePrefix)+len(id))
	value = append(value, scopePrefix...)
	return append(value, id...)
}

func validateID(id string) error {
	if id == "" || len(id) > 128 {
		return ErrInvalidID
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return ErrInvalidID
		}
	}
	return nil
}

func validState(state State) bool {
	return state == StateActive || state == StateReadOnly || state == StateArchived
}
