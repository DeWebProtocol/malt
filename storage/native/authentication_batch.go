package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

const authenticationDurableBoundary = "gateway.authentication-kv-atomic/0"

// MaterializeAuthenticationBatchWithPayloads commits complete candidates and
// their exact receipt in one durable KV batch. Neither this acknowledgement
// nor the caller's Base authorizes publication or trusted-root acceptance.
func (s *Service) MaterializeAuthenticationBatchWithPayloads(ctx context.Context, batch protocol.AuthenticationBatch, payloads backend.BlobStore) (receipt protocol.AuthenticationReceipt, err error) {
	started := time.Now()
	if s != nil {
		defer func() { s.metrics.ObserveMutation(time.Since(started), err) }()
	}
	if s == nil || s.arcTableMode != "versioned" || payloads == nil {
		return protocol.AuthenticationReceipt{}, authenticationUnavailable("authentication batches require versioned storage and scoped payloads")
	}
	digest, err := batch.Digest()
	if err != nil {
		return protocol.AuthenticationReceipt{}, authenticationMalformed(err.Error())
	}
	if err := validatePayloads(ctx, batch.Candidates, payloads); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	defer release()

	key := authenticationTransactionKey(batch.TransactionID)
	stored, err := s.arcsets.Lineage.Get(ctx, key)
	if err == nil {
		if err := kvstore.ConfirmDurable(ctx, s.arcsets.Lineage); err != nil {
			return protocol.AuthenticationReceipt{}, err
		}
		receipt, err := protocol.DecodeAuthenticationReceipt(stored)
		if err != nil {
			return protocol.AuthenticationReceipt{}, err
		}
		if err := receipt.Validate(batch); err != nil {
			return protocol.AuthenticationReceipt{}, authenticationConflict("transaction_id already acknowledges a different authentication batch")
		}
		if _, err := s.typedSnapshot(ctx, cid.MustParse(batch.Root), newMaterializationTraversalBudget(maxMaterializationTraversalWork)); err != nil {
			return protocol.AuthenticationReceipt{}, err
		}
		if err := reserveBatchRecords(ctx, s.arcsets.Lineage, batch, key, stored); err != nil {
			return protocol.AuthenticationReceipt{}, err
		}
		return receipt, nil
	}
	if !errors.Is(err, kvstore.ErrNotFound) {
		return protocol.AuthenticationReceipt{}, err
	}
	if err := s.validateAuthenticationBatchDependencies(ctx, batch, newMaterializationTraversalBudget(maxMaterializationTraversalWork)); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	staged, stage, err := s.stagedMaterializer()
	if err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	// Each candidate is verified once against its exact Root in the private
	// overlay. No candidate or receipt becomes visible before the atomic commit.
	for _, candidate := range batch.Candidates {
		root, err := staged.materializeAuthentication(ctx, candidate)
		if err != nil {
			return protocol.AuthenticationReceipt{}, err
		}
		if root != candidate.Root {
			return protocol.AuthenticationReceipt{}, fmt.Errorf("materializer changed candidate Root")
		}
	}
	receipt = protocol.AuthenticationReceipt{Profile: protocol.AuthenticationReceiptProfile,
		TransactionID: batch.TransactionID, Base: batch.Base, Root: batch.Root,
		Digest: digest, DurableBoundary: authenticationDurableBoundary}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	if err := stage.Put(ctx, key, raw); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	if err := reserveBatchRecords(ctx, stage, batch, key, raw); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	if err := stage.Commit(ctx); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	for _, candidate := range batch.Candidates {
		s.retainInstalledAuthentication(candidate)
	}
	return receipt, nil
}

// The caller holds the writer lock. Both single writes and batches can
// measure the exact encoded records after validation and before visibility.
func (s *Service) stagedMaterializer() (*Service, *materializationStagingKV, error) {
	if s.arcTableMode != "versioned" {
		return nil, nil, authenticationUnavailable("managed lineage accounting requires versioned storage")
	}
	stage := newMaterializationStagingKV(s.arcsets.Lineage)
	stagedStorage := s.arcsets
	stagedStorage.Lineage = stage
	table, err := stagedStorage.table(s.scope, s.kv)
	if err != nil {
		return nil, nil, err
	}
	staged := &Service{scope: s.scope, table: observed.New(table, s.metrics), engine: s.engine, kv: s.kv, arcsets: stagedStorage,
		arcTableMode: s.arcTableMode, authenticationStorage: s.authenticationStorage}
	return staged, stage, nil
}

