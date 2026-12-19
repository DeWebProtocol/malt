// Package history publishes signed commits for a single owner and Bucket.
// Callers authenticate the owner and bind a storage scope before using Store.
// Observing a ref never changes a client's accepted Root.
package history

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/storage/kv"
	cid "github.com/ipfs/go-cid"
)

var (
	ErrInvalid  = errors.New("invalid history request")
	ErrConflict = errors.New("history conflict")
	ErrNotFound = errors.New("history record not found")
)

// Roots validates the reachable graph before publication and installs a
// replaceable, revision-ordered view only after the durable ref changes.
type Roots interface {
	HasBlob(context.Context, cid.Cid) (bool, error)
	PreparePublication(context.Context, cid.Cid) error
	MaterializeHead(context.Context, string, uint64, cid.Cid) error
}

const (
	namespace      = "node/history/"
	identityKey    = namespace + "identity"
	refRevisionKey = namespace + "ref-revision"
	refPrefix      = namespace + "refs/"
	commitPrefix   = namespace + "commits/"
	pushPrefix     = namespace + "pushes/"
)

type identity struct {
	Bucket string
	Owner  string
	Layout string
	// Require an explicit stored policy, including for ordinary UnixFS.
	// A missing value must never turn an encrypted store into a plain one.
	Encryption *string
	MergeKey   string
}

