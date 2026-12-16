package runtime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// SigningKey describes what this configuration will use for a new push.
// The public key can be inspected before an agent is available.
type SigningKey struct {
	ID        string `json:"id"`
	Format    string `json:"format"`
	PublicKey string `json:"public_key"`
	OpenSSH   string `json:"openssh,omitempty"`
}

func CurrentSigningKey(cfg *clientconfig.Config) (SigningKey, error) {
	opts, err := GatewayOptions(cfg, "", "")
	if err != nil {
		return SigningKey{}, err
	}
	if opts.OpenCommitSigner == nil {
		return SigningKey{}, fmt.Errorf("run malt login or configure gateway.ssh_signing_key to sign Bucket pushes")
	}
	signer, err := opts.OpenCommitSigner()
	if err != nil {
		return SigningKey{}, err
	}
	var key SigningKey
	key.Format, key.PublicKey = signer.CommitPublicKey()
	if key.Format == nodeapi.CommitFormatSSH {
		raw, err := base64.RawURLEncoding.DecodeString(key.PublicKey)
		if err != nil {
			return SigningKey{}, err
		}
		key.OpenSSH = ssh.KeyAlgoED25519 + " " + base64.StdEncoding.EncodeToString(raw)
	}
	key.ID, err = nodeapi.SigningKeyID(key.Format, key.PublicKey)
	return key, err
}

type sshCommitSigner struct {
	public  ssh.PublicKey
	private ed25519.PrivateKey
	dial    func(context.Context) (net.Conn, error)
}

func loadSSHSigner(path string) (*sshCommitSigner, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("gateway.ssh_signing_key must be an absolute path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect SSH signing key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("SSH signing key must be a regular file")
	}
	pubOnly := strings.HasSuffix(path, ".pub")
	if !pubOnly && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("SSH signing key must be accessible only to its owner")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("SSH signing key changed while opening")
	}
	const maxSize = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSize {
		return nil, fmt.Errorf("SSH signing key is too large")
	}
	if pubOnly {
		line := bytes.TrimSpace(data)
		key, _, options, rest, err := ssh.ParseAuthorizedKey(line)
		if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(rest) != 0 || bytes.ContainsAny(line, "\r\n") {
			return nil, fmt.Errorf("expected one OpenSSH ssh-ed25519 public key for ssh-agent")
		}
		return &sshCommitSigner{public: key, dial: dialSSHAgent}, nil
	}

	defer clear(data)
	raw, err := ssh.ParseRawPrivateKey(data)
	var encrypted *ssh.PassphraseMissingError
	if errors.As(err, &encrypted) {
		return nil, fmt.Errorf("encrypted SSH signing key: load it in ssh-agent and configure the .pub path")
	}
	if err != nil {
		return nil, fmt.Errorf("cannot parse SSH signing key")
	}
	key, ok := raw.(*ed25519.PrivateKey)
	if !ok || len(*key) != ed25519.PrivateKeySize || !ed25519.NewKeyFromSeed(key.Seed()).Equal(*key) {
		return nil, fmt.Errorf("expected an OpenSSH Ed25519 private key")
	}
	pub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		return nil, err
	}
	return &sshCommitSigner{public: pub, private: *key}, nil
}

func (s *sshCommitSigner) CommitPublicKey() (string, string) {
	return nodeapi.CommitFormatSSH, base64.RawURLEncoding.EncodeToString(s.public.Marshal())
}

func (s *sshCommitSigner) SignCommitBytes(ctx context.Context, body []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	message := nodeapi.SSHSigningBytes(body)
	_, pub := s.CommitPublicKey()
	if s.private != nil {
		return nodeapi.WrapSSHSignature(pub, ed25519.Sign(s.private, message))
	}
	// One connection per signature. Closing it interrupts a blocked agent
	// even when the caller is an unattended daemon with no request deadline.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := s.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to ssh-agent: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	sig, err := agent.NewClient(conn).Sign(s.public, message)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("sign Bucket commit with ssh-agent: %w", err)
	}
	if sig.Format != ssh.KeyAlgoED25519 || s.public.Verify(message, sig) != nil {
		return nil, fmt.Errorf("invalid Ed25519 response from ssh-agent")
	}
	return nodeapi.WrapSSHSignature(pub, sig.Blob)
}