func (s *materializationStagingKV) commitRoot(ctx context.Context, root string) error {
	key := cid.MustParse(root).Bytes()
	raw, err := s.Get(ctx, key)
	if err != nil {
		return err
	}
	if err := backend.RecordReservationFrom(ctx)(ctx, map[string]uint64{string(key): uint64(len(key) + len(raw))}); err != nil {
		return err
	}
	return s.Commit(ctx)
}

func reserveBatchRecords(ctx context.Context, store kvstore.KVStore, batch protocol.AuthenticationBatch, key, receipt []byte) error {
	reserve := backend.RecordReservationFrom(ctx)
	if reserve == nil {
		return nil
	}
	records := map[string]uint64{string(key): uint64(len(key) + len(receipt))}
	for _, candidate := range batch.Candidates {
		key := cid.MustParse(candidate.Root).Bytes()
		raw, err := store.Get(ctx, key)
		if err != nil {
			return err
		}
		records[string(key)] = uint64(len(key) + len(raw))
	}
	return reserve(ctx, records)
}

const receiptPrefix = "\x00receipt/"

func authenticationTransactionKey(transaction string) []byte {
	return []byte(receiptPrefix + transaction)
}

func (s *Service) validateAuthenticationBatchDependencies(ctx context.Context, batch protocol.AuthenticationBatch, budget *materializationTraversalBudget) error {
	produced := make(map[string]bool, len(batch.Candidates))
	for _, candidate := range batch.Candidates {
		produced[candidate.Root] = true
	}
	checked := map[string]bool{}
	check := func(target cid.Cid) error {
		if checked[target.KeyString()] || produced[target.String()] {
			return nil
		}
		checked[target.KeyString()] = true
		if maltcid.IsMaltCid(target) {
			if err := budget.Spend(1); err != nil {
				return err
			}
			snapshot, err := s.typedSnapshot(ctx, target, budget)
			if err != nil {
				return err
			}
			state, err := decodeTypedState(target, snapshot)
			if err != nil {
				return err
			}
			nodes, err := s.authenticationNodes(ctx, target, budget)
			if err != nil {
				return err
			}
			return s.engine.ValidateState(kvstore.WithReadWorkBudget(ctx, budget.authenticationReads()), target, state, nodes)
		}
		return nil
	}
	if err := check(cid.MustParse(batch.Base)); err != nil {
		return err
	}
	for _, candidate := range batch.Candidates {
		if candidate.Previous != "" {
			if err := check(cid.MustParse(candidate.Previous)); err != nil {
				return err
			}
		}
		for _, target := range typedTargets(candidate.State) {
			if err := check(target); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateCandidateDependencies requires availability of both literal and
// authenticated child targets before installing a single owner-local update.
func ValidateCandidateDependencies(ctx context.Context, c protocol.AuthenticationCandidate, blobs backend.BlobStore, roots interface {
	ValidateMaterializedRoots(context.Context, []cid.Cid) error
}) error {
	if err := validatePayloads(ctx, []protocol.AuthenticationCandidate{c}, blobs); err != nil {
		return err
	}
	var children []cid.Cid
	for _, key := range typedTargets(c.State) {
		if maltcid.IsMaltCid(key) {
			children = append(children, key)
		}
	}
	if len(children) == 0 {
		return nil
	}
	return roots.ValidateMaterializedRoots(ctx, children)
}

// validatePayloads checks availability of all literal targets, including metadata.
// CAS may acquire its own scope lease. Check literal availability before
// acquiring the native writer lease, matching the existing CAS lock order.
func validatePayloads(ctx context.Context, candidates []protocol.AuthenticationCandidate, payloads backend.BlobStore) error {
	seen := map[string]bool{}
	for _, candidate := range candidates {
		for _, target := range typedTargets(candidate.State) {
			if seen[target.KeyString()] || maltcid.IsMaltCid(target) {
				continue
			}
			seen[target.KeyString()] = true
			if _, inline := backend.InlineBlobPayload(target); inline {
				continue
			}
			present, err := payloads.HasBlob(ctx, target)
			if err != nil {
				return err
			}
			if !present {
				return authenticationConflict("authentication payload is missing from the scoped CAS")
			}
		}
	}
	return nil
}
