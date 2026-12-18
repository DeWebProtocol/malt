package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/node"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
)

// Config is deliberately separate from client credentials and the private
// daemon socket. The listener never grants filesystem or trust-store access.
type Config struct {
	Data, BucketID, Layout, Encryption, Listen, TokenFile string
}

// Serve runs an explicitly enabled loopback listener. A reverse proxy can
// terminate TLS for a private network without exposing daemon control.
func Serve(ctx context.Context, cfg Config) (err error) {
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:7447"
	}
	host, _, err := net.SplitHostPort(cfg.Listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("gateway listen address must be a loopback IP and port")
	}
	if cfg.Data == "" || cfg.BucketID == "" || cfg.TokenFile == "" {
		return errors.New("data, bucket and token-file are required")
	}
	token, err := readToken(cfg.TokenFile)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(cfg.Data, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(cfg.Data)
	if err != nil {
		return err
	}
	if !st.IsDir() || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
		return errors.New("gateway data must be a private directory")
	}
	store, err := badger.New(badger.WithPath(filepath.Join(cfg.Data, "node.db")))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	n, err := node.Open(ctx, node.Config{KV: store, BucketID: cfg.BucketID, Layout: cfg.Layout, Encryption: cfg.Encryption})
	if err != nil {
		return err
	}
	handler, err := NewHandler(n, token)
	if err != nil {
		return err
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	return serve(ctx, listener, handler)
}

func readToken(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 4098 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return "", errors.New("use a private regular bearer token file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	return token, validateToken(token)
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute,
		WriteTimeout: 5 * time.Minute, IdleTimeout: 60 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	var serveErr error
	select {
	case serveErr = <-result:
	case <-ctx.Done():
	}
	// A stopped listener can still have active writers. Drain them before
	// closing the store, even on a permanent Accept error.
	err := server.Shutdown(context.Background())
	if serveErr == nil {
		serveErr = <-result
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(err, serveErr)
}
