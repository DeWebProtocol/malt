//go:build !windows

package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

func dialSSHAgent(ctx context.Context) (net.Conn, error) {
	path := os.Getenv("SSH_AUTH_SOCK")
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("set SSH_AUTH_SOCK to the ssh-agent socket path")
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}
