package unixfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/dewebprotocol/malt-client/nodeapi"
	unixfsmodel "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	authbuiltin "github.com/dewebprotocol/malt-core/sdk/authentication/builtin"
	cid "github.com/ipfs/go-cid"
)

var (
	ErrNotFound     = errors.New("unixfs path not found")
	ErrNotDirectory = errors.New("unixfs path is not a directory")
	ErrNotFile      = errors.New("unixfs path is not a file")
)

// Remote supplies untrusted typed authentication results. Callers verify them
// against their independently selected Root and request before reading bytes.
type Remote interface {
	Authenticate(context.Context, protocol.AuthenticationRequest) (*protocol.AuthenticationResult, error)
}

// BlockStore is the immutable payload capability needed by the writer. Get and
// Put implementations must bind bytes to their returned/requested CID.
type BlockStore interface {
	BlockGetter
	StagedBlockStore
}

// Resolution records the locally verified typed path derivation, including
// the caller-selected Root, query, evidence, and resulting Target.
type Resolution struct {
	Authentication *protocol.AuthenticationVerification `json:"authentication,omitempty"`
	Target         cid.Cid                              `json:"target"`
}

// Stat is the verified UnixFS projection of one path.
type Stat struct {
	AuthenticationMetadata *protocol.AuthenticationVerification `json:"authentication_metadata,omitempty"`
	Kind                   string                               `json:"kind"`
	NodeRoot               cid.Cid                              `json:"node_root"`
	Payload                cid.Cid                              `json:"payload"`
	StorageKind            string                               `json:"storage_kind"`
	PayloadKind            string                               `json:"payload_kind"`
	Size                   uint64                               `json:"size,omitempty"`
	ChunkSize              uint64                               `json:"chunk_size,omitempty"`
	Entries                []unixfsmodel.DirectoryEntry         `json:"entries,omitempty"`
	Resolution             Resolution                           `json:"resolution"`
	PayloadBinding         *Resolution                          `json:"payload_binding,omitempty"`
	rawBody                []byte
	rawBodyLoaded          bool
	chunkMetadataBody      []byte
}

// ReadResult contains only bytes that have been bound to locally verified
// MALT evidence and authenticated payload CIDs.
type ReadResult struct {
	Authentication *protocol.AuthenticationVerification `json:"authentication,omitempty"`
	Body           []byte                               `json:"-"`
	Target         cid.Cid                              `json:"target"`
	Offset         uint64                               `json:"offset"`
	End            uint64                               `json:"end"`
	TotalSize      uint64                               `json:"total_size"`
	ChunkSize      uint64                               `json:"chunk_size,omitempty"`
	Resolution     *Resolution                          `json:"resolution,omitempty"`
}

// RemoveResult identifies an independently checked candidate root. Accepted
// is always false; root acceptance remains an explicit local policy action.
type RemoveResult struct {
	BaseRoot         cid.Cid `json:"base_root"`
	CandidateRoot    cid.Cid `json:"candidate_root"`
	Accepted         bool    `json:"accepted"`
	ImmutableObjects int     `json:"immutable_objects"`
	MALTObjects      int     `json:"malt_objects"`
	ArcCount         int     `json:"arc_count"`
}

// WriteResult identifies an independently checked UnixFS candidate root.
// Receiving this value never promotes CandidateRoot into local trusted-root
// policy; callers must explicitly publish or accept it.
type WriteResult struct {
	BaseRoot         cid.Cid `json:"base_root"`
	CandidateRoot    cid.Cid `json:"candidate_root"`
	Path             string  `json:"path,omitempty"`
	Kind             string  `json:"kind"`
	Size             uint64  `json:"size,omitempty"`
	Accepted         bool    `json:"accepted"`
	ImmutableObjects int     `json:"immutable_objects"`
	MALTObjects      int     `json:"malt_objects"`
	ArcCount         int     `json:"arc_count"`
}

// Reader is the transport-neutral, locally verified UnixFS read facade.
type Reader interface {
	Resolve(context.Context, cid.Cid, string) (*Resolution, error)
	Stat(context.Context, cid.Cid, string) (*Stat, error)
	ReadFile(context.Context, cid.Cid, string) (*ReadResult, error)
	ReadFileRange(context.Context, cid.Cid, string, uint64, uint64) (*ReadResult, error)
	ReadPositionalPayloadRange(context.Context, cid.Cid, uint64, uint64) (*ReadResult, error)
}

// LookupReader extends Reader with payload-lazy path projection. Lookup
// verifies the UnixFS path and resolves payload identity without fetching file
// payload bytes or List metadata.
type LookupReader interface {
	Reader
	Lookup(context.Context, cid.Cid, string) (*Stat, error)
}

