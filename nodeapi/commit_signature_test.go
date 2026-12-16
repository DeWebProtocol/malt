package nodeapi

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// The same fixed seed, UTF-8 intent and timestamps are used by the Console
// commit-signing tests. The public key and SSHSIG bytes use SSH wire encoding.
const (
	vectorSSHKey = "AAAAC3NzaC1lZDI1NTE5AAAAIDtqJ7zOtqQtYqOo0CpvDXNlMhV3HeJDpjrASKGLWdop"
	vectorSSHSig = "U1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTkAAAAgO2onvM62pC1io6jQKm8Nc2UyFXcd4kOmOsBIoYtZ2ikAAAALbWFsdC1jb21taXQAAAAAAAAABnNoYTUxMgAAAFMAAAALc3NoLWVkMjU1MTkAAABA9BCq9V0h8ETx78lSsem2ul-n9CEMhuf8ugzTnUe6asYjTOTlYzCUJ8FcvQMLCzWAg7V1Pi5mk8jvEtOfd1VCCQ"
	vectorKeyID  = "key_E545QOZLVJFyIIjZoNdBYo_IJuCUddNBp4Cs3jxLgHA"
)

type vectorSSHSigner struct {
	key ed25519.PrivateKey
}

func (vectorSSHSigner) CommitPublicKey() (string, string) {
	return CommitFormatSSH, vectorSSHKey
}

func (s vectorSSHSigner) SignCommitBytes(_ context.Context, body []byte) ([]byte, error) {
	return WrapSSHSignature(vectorSSHKey, ed25519.Sign(s.key, SSHSigningBytes(body)))
}

func TestSSHCommitAndNativeMerge(t *testing.T) {
	at := time.UnixMilli(1777000123456)
	signer := vectorSSHSigner{ed25519.NewKeyFromSeed(make([]byte, 32))}
	r, err := SignApplyWithSigner(t.Context(), "bk", "alice", ApplyRequest{
		OperationID: "put", CandidateRoot: "bafkqaaa", Message: "文件 <&>",
	}, at, signer)
	if err != nil {
		t.Fatal(err)
	}
	c := *r.SignedCommit
	if c.ID != "cmt_6-hw3ivIqmFkSyymX8tX-ewpb9-bOsGA63G_1Bpaf8I" || c.Signature != vectorSSHSig {
		t.Fatalf("unexpected SSH vector %+v", c)
	}
	if err := VerifyApplyCommit("bk", "alice", r, c); err != nil {
		t.Fatal(err)
	}
	_, gateway, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := SignMerge(c, "head", "bafkqaaa", "bafkqaaa", "merge", at, gateway)
	if err != nil || merged.Format != CommitFormatEd25519 || merged.Parents[1] != c.ID {
		t.Fatalf("merge %+v: %v", merged, err)
	}
	if _, err := signCommit(t.Context(), merged, signer); err == nil {
		t.Fatal("accepted SSH-signed gateway merge")
	}
	if _, err := SignApplyWithSigner(t.Context(), "bk", "alice", r, at, vectorSSHSigner{gateway}); err == nil {
		t.Fatal("accepted signer returning a signature from a different key")
	}

	// Recalculate the commit ID after each change. The envelope checks must
	// reject altered headers even when the Ed25519 signature itself is intact.
	body, err := c.signingBytes()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Signature)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*sshEnvelope){
		"magic":        func(v *sshEnvelope) { v.Magic[0]++ },
		"version":      func(v *sshEnvelope) { v.Version++ },
		"embedded key": func(v *sshEnvelope) { v.PublicKey[len(v.PublicKey)-1]++ },
		"namespace":    func(v *sshEnvelope) { v.Namespace = "git" },
		"reserved":     func(v *sshEnvelope) { v.Reserved = "x" },
		"hash":         func(v *sshEnvelope) { v.Hash = "sha256" },
		"algorithm":    func(v *sshEnvelope) { v.Signature[4]++ },
		"signature":    func(v *sshEnvelope) { v.Signature[len(v.Signature)-1]++ },
	} {
		t.Run(name, func(t *testing.T) {
			var envelope sshEnvelope
			if err := ssh.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			edit(&envelope)
			altered := c
			sig := ssh.Marshal(envelope)
			altered.Signature = base64.RawURLEncoding.EncodeToString(sig)
			altered.ID = commitID(body, sig)
			if VerifyCommit(altered) == nil {
				t.Fatal("accepted altered SSHSIG")
			}
		})
	}
}

func TestSigningKeyIDAndSignerValidation(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	signer, err := NewEd25519CommitSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	key[0]++
	if _, err := NewEd25519CommitSigner(key); err == nil {
		t.Fatal("accepted inconsistent private key")
	}
	if _, err := NewEd25519CommitSigner(nil); err == nil {
		t.Fatal("accepted missing private key")
	}
	format, rawKey := signer.CommitPublicKey()
	for f, k := range map[string]string{format: rawKey, CommitFormatSSH: vectorSSHKey} {
		if id, err := SigningKeyID(f, k); err != nil || id != vectorKeyID {
			t.Fatalf("key identity %s %q: %v", f, id, err)
		}
	}
	for _, item := range [][2]string{
		{"", rawKey}, {"unknown", rawKey}, {format, vectorSSHKey}, {CommitFormatSSH, rawKey},
		{format, rawKey + "="}, {format, rawKey[:len(rawKey)-1] + "l"},
		{CommitFormatSSH, "B" + vectorSSHKey[1:]}, {CommitFormatSSH, vectorSSHKey + "\n"},
	} {
		if _, err := SigningKeyID(item[0], item[1]); err == nil {
			t.Fatalf("accepted invalid key %q", item)
		}
	}
	if _, err := WrapSSHSignature(vectorSSHKey, []byte{1}); err == nil {
		t.Fatal("accepted truncated SSH signature")
	}
	request := ApplyRequest{OperationID: "put", CandidateRoot: "bafkqaaa"}
	if _, err := SignApplyWithSigner(t.Context(), "bk", "alice", request, time.Now(), signer); err != nil {
		t.Fatalf("signer depended on caller-owned key bytes: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := SignApplyWithSigner(ctx, "bk", "alice", request, time.Now(), signer); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled signing: %v", err)
	}
}
