package nodeapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"fmt"

	"golang.org/x/crypto/ssh"
)

const (
	CommitFormatEd25519 = "ed25519"
	CommitFormatSSH     = "ssh"
)

// CommitSigner can keep a private key in a separate process. CommitPublicKey
// returns the format and unpadded base64url public key. SignCommitBytes accepts
// the canonical commit body and returns the binary signature in that format.
type CommitSigner interface {
	CommitPublicKey() (format, publicKey string)
	SignCommitBytes(context.Context, []byte) ([]byte, error)
}

type nativeCommitSigner ed25519.PrivateKey

// NewEd25519CommitSigner validates a local private key and retains an
// independent copy. Changes to the caller's buffer cannot change the signer.
func NewEd25519CommitSigner(key ed25519.PrivateKey) (CommitSigner, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid Ed25519 signing key")
	}
	copyKey := ed25519.NewKeyFromSeed(key.Seed())
	if !copyKey.Equal(key) {
		return nil, fmt.Errorf("inconsistent Ed25519 signing key")
	}
	return nativeCommitSigner(copyKey), nil
}

func (key nativeCommitSigner) CommitPublicKey() (string, string) {
	pub := ed25519.PrivateKey(key).Public().(ed25519.PublicKey)
	return CommitFormatEd25519, base64.RawURLEncoding.EncodeToString(pub)
}

func (key nativeCommitSigner) SignCommitBytes(_ context.Context, body []byte) ([]byte, error) {
	return ed25519.Sign(ed25519.PrivateKey(key), body), nil
}

// SigningKeyID identifies the underlying Ed25519 key across both formats.
// Devices can be recognized regardless of the signature envelope they use.
func SigningKeyID(format, publicKey string) (string, error) {
	raw, err := commitPublicKey(format, publicKey)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return "key_" + base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func decodeCommitValue(value string, size int) ([]byte, error) {
	enc := base64.RawURLEncoding.Strict()
	if len(value) != enc.EncodedLen(size) {
		return nil, fmt.Errorf("invalid encoded length")
	}
	decoded, err := enc.DecodeString(value)
	if err != nil || len(decoded) != size || enc.EncodeToString(decoded) != value {
		return nil, fmt.Errorf("invalid base64url")
	}
	return decoded, nil
}

func commitPublicKey(format, publicKey string) (ed25519.PublicKey, error) {
	switch format {
	case CommitFormatEd25519:
		raw, err := decodeCommitValue(publicKey, ed25519.PublicKeySize)
		if err != nil {
			return nil, fmt.Errorf("invalid commit public key: %w", err)
		}
		return raw, nil
	case CommitFormatSSH:
		wire, err := decodeCommitValue(publicKey, sshPublicKeySize)
		var key sshEd25519Value
		if err != nil || ssh.Unmarshal(wire, &key) != nil || key.Algorithm != ssh.KeyAlgoED25519 || len(key.Data) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid SSH Ed25519 commit public key")
		}
		return key.Data, nil
	default:
		return nil, fmt.Errorf("unsupported commit signature format")
	}
}

func commitSignatureBytes(format, signature string) ([]byte, error) {
	size := ed25519.SignatureSize
	if format == CommitFormatSSH {
		size = sshSignatureSize
	}
	sig, err := decodeCommitValue(signature, size)
	if err != nil {
		return nil, fmt.Errorf("invalid commit signature encoding: %w", err)
	}
	return sig, nil
}

// OpenSSH PROTOCOL.sshsig. This profile fixes the hash, namespace, empty
// reserved field and algorithm, so both key and envelope have exact lengths.
const (
	sshNamespace = "malt-commit"
	sshHash      = "sha512"
)

var (
	sshMagic         = [6]byte([]byte("SSHSIG"))
	sshPublicKeySize = len(ssh.Marshal(sshEd25519Value{ssh.KeyAlgoED25519, make([]byte, ed25519.PublicKeySize)}))
	sshSignatureSize = len(sshEnvelopeBytes(make(ed25519.PublicKey, ed25519.PublicKeySize), make([]byte, ed25519.SignatureSize)))
)

type sshEd25519Value struct {
	Algorithm string
	Data      []byte
}

type sshEnvelope struct {
	Magic     [6]byte
	Version   uint32
	PublicKey []byte
	Namespace string
	Reserved  string
	Hash      string
	Signature []byte
}

// SSHSigningBytes produces the message passed to an SSH agent. ssh-keygen
// -Y sign performs this step internally and therefore takes body directly.
func SSHSigningBytes(body []byte) []byte {
	digest := sha512.Sum512(body)
	return ssh.Marshal(struct {
		Magic     [6]byte
		Namespace string
		Reserved  string
		Hash      string
		Digest    []byte
	}{Magic: sshMagic, Namespace: sshNamespace, Hash: sshHash, Digest: digest[:]})
}

// WrapSSHSignature encodes an SSH agent's 64-byte Ed25519 signature blob
// in a binary SSHSIG envelope, without ASCII armor.
func WrapSSHSignature(publicKey string, signature []byte) ([]byte, error) {
	key, err := commitPublicKey(CommitFormatSSH, publicKey)
	if err != nil {
		return nil, err
	}
	if len(signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("invalid SSH Ed25519 signature length")
	}
	return sshEnvelopeBytes(key, signature), nil
}

func sshEnvelopeBytes(key ed25519.PublicKey, signature []byte) []byte {
	return ssh.Marshal(sshEnvelope{
		Magic:     sshMagic,
		Version:   1,
		PublicKey: ssh.Marshal(sshEd25519Value{ssh.KeyAlgoED25519, key}),
		Namespace: sshNamespace,
		Hash:      sshHash,
		Signature: ssh.Marshal(sshEd25519Value{ssh.KeyAlgoED25519, signature}),
	})
}

func verifySignature(format string, key ed25519.PublicKey, body, sig []byte) error {
	if format == CommitFormatSSH {
		// The only variable field for this key is the signature at the end.
		// Compare the entire canonical envelope, including the embedded key.
		raw := sig[len(sig)-ed25519.SignatureSize:]
		if !bytes.Equal(sig, sshEnvelopeBytes(key, raw)) {
			return fmt.Errorf("invalid commit SSHSIG envelope")
		}
		body, sig = SSHSigningBytes(body), raw
	}
	if !ed25519.Verify(key, body, sig) {
		return fmt.Errorf("invalid commit signature")
	}
	return nil
}
