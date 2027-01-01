package main

import "github.com/spf13/cobra"

func init() {
	bucketCmd.AddCommand(&cobra.Command{
		Use: "preferences", Short: "Show display settings for the configured Bucket", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			gateway, err := gatewayClient()
			if err != nil {
				return err
			}
			prefs, err := gateway.BucketPreferences(cmd.Context())
			if err != nil {
				return err
			}
			printJSON(prefs)
			return nil
		},
	})
}
