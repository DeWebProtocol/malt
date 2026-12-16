package main

import (
	"encoding/json"

	localruntime "github.com/dewebprotocol/malt-client/internal/runtime"
	"github.com/spf13/cobra"
)

var signingKeyCmd = &cobra.Command{
	Use:   "signing-key",
	Short: "Show the public commit signing key used for new Bucket pushes",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := loadRuntimeConfig()
		if err != nil {
			return err
		}
		key, err := localruntime.CurrentSigningKey(cfg)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(key)
	},
}

func init() { rootCmd.AddCommand(signingKeyCmd) }
