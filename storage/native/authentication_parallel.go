package embedded

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/node/prover"
	backend "github.com/dewebprotocol/malt-client/storage"
	"golang.org/x/sync/errgroup"
)

// Selected Roots and queries are independent proof inputs. Bound the number of
// in-flight proofs while leaving each commitment backend's MSM policy intact.
func runAuthenticationProofs(ctx context.Context, jobs []func(context.Context) error, executor prover.Executor) error {
	if len(jobs) == 0 {
		return ctx.Err()
	}
	defer recordAuthenticationPhase(ctx, observability.PhaseAuthenticationProof, time.Now(), uint64(len(jobs)))
	group, proofCtx := errgroup.WithContext(ctx)
	group.SetLimit(min(len(jobs), runtime.GOMAXPROCS(0)))
	for _, job := range jobs {
		group.Go(func() error {
			if err := proofCtx.Err(); err != nil {
				return err
			}
			if executor == nil {
				return job(proofCtx)
			}
			err := executor.Run(proofCtx, job)
			if errors.Is(err, prover.ErrFull) || errors.Is(err, prover.ErrQueueTimeout) || errors.Is(err, prover.ErrClosed) {
				return &backend.ServiceError{Code: backend.ErrorUnavailable, Message: err.Error()}
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

// Gateway observers receive synchronous samples and need not support concurrent
// callbacks within one request. Parallel proof workers share this adapter.
func serializeAuthenticationObservations(ctx context.Context) context.Context {
	if !observability.Enabled(ctx) {
		return ctx
	}
	return observability.WithObserver(ctx, &authenticationObserver{parent: ctx})
}

type authenticationObserver struct {
	mu     sync.Mutex
	parent context.Context
}

func (o *authenticationObserver) ObservePhase(sample observability.Sample) {
	o.mu.Lock()
	defer o.mu.Unlock()
	observability.Record(o.parent, sample)
}
