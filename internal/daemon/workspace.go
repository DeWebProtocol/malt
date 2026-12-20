package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/dewebprotocol/malt-client/localapi"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/policy"
)

// Workspace exposes operations on an existing, locally bound plan. The client
// cannot supply filesystem paths, credentials, a remote endpoint or trust policy.
type Workspace interface {
	WorkspaceStatus(context.Context) (backup.WorkspaceStatus, error)
	Policy() policy.Profile
	Fetch(context.Context) (backup.FetchResult, error)
	Commit(context.Context, string) (*backup.Result, error)
	Push(context.Context) (*backup.Result, error)
	Pull(context.Context) (*backup.Result, error)
	Checkout(context.Context, bucketsync.Head) (*backup.Result, error)
	Merge(context.Context, string, string) (*backup.Result, error)
	ResolveConflict(context.Context, string, backup.ConflictResolution, string) (*backup.Result, error)
	CreateBranch(context.Context, string, string) (nodeapi.ObservedHead, error)
	Close() error
}

func (s *Server) workspaceRoutes() {
	for _, operation := range []string{"status", "diff", "policy", "fetch", "commit", "push", "pull", "checkout", "merge", "resolve", "branch"} {
		method := http.MethodPost
		switch operation {
		case "status", "diff", "policy":
			method = http.MethodGet
		}
		s.mux.HandleFunc(method+" /v1/workspaces/{plan}/"+operation, func(w http.ResponseWriter, r *http.Request) {
			s.workspaceOperation(w, r, operation)
		})
	}
}

func (s *Server) workspaceOperation(w http.ResponseWriter, r *http.Request, operation string) {
	if s.openWorkspace == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "workspace service is not configured"})
		return
	}
	plan := r.PathValue("plan")
	if plan == "" || plan == "." || plan == ".." || strings.TrimSpace(plan) != plan || len(plan) > 128 || strings.ContainsAny(plan, "\r\n\x00") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid workspace selector"})
		return
	}
	action, err := workspaceAction(r, operation)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	service, err := s.openWorkspace(plan)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	result, err := action(service)
	err = errors.Join(err, service.Close())
	// Keep private history fields such as source paths, fingerprints and
	// index filenames out of both the success and partial-error envelopes.
	if r, ok := result.(*backup.Result); ok && r != nil {
		result = localapi.WorkspaceResult{
			PlanID: r.PlanID, Branch: r.Branch, Base: r.Base,
			LocalRoot: r.LocalRoot, LocalCommit: r.LocalCommit, CandidateRoot: r.CandidateRoot,
			Pending: r.Pending, CheckoutPending: r.CheckoutPending, Skipped: r.Skipped, Push: r.Push,
		}
	}
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, policy.ErrForbidden):
			status = http.StatusForbidden
		case errors.Is(err, backup.ErrPendingWorkspace), errors.Is(err, backup.ErrUnacceptedRoot), errors.Is(err, backup.ErrBackupConflict):
			status = http.StatusConflict
		}
		// A publication may already be durable, including on the conflict
		// path. Preserve the receipt even if checkout or cleanup failed.
		writeJSON(w, status, map[string]any{"error": err.Error(), "result": result})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Decode each command before opening a plan. In particular, an empty or
// malformed resolution can never select a destructive default.
func workspaceAction(r *http.Request, op string) (func(Workspace) (any, error), error) {
	ctx := r.Context()
	switch op {
	case "status", "diff":
		return func(s Workspace) (any, error) {
			status, err := s.WorkspaceStatus(ctx)
			if op == "diff" {
				return status.Changes, err
			}
			return status, err
		}, nil
	case "policy":
		return func(s Workspace) (any, error) { return s.Policy(), nil }, nil
	}

	var raw json.RawMessage
	if err := decodeJSON(r, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil, fmt.Errorf("workspace operation requires a JSON object")
	}
	switch op {
	case "fetch", "push", "pull":
		if err := strictjson.Decode(raw, &struct{}{}); err != nil {
			return nil, err
		}
		return func(s Workspace) (any, error) {
			switch op {
			case "fetch":
				return s.Fetch(ctx)
			case "pull":
				return s.Pull(ctx)
			default:
				return s.Push(ctx)
			}
		}, nil
	case "commit":
		var body struct {
			Message string `json:"message"`
		}
		if err := strictjson.Decode(raw, &body); err != nil {
			return nil, err
		}
		return func(s Workspace) (any, error) { return s.Commit(ctx, body.Message) }, nil
	case "merge":
		var body struct {
			Expected string `json:"expected_conflict"`
			Message  string `json:"message"`
		}
		if err := strictjson.Decode(raw, &body); err != nil {
			return nil, err
		}
		if strings.TrimSpace(body.Expected) == "" {
			return nil, fmt.Errorf("merge requires the expected conflict version")
		}
		return func(s Workspace) (any, error) { return s.Merge(ctx, body.Expected, body.Message) }, nil
	case "checkout":
		var head bucketsync.Head
		if err := strictjson.Decode(raw, &head); err != nil {
			return nil, err
		}
		if head.Revision == 0 || head.Root == "" || head.CommitID == "" {
			return nil, fmt.Errorf("checkout requires the complete expected Head")
		}
		return func(s Workspace) (any, error) { return s.Checkout(ctx, head) }, nil
	case "resolve":
		var body struct {
			Expected   string                    `json:"expected_conflict"`
			Resolution backup.ConflictResolution `json:"resolution"`
			Message    string                    `json:"message"`
		}
		if err := strictjson.Decode(raw, &body); err != nil {
			return nil, err
		}
		if strings.TrimSpace(body.Expected) == "" {
			return nil, fmt.Errorf("resolve requires the expected conflict version")
		}
		switch body.Resolution {
		case backup.ConflictManual, backup.ConflictKeepLocal, backup.ConflictKeepRemote:
		default:
			return nil, fmt.Errorf("choose manual, keep-local or keep-remote")
		}
		return func(s Workspace) (any, error) {
			return s.ResolveConflict(ctx, body.Expected, body.Resolution, body.Message)
		}, nil
	case "branch":
		var body struct {
			Name       string `json:"name"`
			FromCommit string `json:"from_commit"`
		}
		if err := strictjson.Decode(raw, &body); err != nil {
			return nil, err
		}
		name, err := bucketbranch.NormalizeExplicit(body.Name)
		if err != nil || body.FromCommit == "" || strings.TrimSpace(body.FromCommit) != body.FromCommit {
			return nil, fmt.Errorf("branch requires an explicit branch name and a commit ID")
		}
		return func(s Workspace) (any, error) { return s.CreateBranch(ctx, name, body.FromCommit) }, nil
	}
	return nil, fmt.Errorf("unknown workspace operation")
}
