package runtime

import (
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unicode/utf8"

	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/internal/deviceauth"
	"github.com/dewebprotocol/malt-client/nodeapi"
	client "github.com/dewebprotocol/malt-client/transport"
)

// DeviceDisplayName identifies the platform without transmitting a host name.
func DeviceDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "MALT CLI"
	}
	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	// Gateway limits the complete device label to 64 UTF-8 bytes.
	if limit := 64 - len(platform); len(name) > limit {
		name = name[:limit]
		for !utf8.ValidString(name) {
			name = name[:len(name)-1]
		}
	}
	return name + platform
}

// GatewayOptions selects credentials from one coherent runtime configuration.
func GatewayOptions(cfg *clientconfig.Config, bucketID, branch string) (client.Options, error) {
	if cfg == nil {
		return client.Options{}, fmt.Errorf("runtime config is nil")
	}
	opts := client.Options{
		BaseURL: cfg.GatewayBaseURL(), BucketID: strings.TrimSpace(bucketID),
		BucketBranch: strings.TrimSpace(branch),
	}
	if path := cfg.Gateway.SSHSigningKey; path != "" {
		opts.OpenCommitSigner = func() (nodeapi.CommitSigner, error) { return loadSSHSigner(path) }
	}
	if token := strings.TrimSpace(cfg.Gateway.APIKey); token != "" {
		opts.TenantBearerToken = token
		opts.DeviceName = DeviceDisplayName("")
		if opts.OpenCommitSigner == nil {
			path := cfg.Gateway.CredentialPath
			opts.OpenCommitSigner = func() (nodeapi.CommitSigner, error) {
				if strings.TrimSpace(path) == "" {
					return nil, fmt.Errorf("device credential path is required for persistent signing")
				}
				return openInstallationSigner(path + ".commit-key")
			}
		}
		return opts, nil
	}
	provider := deviceauth.FileProvider{Path: cfg.Gateway.CredentialPath}
	gateway := opts.BaseURL
	loadDevice := func() (deviceauth.Credential, error) {
		value, err := provider.Load()
		if err != nil {
			return deviceauth.Credential{}, err
		}
		if strings.TrimRight(value.Gateway, "/") != strings.TrimRight(gateway, "/") {
			return deviceauth.Credential{}, fmt.Errorf("stored device credential belongs to %s; run `malt login` for %s", value.Gateway, gateway)
		}
		return value, nil
	}
	_, err := loadDevice()
	if errors.Is(err, deviceauth.ErrNotFound) {
		if opts.BucketID == "" {
			return opts, nil
		}
		return client.Options{}, fmt.Errorf("Gateway account is not authenticated; run `malt login`")
	}
	if err != nil {
		return client.Options{}, err
	}
	if opts.OpenCommitSigner == nil {
		// A long-running daemon must pick up a new login for each fresh
		// signature, just as FileProvider.Authorize does for each request.
		opts.OpenCommitSigner = func() (nodeapi.CommitSigner, error) {
			value, err := loadDevice()
			if err != nil {
				return nil, err
			}
			private, err := base64.RawURLEncoding.DecodeString(value.PrivateKey)
			if err != nil {
				return nil, fmt.Errorf("invalid device signing key")
			}
			defer clear(private)
			return nodeapi.NewEd25519CommitSigner(private)
		}
	}
	opts.DeviceAuthorizer = provider
	return opts, nil
}

func RequiredGatewayOptions(cfg *clientconfig.Config, bucketID, branch string) (client.Options, error) {
	opts, err := GatewayOptions(cfg, bucketID, branch)
	if err != nil {
		return client.Options{}, err
	}
	if opts.TenantBearerToken == "" && opts.DeviceAuthorizer == nil {
		return client.Options{}, fmt.Errorf("Gateway account is not authenticated; run `malt login`")
	}
	return opts, nil
}
