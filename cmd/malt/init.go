package main

import (
	"fmt"
	"os"

	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/internal/keyring"
	localruntime "github.com/dewebprotocol/malt-client/internal/runtime"
	"github.com/spf13/cobra"
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Create local runtime configuration",
	Args:  cobra.NoArgs,
	RunE: func(*cobra.Command, []string) error {
		path, err := runtimeConfigPath()
		if err != nil {
			return err
		}
		cfg, err := clientconfig.Load(path)
		if err != nil {
			return err
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err := clientconfig.Write(path, cfg); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := installGlobalIgnore(cfg, path, false); err != nil {
			return err
		}
		if _, err := keyring.Create(cfg.Backup.KeyringPath); err != nil {
			return err
		}
		fmt.Printf("Initialized MALT local runtime config: %s\n", path)
		fmt.Printf("Global ignore rules: %s\n", cfg.Workspace.Ignore.GlobalFile)
		fmt.Printf("Initialized encrypted backup keyring: %s\n", cfg.Backup.KeyringPath)
		return nil
	},
}

func init() { rootCmd.AddCommand(initCmd) }

func installGlobalIgnore(cfg *clientconfig.Config, configPath string, reset bool) error {
	if err := localruntime.ValidateGlobalIgnorePath(configPath, cfg); err != nil {
		return err
	}
	return clientconfig.InstallIgnoreDefaults(cfg.Workspace.Ignore.GlobalFile, reset)
}
