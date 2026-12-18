package runtime

import (
	"context"
	"sync/atomic"
	"time"

	clientbackup "github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/transport"
)

// PlanRefWatch coalesces remote change hints. Only the scheduler reads the
// workspace or runs a sync. Losing the stream leaves ordinary polling intact.
type PlanRefWatch struct {
	gateway   clientconfig.GatewayConfig
	statePath string
	cancel    context.CancelFunc
	hint      atomic.Pointer[refHint]
}

type refHint struct {
	remote   *transport.Client
	revision uint64
}

func WatchPlanRefs(parent context.Context, cfg *clientconfig.Config, plan clientbackup.Plan) *PlanRefWatch {
	ctx, cancel := context.WithCancel(parent)
	w := &PlanRefWatch{gateway: cfg.Gateway, statePath: cfg.Workspace.StatePath, cancel: cancel}
	go w.run(ctx, plan)
	return w
}

func (w *PlanRefWatch) Matches(cfg *clientconfig.Config) bool {
	return w != nil && w.gateway == cfg.Gateway && w.statePath == cfg.Workspace.StatePath
}

func (w *PlanRefWatch) Close() {
	if w != nil {
		w.cancel()
	}
}

// Take returns at most one wakeup per scheduler tick. An event for our own
// push may already be covered by its receipt when the scheduler wakes up.
func (w *PlanRefWatch) Take() bool {
	if w == nil {
		return false
	}
	hint := w.hint.Swap(nil)
	if hint == nil {
		return false
	}
	remote := hint.remote
	service, err := bucketsync.OpenRemoteBranch(w.statePath, remote, remote.SelectedBucket(), remote.SelectedBucketBranch())
	if err != nil {
		return true
	}
	state, err := service.Status()
	return err != nil || state.Refs == nil || state.Refs.Revision < hint.revision || state.Remote != state.Base
}

func (w *PlanRefWatch) run(ctx context.Context, plan clientbackup.Plan) {
	delay := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		// Reopen on every connection so login changes take effect without
		// restarting the daemon. Events carry no authority to read content.
		opts, err := RequiredGatewayOptions(&clientconfig.Config{Gateway: w.gateway}, plan.BucketID, plan.Branch)
		if err == nil {
			if remote, err := transport.New(opts); err == nil {
				_ = remote.StreamRefRevisions(ctx, func(revision uint64) {
					w.hint.Store(&refHint{remote: remote, revision: revision})
				})
			}
		}
		if time.Since(start) >= 30*time.Second {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, 30*time.Second)
		}
	}
}
