package nodeapi

import (
	"crypto/ed25519"
	"testing"
	"time"
)

func TestSignedPushBindsIntentAndMergeParents(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	at := time.UnixMilli(1777000123456)
	r, err := SignApply("bk", "alice", ApplyRequest{OperationID: "put", CandidateRoot: "bafkqaaa", Message: "文件 <&>"}, at, key)
	if err != nil {
		t.Fatal(err)
	}
	c := *r.SignedCommit
	if c.Format != CommitFormatEd25519 || c.ID != "cmt_r7T0DCYY-tZ70PvC6n_ZX-KRJ3g2_MyKPukCUyH84uQ" {
		t.Fatal(c.ID)
	}
	if err := VerifyApplyCommit("bk", "alice", r, c); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*Commit){
		func(c *Commit) { c.ID += "x" }, func(c *Commit) { c.PublicKey += "x" }, func(c *Commit) { c.Signature += "x" },
		func(c *Commit) { c.Format = "" }, func(c *Commit) { c.Format = "unsupported" }, func(c *Commit) { c.Format = CommitFormatSSH },
		func(c *Commit) { c.CreatedAt = c.CreatedAt.Add(time.Millisecond) }, func(c *Commit) { c.Author = "bob" },
		func(c *Commit) { c.DatasetID = "other" }, func(c *Commit) { c.Root = capabilityCID(t, "other").String() },
		func(c *Commit) { c.OperationID = "next" }, func(c *Commit) { c.Message = "other" },
	} {
		altered := c
		edit(&altered)
		if VerifyCommit(altered) == nil {
			t.Fatal("accepted modified commit")
		}
	}
	for _, edit := range []func(*ApplyRequest){
		func(r *ApplyRequest) { r.OperationID = "other" }, func(r *ApplyRequest) { r.BaseCommit = "fake" },
		func(r *ApplyRequest) { r.MergePolicy = "preserve" }, func(r *ApplyRequest) { r.Branch = "other" },
		func(r *ApplyRequest) { r.CandidateRoot = "other" }, func(r *ApplyRequest) { r.BaseRevision++ },
	} {
		altered := r
		edit(&altered)
		if VerifyApplyCommit("bk", "alice", altered, c) == nil {
			t.Fatal("accepted modified push")
		}
	}
	if VerifyApplyCommit("bk", "bob", r, c) == nil {
		t.Fatal("wrong author")
	}
	_, g, _ := ed25519.GenerateKey(nil)
	merge, err := SignMerge(c, "head", "bafkqaaa", "bafkqaaa", "merge", at, g)
	if err != nil {
		t.Fatal(err)
	}
	merge.Parents[0], merge.Parents[1] = merge.Parents[1], merge.Parents[0]
	if VerifyCommit(merge) == nil {
		t.Fatal("accepted swapped parents")
	}
}

func TestApplyResultBindsAuthorEvenWithSharedKey(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	at := time.UnixMilli(1777000123456)
	req := ApplyRequest{OperationID: "put", CandidateRoot: "bafkqaaa"}
	sign := func(author string) ApplyRequest {
		signed, err := SignApply("bk", author, req, at, key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	alice := sign("alice")
	c := *alice.SignedCommit
	result := ApplyResult{Status: "fast_forward", Candidate: c, Commit: c, Head: ObservedHead{
		DatasetID: "bk", Name: "main", Kind: "main", State: "open",
		CommitID: c.ID, Root: c.Root, Revision: 1, CreatedAt: at, UpdatedAt: at,
	}}
	if err := ValidateApplyResult("bk", alice, result); err != nil {
		t.Fatal(err)
	}
	if err := ValidateApplyResult("bk", sign("bob"), result); err == nil {
		t.Fatal("accepted another account's commit signed with the same key")
	}
}