// Writer extends Reader with immutable candidate-root materialization.
type Writer interface {
	Reader
	EmptyDirectory(context.Context) (*WriteResult, error)
	AddDirectory(context.Context, cid.Cid, string) (*WriteResult, error)
	AddFile(context.Context, cid.Cid, string, []byte) (*WriteResult, error)
	AddFileStream(context.Context, cid.Cid, string, io.Reader) (*WriteResult, error)
	AddFileSized(context.Context, cid.Cid, string, io.Reader, int64) (*WriteResult, error)
	RemovePath(context.Context, cid.Cid, string) (*RemoveResult, error)
}

type ReaderOptions struct {
	Layout   LayoutKind
	Remote   Remote
	Blocks   BlockGetter
	Verifier *engine.Engine
}

type WriterOptions struct {
	// InlineRaw opts in only for unencrypted Maps whose readers can see the
	// whole relation and whose service supports bounded raw identity files.
	InlineRaw bool
	Remote    Remote
	Blocks    BlockStore
	Verifier  *engine.Engine
	Roots     StagedRootWriter
	Payloads  PositionalPayloadWriter
	Layout    Layout
	ChunkSize int
	TempDir   string
}

type verifiedReader struct {
	layoutKind             LayoutKind
	authentication         nodeapi.Authentication
	authenticationVerifier *engine.Engine
	blocks                 BlockGetter
	stagedResolutions      map[stagedProjectionCacheKey]*Resolution
	stagedManifests        map[stagedProjectionCacheKey]stagedManifestProjection
}

type stagedProjectionCacheKey struct {
	payload bool
	root    string
	path    string
}

type stagedManifestProjection struct {
	manifest *unixfsmodel.DirectoryManifest
	payload  cid.Cid
	binding  *Resolution
}

type verifiedWriter struct {
	inlineRaw bool
	*verifiedReader
	store        BlockStore
	roots        StagedRootWriter
	lists        PositionalPayloadWriter
	layout       Layout
	chunkSize    int
	tempDir      string
	preparing    bool
	preparedTree *StagedNode
}

// NewReader verifies typed authentication results locally and binds every
// fetched payload to its authenticated CID.
func NewReader(opts ReaderOptions) (Reader, error) {
	if opts.Remote == nil {
		return nil, fmt.Errorf("unixfs remote is nil")
	}
	if opts.Blocks == nil {
		return nil, fmt.Errorf("unixfs block getter is nil")
	}
	if opts.Layout == "" {
		opts.Layout = LayoutFlatV1
	}
	layout, err := ParseLayoutKind(string(opts.Layout))
	if err != nil {
		return nil, err
	}
	verifier := opts.Verifier
	if verifier == nil {
		var err error
		verifier, err = authbuiltin.NewVerifier()
		if err != nil {
			return nil, fmt.Errorf("initialize local authentication verifier: %w", err)
		}
	}
	return &verifiedReader{layoutKind: layout, authentication: opts.Remote, authenticationVerifier: verifier, blocks: opts.Blocks}, nil
}

// NewStagedPathStatter constructs the lightweight verified projection used to
// rebuild an existing staged tree. It verifies Resolve results and the parent
// manifests needed to classify each path, but it deliberately does not fetch
// file payload bytes or List metadata.
func NewStagedPathStatter(opts ReaderOptions) (StagedPathStatter, error) {
	reader, err := NewReader(opts)
	if err != nil {
		return nil, err
	}
	return reader.(*verifiedReader), nil
}

func (r *verifiedReader) newStagedPathSession(blocks BlockGetter) StagedPathStatter {
	return &verifiedReader{
		layoutKind: r.layoutKind, authentication: r.authentication, authenticationVerifier: r.authenticationVerifier,
		blocks:            blocks,
		stagedResolutions: make(map[stagedProjectionCacheKey]*Resolution),
		stagedManifests:   make(map[stagedProjectionCacheKey]stagedManifestProjection),
	}
}

func stagedProjectionKey(root cid.Cid, segments []string) stagedProjectionCacheKey {
	return stagedProjectionCacheKey{
		root: root.KeyString(),
		path: strings.Join(segments, "\x00"),
	}
}