// Store serializes publication for one locally owned KV namespace. Its owner
// must open only one Store per namespace and owns the KV and Roots lifetime.
type Store struct {
	changed chan struct{}
	mu      sync.RWMutex
	kv      kvstore.KVStore
	roots   Roots
	id      identity
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$`)

// Open binds a fresh namespace to one Bucket, owner and content format or verifies
// the previous binding. Recover any interrupted post-publication installs.
func Open(ctx context.Context, kv kvstore.KVStore, roots Roots, bucketID, owner, layout, encryption string) (*Store, error) {
	if kv == nil || roots == nil || !identifier.MatchString(bucketID) || !identifier.MatchString(owner) ||
		(layout != "flat-v1" && layout != "rooted-v1") ||
		(encryption != "" && (encryption != "e2ee" || layout != "flat-v1")) {
		return nil, ErrInvalid
	}
	s := &Store{kv: kv, roots: roots, changed: make(chan struct{})}
	err := s.read(ctx, identityKey, &s.id)
	if errors.Is(err, ErrNotFound) {
		// Never initialize another identity on top of orphaned history.
		it := kv.NewIterator(ctx, []byte(namespace), kvstore.PrefixEnd([]byte(namespace)))
		nonempty, scanErr := it.Next(), it.Err()
		it.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		if nonempty {
			return nil, errors.New("missing identity for existing history")
		}
		// The signing-info contract requires a pinned merge public key.
		// This node only preserves conflicts. Keep no merge signing secret.
		public, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, err
		}
		s.id = identity{Bucket: bucketID, Owner: owner, Layout: layout, Encryption: &encryption, MergeKey: base64.RawURLEncoding.EncodeToString(public)}
		batch := kv.Batch()
		defer batch.Cancel()
		if err := put(batch, identityKey, s.id); err != nil {
			return nil, err
		}
		if err := put(batch, refPrefix+"main", s.newRef("main", "main")); err != nil {
			return nil, err
		}
		if err := put(batch, refRevisionKey, uint64(1)); err != nil {
			return nil, err
		}
		if err := batch.Commit(ctx); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if s.id.Bucket != bucketID || s.id.Owner != owner || s.id.Layout != layout || s.id.Encryption == nil || *s.id.Encryption != encryption {
		return nil, fmt.Errorf("%w: stored Bucket, owner, layout or encryption differs or is missing", ErrConflict)
	}
	if key, err := base64.RawURLEncoding.DecodeString(s.id.MergeKey); err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("invalid history merge key")
	}
	refs, err := s.Branches(ctx)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if err := s.install(ctx, ref); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) SigningInfo() nodeapi.SigningInfo {
	return nodeapi.SigningInfo{Author: s.id.Owner, MergeKey: s.id.MergeKey, Method: "api_key"}
}

func put(batch kvstore.Batch, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return batch.Put([]byte(key), data)
}

func (s *Store) read(ctx context.Context, key string, dest any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := s.kv.Get(ctx, []byte(key))
	if errors.Is(err, kvstore.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dest)
}

func (s *Store) GetCommit(ctx context.Context, id string) (nodeapi.Commit, error) {
	var commit nodeapi.Commit
	if !identifier.MatchString(id) {
		return commit, ErrInvalid
	}
	if err := s.read(ctx, commitPrefix+id, &commit); err != nil {
		return nodeapi.Commit{}, err
	}
	if commit.DatasetID != s.id.Bucket || commit.ID != id || commit.Author != s.id.Owner ||
		commit.Signer != "client" || nodeapi.VerifyCommit(commit) != nil {
		return nodeapi.Commit{}, errors.New("invalid stored commit")
	}
	return commit, nil
}

func (s *Store) newRef(name, kind string) nodeapi.ObservedHead {
	now := time.Now().UTC()
	return nodeapi.ObservedHead{
		DatasetID: s.id.Bucket, Name: name, Kind: kind, State: "open",
		CreatedBy: s.id.Owner, CreatedAt: now, UpdatedAt: now,
	}
}

func (s *Store) checkRef(ctx context.Context, name string, ref nodeapi.ObservedHead) error {
	if ref.Name != name || ref.DatasetID != s.id.Bucket || ref.State != "open" || ref.CreatedBy != s.id.Owner {
		return errors.New("invalid stored ref identity")
	}
	if ref.Kind == "conflict" {
		if name != s.conflictName(ref.CommitID) || ref.Revision != 1 {
			return errors.New("invalid stored conflict")
		}
	} else if err := nodeapi.ValidateObservedHead(s.id.Bucket, name, ref); err != nil {
		return err
	}
	if ref.CommitID == "" && ref.Kind != "conflict" {
		return nil
	}
	commit, err := s.GetCommit(ctx, ref.CommitID)
	if err != nil {
		return fmt.Errorf("read ref target: %w", err)
	}
	if ref.Root != commit.Root {
		return errors.New("stored ref and commit roots differ")
	}
	return nil
}

func (s *Store) getRef(ctx context.Context, name string) (nodeapi.ObservedHead, error) {
	var result nodeapi.ObservedHead
	if err := s.read(ctx, refPrefix+name, &result); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if err := s.checkRef(ctx, name, result); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	return result, nil
}

// Head accepts selectors for main and named branches. Conflict refs can be
// inspected via Branches and named explicitly with CreateBranch.
func (s *Store) Head(ctx context.Context, branch string) (nodeapi.ObservedHead, error) {
	name, err := bucketbranch.RefName(branch)
	if err != nil {
		return nodeapi.ObservedHead{}, ErrInvalid
	}
	return s.getRef(ctx, name)
}

func (s *Store) refRevision(ctx context.Context) (uint64, error) {
	var revision uint64
	if err := s.read(ctx, refRevisionKey, &revision); errors.Is(err, ErrNotFound) {
		// An existing namespace without a counter starts at its first snapshot.
		return 1, nil
	} else if err != nil {
		return 0, err
	}
	if revision == 0 {
		return 0, errors.New("invalid stored ref revision")
	}
	return revision, nil
}

// stageRef runs under the publication lock. A conflict or named branch
// changes the Bucket snapshot even when main's own revision is unchanged.
func (s *Store) stageRef(ctx context.Context, batch kvstore.Batch, ref nodeapi.ObservedHead) error {
	revision, err := s.refRevision(ctx)
	if err != nil {
		return err
	}
	if revision == math.MaxUint64 {
		return ErrConflict
	}
	if err := put(batch, refPrefix+ref.Name, ref); err != nil {
		return err
	}
	return put(batch, refRevisionKey, revision+1)
}

// FetchRefs observes one consistent Bucket-wide snapshot. A matching nonzero
// cursor needs only a point read, without enumerating refs or verifying commits.
func (s *Store) FetchRefs(ctx context.Context, since uint64) (*nodeapi.RefSnapshot, error) {
	return s.fetchRefs(ctx, since, 0)
}

// PushRefs stops enumerating once the optional response budget is exceeded.
// The caller must also check the size of the serialized snapshot envelope.
func (s *Store) PushRefs(ctx context.Context, maxBytes int) (*nodeapi.RefSnapshot, error) {
	return s.fetchRefs(ctx, 0, maxBytes)
}

func (s *Store) fetchRefs(ctx context.Context, since uint64, maxBytes int) (*nodeapi.RefSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	revision, err := s.refRevision(ctx)
	if err != nil {
		return nil, err
	}
	if since == revision {
		return &nodeapi.RefSnapshot{Revision: revision, Unchanged: true}, nil
	}
	refs, err := s.branches(ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	return &nodeapi.RefSnapshot{Revision: revision, DefaultBranch: "main", Branches: refs}, nil
}

// WatchHead takes the subscription and both revisions under the publication
// lock. All observers share one channel until the next durable ref change.
func (s *Store) WatchHead(ctx context.Context, branch string) (nodeapi.ObservedHead, uint64, <-chan struct{}, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	head, err := s.Head(ctx, branch)
	if err != nil {
		return nodeapi.ObservedHead{}, 0, nil, err
	}
	revision, err := s.refRevision(ctx)
	return head, revision, s.changed, err
}

func (s *Store) notifyChange() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *Store) Branches(ctx context.Context) ([]nodeapi.ObservedHead, error) {
	return s.branches(ctx, 0)
}

func (s *Store) branches(ctx context.Context, maxBytes int) ([]nodeapi.ObservedHead, error) {
	start := []byte(refPrefix)
	it := s.kv.NewIterator(ctx, start, kvstore.PrefixEnd(start))
	defer it.Close()
	var refs []nodeapi.ObservedHead
	var main bool
	size := 0
	for it.Next() {
		name, ok := strings.CutPrefix(string(it.Key()), refPrefix)
		if !ok {
			return nil, kvstore.ErrIteratorOutOfRange
		}
		var ref nodeapi.ObservedHead
		data := it.Value()
		size += len(data)
		if maxBytes > 0 && size > maxBytes {
			return nil, fmt.Errorf("Bucket ref snapshot exceeds %d bytes", maxBytes)
		}
		if err := json.Unmarshal(data, &ref); err != nil {
			return nil, err
		}
		if err := s.checkRef(ctx, name, ref); err != nil {
			return nil, err
		}
		main = main || name == "main"
		refs = append(refs, ref)
	}
	if err := it.Err(); err != nil {
		return nil, err
	}
	if !main {
		return nil, errors.New("history is missing main")
	}
	return refs, nil
}

func (s *Store) install(ctx context.Context, ref nodeapi.ObservedHead) error {
	if ref.Root == "" {
		return nil
	}
	root, err := cid.Parse(ref.Root)
	if err != nil {
		return err
	}
	return s.roots.MaterializeHead(ctx, s.id.Bucket+"/"+ref.Name, ref.Revision, root)
}
