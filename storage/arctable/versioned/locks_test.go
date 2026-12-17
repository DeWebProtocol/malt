package versioned

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestKeyedLockSetUsesExactKeysAndCleansCanceledWaiters(t *testing.T) {
	locks := newKeyedLockSet()
	key := materializationLockKey{namespace: "bucket-a", root: "root"}
	release, err := locks.acquire(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}

	// A different namespace/root is independent rather than sharing a hash
	// stripe with the held key.
	otherRelease, err := locks.acquire(t.Context(), materializationLockKey{namespace: "bucket-b", root: "root"})
	if err != nil {
		t.Fatal(err)
	}
	otherRelease()

	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := locks.acquire(waitCtx, key); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked acquire error = %v", err)
	}
	release()
	if size := locks.size(); size != 0 {
		t.Fatalf("keyed lock entries after release = %d", size)
	}
}