// NewWriter constructs a verified reader plus the narrowly scoped immutable
// block/root capabilities required to materialize write candidates.
func NewWriter(opts WriterOptions) (Writer, error) {
	layout := opts.Layout
	if layout == nil {
		layout = flatLayout{}
	}
	kind := layout.Kind()
	if _, err := NewLayout(kind); err != nil {
		return nil, err
	}
	if opts.Roots == nil || opts.Payloads == nil {
		remote, ok := opts.Remote.(nodeapi.AuthenticationWriter)
		if !ok {
			return nil, fmt.Errorf("typed authentication writer capability is required")
		}
		adapter, err := NewAuthenticationAdapter(kind, remote, nil, maltcid.KZG4096)
		if err != nil {
			return nil, err
		}
		if opts.Roots == nil {
			opts.Roots = adapter
		}
		if opts.Payloads == nil {
			opts.Payloads = adapter
		}
	}
	reader, err := NewReader(ReaderOptions{Remote: opts.Remote, Blocks: opts.Blocks, Verifier: opts.Verifier, Layout: kind})
	if err != nil {
		return nil, err
	}
	if opts.Blocks == nil {
		return nil, fmt.Errorf("unixfs block store is nil")
	}
	if opts.Roots == nil {
		return nil, fmt.Errorf("unixfs root creator is nil")
	}
	lists := opts.Payloads
	if lists == nil {
		lists, _ = opts.Roots.(PositionalPayloadWriter)
	}
	if lists == nil {
		return nil, fmt.Errorf("unixfs fixed-list payload writer is nil")
	}
	chunkSize := opts.ChunkSize
	if chunkSize == 0 {
		chunkSize = unixfsmodel.DefaultChunkSize
	}
	if chunkSize < 0 {
		return nil, fmt.Errorf("unixfs chunk size must be positive")
	}
	return &verifiedWriter{
		verifiedReader: reader.(*verifiedReader), store: opts.Blocks, inlineRaw: opts.InlineRaw,
		roots: opts.Roots, lists: lists, layout: layout, chunkSize: chunkSize, tempDir: opts.TempDir,
	}, nil
}

func (r *verifiedReader) Resolve(ctx context.Context, trustedRoot cid.Cid, rawPath string) (*Resolution, error) {
	segments, err := r.parseReadPath(rawPath)
	if err != nil {
		return nil, err
	}
	resolution, _, err := r.resolveUnixFSPath(ctx, trustedRoot, segments)
	return resolution, err
}

// resolveUnixFSPath verifies both the Core arc path and the UnixFS projection
// declared by each parent manifest. Core permits traversal through any
// explicit arc; UnixFS permits path traversal only through entries declared as
// directories.
func (r *verifiedReader) resolveUnixFSPath(
	ctx context.Context,
	trustedRoot cid.Cid,
	segments []string,
) (*Resolution, unixfsmodel.DirectoryEntryType, error) {
	if len(segments) == 0 {
		resolution, err := r.resolveSegments(ctx, trustedRoot, nil)
		return resolution, unixfsmodel.DirectoryEntryTypeDir, err
	}

	var terminal *Resolution
	var entryType unixfsmodel.DirectoryEntryType
	for index, segment := range segments {
		parentSegments := segments[:index]
		manifest, _, _, err := r.readDirectoryManifest(ctx, trustedRoot, parentSegments)
		if err != nil {
			return nil, "", err
		}
		entry, ok := directoryManifestEntry(manifest, segment)
		if !ok {
			return nil, "", fmt.Errorf("%w: %s", ErrNotFound, path.Join(segments[:index+1]...))
		}
		terminal, err = r.resolveSegments(ctx, trustedRoot, segments[:index+1])
		if err != nil {
			return nil, "", err
		}
		entryType = entry.Type
		if index < len(segments)-1 && entryType != unixfsmodel.DirectoryEntryTypeDir {
			return nil, "", fmt.Errorf("%w: %s", ErrNotDirectory, path.Join(segments[:index+1]...))
		}
	}
	return terminal, entryType, nil
}

