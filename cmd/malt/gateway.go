package main

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/dewebprotocol/malt-client/gateway"
	"github.com/spf13/cobra"
)

func init() {
	var cfg gateway.Config
	command := &cobra.Command{Use: "gateway", Short: "Host a private single-owner Bucket"}
	serve := &cobra.Command{
		Use: "serve", Short: "Run a persistent Bucket gateway on loopback",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return gateway.Serve(ctx, cfg)
		},
	}
	flags := serve.Flags()
	flags.StringVar(&cfg.Listen, "listen", "127.0.0.1:7447", "Loopback IP and port")
	flags.StringVar(&cfg.Data, "data", "", "Private node storage directory")
	flags.StringVar(&cfg.TokenFile, "token-file", "", "Private owner bearer token file (at least 32 characters)")
	flags.StringVar(&cfg.BucketID, "bucket", "", "Stable Bucket ID")
	flags.StringVar(&cfg.Layout, "layout", "flat-v1", "Bucket layout (flat-v1 or rooted-v1)")
	flags.StringVar(&cfg.Encryption, "encryption", "", "Set e2ee for an end-to-end encrypted Bucket (flat-v1 only); omit for ordinary UnixFS")
	for _, name := range []string{"data", "token-file", "bucket"} {
		_ = serve.MarkFlagRequired(name)
	}
	command.AddCommand(serve)
	rootCmd.AddCommand(command)
}
