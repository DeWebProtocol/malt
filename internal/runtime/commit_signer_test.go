package runtime

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/internal/deviceauth"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func signingConfig(t *testing.T) *clientconfig.Config {
	t.Helper()
	cfg, err := clientconfig.Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.CredentialPath = filepath.Join(t.TempDir(), "device.json")
	cfg.Gateway.APIKey = "api-token"
	return cfg
}

func TestInstallationSigningKeyLifecycle(t *testing.T) {
	cfg := signingConfig(t)
	path := cfg.Gateway.CredentialPath + ".commit-key"
	opts, err := GatewayOptions(cfg, "bkt_test", "")
	if err != nil {
		t.Fatal(err)
	}
	if opts.DeviceName != DeviceDisplayName("") || opts.OpenCommitSigner == nil {
		t.Fatal("missing API key device identity")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opened signing key before a write")
	}
	if !slices.Contains(ProtectedPaths("config", cfg), path) {
		t.Fatal("missing protected signing path")
	}
	// Concurrent first use by independent runtime instances must converge.
	type result struct {
		key SigningKey
		err error
	}
	results := make(chan result, 6)
	for range cap(results) {
		go func() { key, err := CurrentSigningKey(cfg); results <- result{key, err} }()
	}
	var first SigningKey
	for i := range cap(results) {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if i == 0 {
			first = r.key
		}
		if first != r.key || first.Format != nodeapi.CommitFormatEd25519 || first.ID == "" {
			t.Fatal("unstable API key signing identity")
		}
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("private key permissions: %v %v", info, err)
		}
	}
	cfg.Gateway.APIKey = "rotated"
	if next, err := CurrentSigningKey(cfg); err != nil || next != first {
		t.Fatalf("token change rotated identity: %v", err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CurrentSigningKey(cfg); err == nil {
		t.Fatal("silently replaced corrupt key")
	}
}

func TestRuntimeDeviceSigningIdentity(t *testing.T) {
	cfg := signingConfig(t)
	cfg.Gateway.APIKey = ""
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	credential := deviceauth.Credential{
		Gateway: cfg.GatewayBaseURL(), Name: "Desktop", CredentialID: "key", TenantID: "tenant", PrincipalID: "alice", CreatedAt: time.Now().UTC(),
		KeyProvider: "software-file", PublicKey: base64.RawURLEncoding.EncodeToString(public), PrivateKey: base64.RawURLEncoding.EncodeToString(private),
	}
	provider := deviceauth.FileProvider{Path: cfg.Gateway.CredentialPath}
	if err := provider.Save(credential); err != nil {
		t.Fatal(err)
	}
	key, err := CurrentSigningKey(cfg)
	if err != nil || key.PublicKey != credential.PublicKey || key.Format != nodeapi.CommitFormatEd25519 {
		t.Fatalf("unexpected login key %v %v", key, err)
	}
	opts, err := GatewayOptions(cfg, "bkt_test", "")
	if err != nil || opts.OpenCommitSigner == nil || opts.DeviceAuthorizer == nil {
		t.Fatal("login key was not selected")
	}
	checkDevice := func() {
		t.Helper()
		signer, err := opts.OpenCommitSigner()
		if err != nil {
			t.Fatal(err)
		}
		if format, publicKey := signer.CommitPublicKey(); format != nodeapi.CommitFormatEd25519 || publicKey != credential.PublicKey {
			t.Fatalf("signer does not match current login: %q %q", format, publicKey)
		}
	}
	checkDevice()
	public, private, err = ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	credential.CredentialID = "new-device"
	credential.PublicKey = base64.RawURLEncoding.EncodeToString(public)
	credential.PrivateKey = base64.RawURLEncoding.EncodeToString(private)
	if err := provider.Save(credential); err != nil {
		t.Fatal(err)
	}
	checkDevice()
	credential.Gateway = "https://other.example"
	if err := provider.Save(credential); err != nil {
		t.Fatal(err)
	}
	if _, err := opts.OpenCommitSigner(); err == nil {
		t.Fatal("accepted login for another Gateway")
	}
	credential.Gateway = cfg.GatewayBaseURL()
	if err := provider.Save(credential); err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.SSHSigningKey = filepath.Join(t.TempDir(), "missing")
	opts, err = GatewayOptions(cfg, "bkt_test", "")
	if err != nil || opts.DeviceAuthorizer == nil || opts.CommitKey != nil {
		t.Fatal("SSH override changed login authentication")
	}
	if _, err := CurrentSigningKey(cfg); err == nil {
		t.Fatal("fell back to login key on SSH error")
	}
}

func TestSSHFileAndAgentSignSameCommit(t *testing.T) {
	cfg := signingConfig(t)
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "test")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.SSHSigningKey = filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(cfg.Gateway.SSHSigningKey, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := loadSSHSigner(cfg.Gateway.SSHSigningKey)
	if err != nil {
		t.Fatal(err)
	}
	fromFile, err := CurrentSigningKey(cfg)
	if err != nil {
		t.Fatal(err)
	}
	id, err := nodeapi.SigningKeyID(nodeapi.CommitFormatEd25519, base64.RawURLEncoding.EncodeToString(public))
	if err != nil || fromFile.ID != id || fromFile.Format != nodeapi.CommitFormatSSH || !strings.HasPrefix(fromFile.OpenSSH, "ssh-ed25519 ") {
		t.Fatalf("unexpected SSH key %v %v", fromFile, err)
	}
	cfg.Gateway.SSHSigningKey += ".pub"
	if err := os.WriteFile(cfg.Gateway.SSHSigningKey, []byte(fromFile.OpenSSH+" test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ProtectedPaths("cfg", cfg), strings.TrimSuffix(cfg.Gateway.SSHSigningKey, ".pub")) {
		t.Fatal("private key not protected")
	}
	fromAgent, err := CurrentSigningKey(cfg)
	if err != nil || fromFile != fromAgent {
		t.Fatalf("agent key differs: %v", err)
	}
	viaAgent, err := loadSSHSigner(cfg.Gateway.SSHSigningKey)
	if err != nil {
		t.Fatal(err)
	}
	ring := agent.NewKeyring()
	if err := ring.Add(agent.AddedKey{PrivateKey: private}); err != nil {
		t.Fatal(err)
	}
	viaAgent.dial = func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() { defer server.Close(); _ = agent.ServeAgent(ring, server) }()
		return client, nil
	}
	var first string
	for _, signer := range []nodeapi.CommitSigner{file, viaAgent} {
		signed, err := nodeapi.SignApplyWithSigner(t.Context(), "bk", "alice", nodeapi.ApplyRequest{OperationID: "push", CandidateRoot: "bafkqaaa"}, time.UnixMilli(1), signer)
		if err != nil {
			t.Fatal(err)
		}
		if first == "" {
			first = signed.SignedCommit.ID
		}
		if first != signed.SignedCommit.ID || signed.SignedCommit.Format != nodeapi.CommitFormatSSH {
			t.Fatal("file and agent signatures differ")
		}
	}
	if err := ring.RemoveAll(); err != nil {
		t.Fatal(err)
	}
	if _, err := viaAgent.SignCommitBytes(t.Context(), []byte("commit")); err == nil {
		t.Fatal("agent silently fell back to local key")
	}
	ctx, cancel := context.WithCancel(t.Context())
	viaAgent.dial = func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		cancel()
		return client, nil
	}
	if _, err := viaAgent.SignCommitBytes(ctx, []byte("commit")); !errors.Is(err, context.Canceled) {
		t.Fatalf("agent cancellation: %v", err)
	}
}

func TestDeviceDisplayName(t *testing.T) {
	suffix := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	if name := DeviceDisplayName(""); name != "MALT CLI"+suffix {
		t.Fatalf("default %q", name)
	}
	if name := DeviceDisplayName(strings.Repeat("\u6D4B", 65)); len(name) > 64 || !utf8.ValidString(name) || !strings.HasSuffix(name, suffix) {
		t.Fatalf("custom %q", name)
	}
}