func (r *verifiedReader) readDirectoryManifest(
	ctx context.Context,
	trustedRoot cid.Cid,
	segments []string,
) (*unixfsmodel.DirectoryManifest, cid.Cid, *Resolution, error) {
	cacheKey := stagedProjectionKey(trustedRoot, segments)
	if r.stagedManifests != nil {
		if err := ctx.Err(); err != nil {
			return nil, cid.Undef, nil, err
		}
		if cached, ok := r.stagedManifests[cacheKey]; ok {
			return cached.manifest, cached.payload, cached.binding, nil
		}
	}
	node, err := r.resolveSegments(ctx, trustedRoot, segments)
	if err != nil {
		return nil, cid.Undef, nil, err
	}
	payloadTarget := node.Target
	var payloadBinding *Resolution
	switch unixfsmodel.StorageKindFromCID(node.Target) {
	case "prefix":
		payloadBinding, err = r.resolvePayloadSegments(ctx, trustedRoot, segments)
		if err != nil {
			return nil, cid.Undef, nil, fmt.Errorf("resolve directory manifest: %w", err)
		}
		payloadTarget = payloadBinding.Target
	case "raw":
		// A parent-authenticated directory projection may point directly to
		// manifest bytes. Descendant path arcs can remain authenticated by an
		// ancestor Map, so directory projection does not require this node to
		// be a Map with an @payload arc.
	default:
		return nil, cid.Undef, nil, fmt.Errorf("%w: %s", ErrNotDirectory, path.Join(segments...))
	}
	payload, err := r.getBoundBlock(ctx, payloadTarget)
	if err != nil {
		return nil, cid.Undef, nil, fmt.Errorf("fetch directory manifest: %w", err)
	}
	decoded, err := unixfsmodel.ParseDirectoryManifest(payloadTarget, payload)
	if err != nil {
		return nil, cid.Undef, nil, fmt.Errorf("parse authenticated directory manifest: %w", err)
	}
	if r.stagedManifests != nil {
		r.stagedManifests[cacheKey] = stagedManifestProjection{
			manifest: decoded,
			payload:  payloadTarget,
			binding:  payloadBinding,
		}
	}
	return decoded, payloadTarget, payloadBinding, nil
}

func directoryManifestEntry(
	manifest *unixfsmodel.DirectoryManifest,
	name string,
) (unixfsmodel.DirectoryEntry, bool) {
	if manifest == nil {
		return unixfsmodel.DirectoryEntry{}, false
	}
	index, found := slices.BinarySearchFunc(manifest.Entries, name, func(entry unixfsmodel.DirectoryEntry, target string) int {
		switch {
		case entry.Name < target:
			return -1
		case entry.Name > target:
			return 1
		default:
			return 0
		}
	})
	if !found {
		return unixfsmodel.DirectoryEntry{}, false
	}
	return manifest.Entries[index], true
}

func (r *verifiedReader) Stat(ctx context.Context, trustedRoot cid.Cid, rawPath string) (*Stat, error) {
	stat, err := r.Lookup(ctx, trustedRoot, rawPath)
	if err != nil {
		return nil, err
	}
	if stat.Kind != StagedKindFile {
		return stat, nil
	}
	switch stat.PayloadKind {
	case "positional":
		proof, meta, err := r.readTypedMetadata(ctx, stat.Payload)
		if err != nil {
			return nil, err
		}
		geometry, body, err := r.readChunkMetadata(ctx, meta, nil)
		if err != nil {
			return nil, err
		}
		stat.Size = geometry.TotalSize
		stat.ChunkSize = geometry.ChunkSize
		stat.AuthenticationMetadata = proof
		stat.chunkMetadataBody = body
	case "raw":
		body, err := r.fileBody(ctx, stat)
		if err != nil {
			return nil, fmt.Errorf("fetch raw file payload: %w", err)
		}
		stat.Size = uint64(len(body))
		stat.rawBody = body
		stat.rawBodyLoaded = true
	default:
		return nil, fmt.Errorf("unsupported UnixFS file payload CID %s", stat.Payload)
	}
	return stat, nil
}

// Lookup verifies the path and UnixFS parent projection and resolves its
// payload identity without materializing file payload bytes or List metadata.
// Directory manifests are still fetched because they define readdir and child
// projection semantics.
func (r *verifiedReader) Lookup(ctx context.Context, trustedRoot cid.Cid, rawPath string) (*Stat, error) {
	segments, err := r.parseReadPath(rawPath)
	if err != nil {
		return nil, err
	}
	resolution, entryType, err := r.resolveUnixFSPath(ctx, trustedRoot, segments)
	if err != nil {
		return nil, err
	}
	targetKind := unixfsmodel.StorageKindFromCID(resolution.Target)
	stat := &Stat{
		NodeRoot: resolution.Target, Payload: resolution.Target,
		StorageKind: targetKind, PayloadKind: targetKind, Resolution: *resolution,
	}
	switch entryType {
	case unixfsmodel.DirectoryEntryTypeDir:
		manifest, payloadTarget, payloadBinding, err := r.readDirectoryManifest(ctx, trustedRoot, segments)
		if err != nil {
			return nil, err
		}
		stat.Kind = StagedKindDirectory
		stat.Payload = payloadTarget
		stat.PayloadKind = unixfsmodel.StorageKindFromCID(payloadTarget)
		stat.Entries = append([]unixfsmodel.DirectoryEntry(nil), manifest.Entries...)
		stat.PayloadBinding = payloadBinding
		return stat, nil
	case unixfsmodel.DirectoryEntryTypeFile:
		stat.Kind = StagedKindFile
		payloadTarget := resolution.Target
		if targetKind == "prefix" {
			payloadBinding, err := r.resolvePayloadSegments(ctx, trustedRoot, segments)
			if err != nil {
				return nil, fmt.Errorf("resolve file payload: %w", err)
			}
			stat.Payload = payloadBinding.Target
			stat.PayloadBinding = payloadBinding
			payloadTarget = payloadBinding.Target
		}
		stat.PayloadKind = unixfsmodel.StorageKindFromCID(payloadTarget)
		switch stat.PayloadKind {
		case "positional":
		case "raw":
		default:
			return nil, fmt.Errorf("unsupported UnixFS file payload CID %s", payloadTarget)
		}
		return stat, nil
	default:
		return nil, fmt.Errorf("unsupported UnixFS entry type %q", entryType)
	}
}

