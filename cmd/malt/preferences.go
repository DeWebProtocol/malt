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

func init() {
	resolve := &cobra.Command{
		Use: "resolve-name <handle/slug>", Short: "Look up a Gateway-local name without changing the configured Bucket", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			gateway, err := gatewayClient()
			if err != nil {
				return err
			}
			expected, _ := cmd.Flags().GetString("expect-bucket")
			prefs, err := gateway.ResolveBucketName(cmd.Context(), args[0], expected)
			if err != nil {
				return err
			}
			printJSON(prefs)
			return nil
		},
	}
	resolve.Flags().String("expect-bucket", "", "Reject any mapping to a different Bucket ID")
	bucketCmd.AddCommand(resolve)
}
