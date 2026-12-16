package nodeapi

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"
)

// CommitSignature binds the original publication intent. Branch is the
// original selector, never the mutable name of a ref pointing at this commit.
type CommitSignature struct {
	Signer       string `json:"signer"`
	Format       string `json:"format"`
	PublicKey    string `json:"public_key"`
	Signature    string `json:"signature"`
	OperationID  string `json:"push_id"`
	Branch       string `json:"branch,omitempty"`
	BaseRevision uint64 `json:"base_revision"`
	MergePolicy  string `json:"merge_policy,omitempty"`
}

type SigningInfo struct {
	Author   string `json:"author"`
	MergeKey string `json:"merge_key"`
	Method   string `json:"method"`
}

// Each UTF-8 field is prefixed with its byte count (uint32, big endian).
// This encoding is independent of JSON field order and escaping.
func (c Commit) signingBytes() ([]byte, error) {
	fields := []string{"MALT Bucket commit", c.Signer, c.Format, c.PublicKey, c.DatasetID, c.Author, c.Credential,
		strconv.FormatInt(c.CreatedAt.UnixMilli(), 10), c.OperationID, c.Branch, strconv.FormatUint(c.BaseRevision, 10),
		c.MergePolicy, c.Root, c.BaseRoot, c.ChangeSetCID, c.Message, strconv.Itoa(len(c.Parents))}
	var b []byte
	for _, s := range append(fields, c.Parents...) {
		if uint64(len(s)) > 1<<32-1 || !utf8.ValidString(s) {
			return nil, fmt.Errorf("invalid commit field")
		}
		b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
		b = append(b, s...)
	}
	return b, nil
}

func commitID(body, signature []byte) string {
	digest := sha256.Sum256(append(body, signature...))
	return "cmt_" + base64.RawURLEncoding.EncodeToString(digest[:])
}

// VerifyCommit checks content identity and authenticity under the supplied
// public key. Callers must separately bind the author and trusted key.
func VerifyCommit(c Commit) error {
	if err := validateCommit(c.DatasetID, c); err != nil {
		return err
	}
	if c.DatasetID == "" || c.Author == "" || c.CreatedAt.IsZero() || c.CreatedAt.Year() < 1 || c.CreatedAt.Year() > 9999 || c.CreatedAt.Nanosecond()%1e6 != 0 || c.OperationID == "" ||
		!((c.Signer == "client" && len(c.Parents) <= 1) ||
			(c.Signer == "gateway" && c.Author == "gateway" && len(c.Parents) == 2 && c.Format == CommitFormatEd25519)) {
		return fmt.Errorf("invalid signed commit metadata")
	}
	pk, err := commitPublicKey(c.Format, c.PublicKey)
	if err != nil {
		return err
	}
	sig, err := commitSignatureBytes(c.Format, c.Signature)
	if err != nil {
		return err
	}
	body, err := c.signingBytes()
	if err != nil || c.ID != commitID(body, sig) {
		return fmt.Errorf("invalid commit ID or signature")
	}
	return verifySignature(c.Format, pk, body, sig)
}

// SignCommit signs a fully assembled commit. Publishers must verify its
// role and request binding independently of the mathematical signature.
func SignCommit(c Commit, key ed25519.PrivateKey) (Commit, error) {
	signer, err := NewEd25519CommitSigner(key)
	if err != nil {
		return Commit{}, err
	}
	return signCommit(context.Background(), c, signer)
}

func signCommit(ctx context.Context, c Commit, signer CommitSigner) (Commit, error) {
	if err := ctx.Err(); err != nil {
		return Commit{}, err
	}
	if signer == nil {
		return Commit{}, fmt.Errorf("missing commit signer")
	}
	c.CreatedAt = c.CreatedAt.UTC().Truncate(time.Millisecond)
	c.Format, c.PublicKey = signer.CommitPublicKey()
	if _, err := commitPublicKey(c.Format, c.PublicKey); err != nil {
		return Commit{}, err
	}
	body, err := c.signingBytes()
	if err != nil {
		return Commit{}, err
	}
	sig, err := signer.SignCommitBytes(ctx, body)
	if err != nil {
		return Commit{}, err
	}
	if err := ctx.Err(); err != nil {
		return Commit{}, err
	}
	c.Signature = base64.RawURLEncoding.EncodeToString(sig)
	c.ID = commitID(body, sig)
	if err := VerifyCommit(c); err != nil {
		return Commit{}, err
	}
	return c, nil
}

// SignApply signs the normalized request before handing it to a publisher.
func SignApply(dataset, author string, req ApplyRequest, at time.Time, key ed25519.PrivateKey) (ApplyRequest, error) {
	signer, err := NewEd25519CommitSigner(key)
	if err != nil {
		return ApplyRequest{}, err
	}
	return SignApplyWithSigner(context.Background(), dataset, author, req, at, signer)
}

// SignApplyWithSigner freezes and verifies the client's signature over a
// normalized publication intent, including its chosen signature format.
func SignApplyWithSigner(ctx context.Context, dataset, author string, req ApplyRequest, at time.Time, signer CommitSigner) (ApplyRequest, error) {
	r, err := NormalizeApplyRequest(req.Branch, req)
	if err != nil {
		return ApplyRequest{}, err
	}
	c := Commit{DatasetID: dataset, Author: author, Root: r.CandidateRoot, BaseRoot: r.BaseRoot,
		ChangeSetCID: r.ChangeSetCID, Message: r.Message, CreatedAt: at,
		CommitSignature: CommitSignature{Signer: "client", OperationID: r.OperationID, Branch: r.Branch, BaseRevision: r.BaseRevision, MergePolicy: r.MergePolicy}}
	if r.BaseCommit != "" {
		c.Parents = []string{r.BaseCommit}
	}
	signed, err := signCommit(ctx, c, signer)
	if err != nil {
		return ApplyRequest{}, err
	}
	r.SignedCommit = &signed
	return r, nil
}

// VerifyApplyCommit expects the normalized request and authenticated principal.
func VerifyApplyCommit(dataset, author string, r ApplyRequest, c Commit) error {
	if c.Signer != "client" || c.Author != author || c.Credential != "" || c.DatasetID != dataset || c.Root != r.CandidateRoot ||
		c.BaseRoot != r.BaseRoot || !candidateParentsMatchRequest(c, r, false) || c.ChangeSetCID != r.ChangeSetCID ||
		c.Message != r.Message || c.OperationID != r.OperationID || c.Branch != r.Branch || c.BaseRevision != r.BaseRevision || c.MergePolicy != r.MergePolicy {
		return fmt.Errorf("commit does not match author or push")
	}
	return VerifyCommit(c)
}

// SignMerge creates a separate Gateway commit, preserving the signed candidate.
func SignMerge(candidate Commit, headID, headRoot, root, message string, at time.Time, key ed25519.PrivateKey) (Commit, error) {
	if err := VerifyCommit(candidate); err != nil || candidate.Signer != "client" {
		return Commit{}, fmt.Errorf("invalid merge candidate")
	}
	c := Commit{DatasetID: candidate.DatasetID, Author: "gateway", Root: root, BaseRoot: headRoot,
		Parents: []string{headID, candidate.ID}, Message: message, CreatedAt: at, CommitSignature: candidate.CommitSignature}
	c.Signer = "gateway"
	return SignCommit(c, key)
}