func (r *verifiedReader) StatStagedPath(
	ctx context.Context,
	root string,
	rawPath string,
) (StagedPathStat, error) {
	trustedRoot, err := cid.Parse(root)
	if err != nil {
		return StagedPathStat{}, err
	}
	segments, err := r.parseReadPath(rawPath)
	if err != nil {
		return StagedPathStat{}, err
	}
	resolution, entryType, err := r.resolveUnixFSPath(ctx, trustedRoot, segments)
	if err != nil {
		return StagedPathStat{}, err
	}
	storageKind := unixfsmodel.StorageKindFromCID(resolution.Target)
	result := StagedPathStat{
		StorageKind: storageKind,
		Key:         resolution.Target.String(),
	}
	switch entryType {
	case unixfsmodel.DirectoryEntryTypeDir:
		result.Kind = StagedKindDirectory
		payload := resolution.Target
		switch storageKind {
		case "prefix":
			binding, err := r.resolvePayloadSegments(ctx, trustedRoot, segments)
			if err != nil {
				return StagedPathStat{}, fmt.Errorf("resolve directory manifest: %w", err)
			}
			payload = binding.Target
		case "raw":
			// Flat layout directories bind their manifest CID directly.
		default:
			return StagedPathStat{}, fmt.Errorf("%w: %s", ErrNotDirectory, path.Join(segments...))
		}
		result.Payload = payload.String()
		return result, nil
	case unixfsmodel.DirectoryEntryTypeFile:
		result.Kind = StagedKindFile
		switch storageKind {
		case "prefix", "positional", "raw":
			return result, nil
		default:
			return StagedPathStat{}, fmt.Errorf("unsupported UnixFS target CID %s", resolution.Target)
		}
	default:
		return StagedPathStat{}, fmt.Errorf("unsupported UnixFS entry type %q", entryType)
	}
}

func (r *verifiedReader) ReadFile(ctx context.Context, trustedRoot cid.Cid, rawPath string) (*ReadResult, error) {
	stat, err := r.Stat(ctx, trustedRoot, rawPath)
	if err != nil {
		return nil, err
	}
	return r.readStatFile(ctx, stat, 0, nil)
}

func (r *verifiedReader) ReadFileRange(ctx context.Context, trustedRoot cid.Cid, rawPath string, offset, length uint64) (*ReadResult, error) {
	stat, err := r.Stat(ctx, trustedRoot, rawPath)
	if err != nil {
		return nil, err
	}
	return r.readStatFile(ctx, stat, offset, &length)
}

func (r *verifiedReader) readStatFile(ctx context.Context, stat *Stat, offset uint64, length *uint64) (*ReadResult, error) {
	if stat == nil || stat.Kind != StagedKindFile {
		return nil, ErrNotFile
	}
	resolution := &stat.Resolution
	if stat.PayloadBinding != nil {
		resolution = stat.PayloadBinding
	}
	switch stat.PayloadKind {
	case "positional":
		result, err := r.readTypedRange(ctx, stat.Payload, offset, length, stat.AuthenticationMetadata, stat.chunkMetadataBody)
		if err != nil {
			return nil, err
		}
		result.Resolution = resolution
		return result, nil
	case "raw":
		// Continue below and bind the returned bytes to the raw CID.
	default:
		return nil, fmt.Errorf("unsupported UnixFS file payload CID %s", stat.Payload)
	}
	body := stat.rawBody
	if !stat.rawBodyLoaded {
		var err error
		body, err = r.fileBody(ctx, stat)
		if err != nil {
			return nil, fmt.Errorf("fetch raw file payload: %w", err)
		}
	}
	total := uint64(len(body))
	end := total
	if length != nil {
		if offset >= total || *length == 0 {
			end = offset
			body = nil
		} else {
			end = saturatingAdd(offset, *length)
			if end > total {
				end = total
			}
			body = append([]byte(nil), body[offset:end]...)
		}
	} else if offset > 0 {
		if offset >= total {
			end = offset
			body = nil
		} else {
			body = append([]byte(nil), body[offset:]...)
		}
	}
	return &ReadResult{Body: body, Target: stat.Payload, Offset: offset, End: end, TotalSize: total, Resolution: resolution}, nil
}

func (r *verifiedReader) ReadPositionalPayloadRange(ctx context.Context, trustedPositionalRoot cid.Cid, offset, length uint64) (*ReadResult, error) {
	descriptor, _, parseErr := maltcid.ParseRoot(trustedPositionalRoot)
	if parseErr != nil || descriptor.Layout != maltcid.List {
		return nil, fmt.Errorf("%w: target %s is not a positional Root", ErrNotFile, trustedPositionalRoot)
	}
	return r.readTypedRange(ctx, trustedPositionalRoot, offset, &length, nil, nil)
}

func (r *verifiedReader) fileBody(ctx context.Context, stat *Stat) ([]byte, error) {
	if value, inline, err := unixfsmodel.InlineFile(stat.Payload); err != nil || inline {
		if stat.PayloadBinding != nil {
			return nil, errors.New("inline file must be a direct Map terminal")
		}
		return value, err
	}
	return r.getBoundBlock(ctx, stat.Payload)
}

func (r *verifiedReader) getBoundBlock(ctx context.Context, key cid.Cid) ([]byte, error) {
	data, err := r.blocks.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	computed, err := key.Prefix().Sum(data)
	if err != nil {
		return nil, fmt.Errorf("compute payload CID: %w", err)
	}
	if !computed.Equals(key) {
		return nil, fmt.Errorf("payload bytes do not match authenticated CID %s", key)
	}
	return data, nil
}

// EmptyDirectory materializes and verifies a new empty UnixFS directory. The
// returned root is a candidate until the caller explicitly accepts it.
func (w *verifiedWriter) EmptyDirectory(ctx context.Context) (*WriteResult, error) {
	if w.canPrepare() {
		var result *WriteResult
		err := w.runPrepared(ctx, cid.Undef, func(local *verifiedWriter) (cid.Cid, error) {
			var err error
			result, err = local.EmptyDirectory(ctx)
			if err != nil {
				return cid.Undef, err
			}
			return result.CandidateRoot, nil
		})
		return result, err
	}
	current := NewStagedDirectory()
	current.Changed = true
	return w.materializeWrite(ctx, cid.Undef, "", StagedKindDirectory, 0, current)
}

// AddDirectory ensures that rawPath is a directory below trustedRoot. Existing
// files on the path are rejected instead of silently replaced.
func (w *verifiedWriter) AddDirectory(ctx context.Context, trustedRoot cid.Cid, rawPath string) (*WriteResult, error) {
	if w.canPrepare() {
		var result *WriteResult
		err := w.runPrepared(ctx, trustedRoot, func(local *verifiedWriter) (cid.Cid, error) {
			var err error
			result, err = local.AddDirectory(ctx, trustedRoot, rawPath)
			if err != nil {
				return cid.Undef, err
			}
			return result.CandidateRoot, nil
		})
		return result, err
	}
	segments, err := ParseCanonicalStagedPath(rawPath)
	if err != nil {
		return nil, err
	}
	current, err := w.loadWritableTree(ctx, trustedRoot)
	if err != nil {
		return nil, err
	}
	if err := requireDirectoryPath(current, segments); err != nil {
		return nil, err
	}
	canonical := path.Join(segments...)
	EnsureStagedDirectory(current, canonical)
	return w.materializeWrite(ctx, trustedRoot, canonical, StagedKindDirectory, 0, current)
}

// AddFile writes a byte slice using the same bounded-memory materializer as
// AddFileSized.
func (w *verifiedWriter) AddFile(ctx context.Context, trustedRoot cid.Cid, rawPath string, data []byte) (*WriteResult, error) {
	return w.AddFileSized(ctx, trustedRoot, rawPath, bytes.NewReader(data), int64(len(data)))
}

// AddFileStream accepts a stream whose size is not known in advance. It spools
// to a private temporary file, so memory use stays bounded before the normal
// fixed-list streaming path applies backpressure through BlockStore.Put.
func (w *verifiedWriter) AddFileStream(ctx context.Context, trustedRoot cid.Cid, rawPath string, src io.Reader) (*WriteResult, error) {
	if src == nil {
		return nil, fmt.Errorf("unixfs file stream is nil")
	}
	segments, err := ParseCanonicalStagedPath(rawPath)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("unixfs file path is empty")
	}
	staged, err := os.CreateTemp(w.tempDir, "malt-client-unixfs-*")
	if err != nil {
		return nil, fmt.Errorf("create UnixFS stream spool: %w", err)
	}
	name := staged.Name()
	defer os.Remove(name)
	defer staged.Close()
	size, err := io.Copy(staged, src)
	if err != nil {
		return nil, fmt.Errorf("spool UnixFS file stream: %w", err)
	}
	if _, err := staged.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind UnixFS file stream: %w", err)
	}
	return w.AddFileSized(ctx, trustedRoot, rawPath, staged, size)
}

// AddFileSized streams exactly size bytes into immutable CAS blocks and then
// materializes the changed directory ancestry. A short or overlong stream is
// rejected before a candidate root is returned.
func (w *verifiedWriter) AddFileSized(ctx context.Context, trustedRoot cid.Cid, rawPath string, src io.Reader, size int64) (*WriteResult, error) {
	if w.canPrepare() {
		var result *WriteResult
		err := w.runPrepared(ctx, trustedRoot, func(local *verifiedWriter) (cid.Cid, error) {
			var err error
			result, err = local.AddFileSized(ctx, trustedRoot, rawPath, src, size)
			if err != nil {
				return cid.Undef, err
			}
			return result.CandidateRoot, nil
		})
		return result, err
	}
	if src == nil {
		return nil, fmt.Errorf("unixfs file stream is nil")
	}
	if size < 0 {
		return nil, fmt.Errorf("unixfs file size must not be negative")
	}
	if size == math.MaxInt64 {
		return nil, fmt.Errorf("unixfs file size exceeds supported stream limit")
	}
	segments, err := ParseCanonicalStagedPath(rawPath)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("unixfs file path is empty")
	}
	current, err := w.loadWritableTree(ctx, trustedRoot)
	if err != nil {
		return nil, err
	}
	if err := requireFilePath(current, segments); err != nil {
		return nil, err
	}
	limited := &io.LimitedReader{R: src, N: size + 1}
	var payload cid.Cid
	if w.inlineRaw && size <= unixfsmodel.InlineRawLimit {
		data, readErr := io.ReadAll(limited)
		if readErr != nil {
			return nil, readErr
		}
		payload, err = unixfsmodel.InlineRaw(data)
	} else {
		payload, _, err = MaterializeStagedFilePayload(ctx, w.store, w.lists, limited, size, w.chunkSize)
	}
	if err != nil {
		return nil, fmt.Errorf("materialize UnixFS file payload: %w", err)
	}
	consumed := size + 1 - limited.N
	if consumed != size {
		return nil, fmt.Errorf("unixfs file stream contained %d bytes, expected %d", consumed, size)
	}
	canonical := path.Join(segments...)
	if err := SetStagedFile(current, canonical, payload); err != nil {
		return nil, err
	}
	return w.materializeWrite(ctx, trustedRoot, canonical, StagedKindFile, uint64(size), current)
}

func (w *verifiedWriter) loadWritableTree(ctx context.Context, trustedRoot cid.Cid) (*StagedNode, error) {
	if !trustedRoot.Defined() {
		return NewStagedDirectory(), nil
	}
	current, err := LoadStagedCurrentTree(ctx, w, w.store, trustedRoot.String())
	if err != nil {
		return nil, fmt.Errorf("load verified UnixFS tree: %w", err)
	}
	return current, nil
}

func (w *verifiedWriter) materializeWrite(ctx context.Context, base cid.Cid, rawPath, kind string, size uint64, current *StagedNode) (*WriteResult, error) {
	materialized, err := w.layout.Materialize(ctx, w.roots, w.store, current)
	if err != nil {
		return nil, fmt.Errorf("materialize UnixFS candidate: %w", err)
	}
	if err := w.verifyStagedCandidate(ctx, materialized.Key, current); err != nil {
		return nil, fmt.Errorf("verify UnixFS candidate root: %w", err)
	}
	return &WriteResult{
		BaseRoot: base, CandidateRoot: materialized.Key, Path: rawPath, Kind: kind,
		Size: size, Accepted: false, ImmutableObjects: materialized.ImmutableObjects,
		MALTObjects: materialized.MALTObjects, ArcCount: materialized.ArcCount,
	}, nil
}

func requireDirectoryPath(root *StagedNode, segments []string) error {
	current := root
	for _, segment := range segments {
		child := current.Children[segment]
		if child == nil {
			return nil
		}
		if child.Kind != StagedKindDirectory {
			return fmt.Errorf("%w: %s", ErrNotDirectory, segment)
		}
		current = child
	}
	return nil
}

func requireFilePath(root *StagedNode, segments []string) error {
	current := root
	for index, segment := range segments {
		child := current.Children[segment]
		if child == nil {
			return nil
		}
		if index == len(segments)-1 {
			if child.Kind == StagedKindDirectory {
				return fmt.Errorf("%w: %s", ErrNotFile, segment)
			}
			return nil
		}
		if child.Kind != StagedKindDirectory {
			return fmt.Errorf("%w: %s", ErrNotDirectory, segment)
		}
		current = child
	}
	return nil
}

func (w *verifiedWriter) RemovePath(ctx context.Context, trustedRoot cid.Cid, rawPath string) (*RemoveResult, error) {
	if w.canPrepare() {
		var result *RemoveResult
		err := w.runPrepared(ctx, trustedRoot, func(local *verifiedWriter) (cid.Cid, error) {
			var err error
			result, err = local.RemovePath(ctx, trustedRoot, rawPath)
			if err != nil {
				return cid.Undef, err
			}
			return result.CandidateRoot, nil
		})
		return result, err
	}
	segments, err := ParseCanonicalStagedPath(rawPath)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("cannot remove the UnixFS root")
	}
	current, err := LoadStagedCurrentTree(ctx, w, w.store, trustedRoot.String())
	if err != nil {
		return nil, fmt.Errorf("load verified UnixFS tree: %w", err)
	}
	if err := RemoveStagedPath(current, rawPath); err != nil {
		return nil, err
	}
	materialized, err := w.layout.Materialize(ctx, w.roots, w.store, current)
	if err != nil {
		return nil, fmt.Errorf("materialize removal candidate: %w", err)
	}
	// Treat the candidate as a caller-selected input only for consistency
	// checking. This does not promote it into the caller's accepted-root policy.
	if err := w.verifyStagedCandidate(ctx, materialized.Key, current); err != nil {
		return nil, fmt.Errorf("verify removal candidate root: %w", err)
	}
	return &RemoveResult{
		BaseRoot: trustedRoot, CandidateRoot: materialized.Key, Accepted: false,
		ImmutableObjects: materialized.ImmutableObjects, MALTObjects: materialized.MALTObjects, ArcCount: materialized.ArcCount,
	}, nil
}

func (w *verifiedWriter) verifyStagedCandidate(ctx context.Context, candidate cid.Cid, expected *StagedNode) error {
	if w.preparing {
		w.preparedTree = expected
		return nil
	}
	projected, err := LoadStagedCurrentTree(ctx, w, w.store, candidate.String())
	if err != nil {
		return err
	}
	return verifyStagedProjection("", projected, expected)
}

func verifyStagedProjection(currentPath string, projected, expected *StagedNode) error {
	if projected == nil || expected == nil {
		return fmt.Errorf("candidate path %q does not match materialized node", currentPath)
	}
	expectedKind := expected.Kind
	if expectedKind == StagedKindMapDirectory {
		expectedKind = StagedKindDirectory
	}
	if projected.Kind != expectedKind || !projected.Key.Equals(expected.Key) {
		return fmt.Errorf("candidate path %q does not match materialized node", currentPath)
	}
	if expected.Kind == StagedKindMapDirectory || expected.Kind == StagedKindFile {
		return nil
	}
	if expected.Kind != StagedKindDirectory {
		return fmt.Errorf("candidate path %q has unsupported staged kind %q", currentPath, expected.Kind)
	}
	if len(projected.Children) != len(expected.Children) {
		return fmt.Errorf("candidate directory %q entries do not match materialized manifest", currentPath)
	}
	for name, expectedChild := range expected.Children {
		projectedChild, ok := projected.Children[name]
		if !ok {
			return fmt.Errorf("candidate directory %q entries do not match materialized manifest", currentPath)
		}
		childPath := name
		if currentPath != "" {
			childPath = path.Join(currentPath, name)
		}
		if err := verifyStagedProjection(childPath, projectedChild, expectedChild); err != nil {
			return err
		}
	}
	return nil
}

func (w *verifiedWriter) StatStagedPath(ctx context.Context, root string, path string) (StagedPathStat, error) {
	return w.verifiedReader.StatStagedPath(ctx, root, path)
}

func saturatingAdd(a, b uint64) uint64 {
	if b > math.MaxUint64-a {
		return math.MaxUint64
	}
	return a + b
}

var _ Reader = (*verifiedReader)(nil)
var _ Writer = (*verifiedWriter)(nil)
var _ StagedPathStatter = (*verifiedReader)(nil)
var _ StagedPathStatter = (*verifiedWriter)(nil)
