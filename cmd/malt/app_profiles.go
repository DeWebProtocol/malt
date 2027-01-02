package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/internal/durablefile"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/spf13/cobra"
)

var (
	profileID      = regexp.MustCompile("^[a-z][a-z0-9_-]{0,47}$")
	errProfile     = errors.New(`{"code":"INVALID_PROFILE"}`)
	errNoProfile   = errors.New(`{"code":"PROFILE_NOT_FOUND"}`)
	errPrivateFile = errors.New(`{"code":"PRIVATE_FILE_REQUIRED"}`)
	errBinding     = errors.New(`{"code":"BINDING_CHANGED"}`)
)

type appSummary struct {
	Profile     string `json:"profile"`
	Gateway     string `json:"gateway"`
	Bucket      string `json:"bucket_id"`
	Root        string `json:"root"`
	App         string `json:"app"`
	Version     string `json:"version"`
	ReleaseRoot string `json:"release_root"`
}

// Profiles are local references, never account credentials or accepted Roots.
type appProfile struct {
	appSummary
	GrantPath   string `json:"grant_path"`
	CatalogPath string `json:"catalog_path"`
}

func addConnectedApps(app *cobra.Command) {
	var profile, grant, root, catalog string
	connect := &cobra.Command{
		Use: "connect", Short: "Verify a Todo installation and remember its local Reader and catalog paths",
		Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := profilesDir()
			if err != nil {
				return err
			}
			if !profileID.MatchString(profile) || grant == "" || catalog == "" || root == "" {
				return errAppInvalid
			}
			var p appProfile
			p.Profile, p.Root = profile, root
			if p.GrantPath, err = filepath.Abs(grant); err != nil {
				return errAppInvalid
			}
			if p.CatalogPath, err = filepath.Abs(catalog); err != nil {
				return errAppInvalid
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
			defer cancel()
			if _, err = p.project(ctx, "", []string{"projects"}, true); err != nil {
				return err
			}
			if err = saveProfile(dir, p); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(p.appSummary)
		},
	}
	connect.Flags().StringVar(&profile, "profile", "default", "Local profile name")
	connect.Flags().StringVar(&grant, "grant", "", "Owner-private Reader JSON file (required)")
	connect.Flags().StringVar(&catalog, "catalog", "", "Current independently reviewed catalog.json (required)")
	connect.Flags().StringVar(&root, "root", "", "Caller-selected data Root CID (required)")
	list := &cobra.Command{Use: "list", Short: "List local connection pins without contacting any Gateway", Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := profilesDir()
			if err != nil {
				return err
			}
			rows, err := listProfiles(dir)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
		},
	}
	var remove string
	disconnect := &cobra.Command{Use: "disconnect", Short: "Forget one local connection without revoking or deleting its Reader", Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := profilesDir()
			if err != nil {
				return err
			}
			if err = removeProfile(dir, remove); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"disconnected": remove})
		},
	}
	disconnect.Flags().StringVar(&remove, "profile", "default", "Local profile name")
	app.AddCommand(connect, list, disconnect)
}

func profilesDir() (string, error) {
	config, err := runtimeConfigPath()
	if err != nil {
		return "", errProfile
	}
	return config + ".apps", nil
}

func profilePath(dir, name string) string {
	return filepath.Join(dir, "app-"+name+".json")
}

func readPrivate(path string, limit int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errPrivateFile
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errPrivateFile
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) || !privateAppFile(f, actual) {
		return nil, errPrivateFile
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errAppInvalid
	}
	return data, nil
}

func checkProfileDir(dir string) error {
	st, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return errNoProfile
	}
	if err != nil || !st.IsDir() {
		return errProfile
	}
	f, err := os.Open(dir)
	if err != nil {
		return errProfile
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) || !privateAppFile(f, actual) {
		return errProfile
	}
	return nil
}

func saveProfile(dir string, p appProfile) error {
	if !profileID.MatchString(p.Profile) || os.MkdirAll(dir, 0700) != nil || checkProfileDir(dir) != nil {
		return errProfile
	}
	tmp, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return errProfile
	}
	defer os.Remove(tmp.Name())
	if securefile.Secure(tmp.Name()) != nil || json.NewEncoder(tmp).Encode(p) != nil || tmp.Sync() != nil {
		tmp.Close()
		return errProfile
	}
	if tmp.Close() != nil {
		return errProfile
	}
	// Publish a complete reference without replacing a concurrent connection.
	path := profilePath(dir, p.Profile)
	if err = os.Link(tmp.Name(), path); errors.Is(err, os.ErrExist) {
		return errors.New(`{"code":"PROFILE_EXISTS"}`)
	}
	if err != nil || durablefile.SyncParent(path) != nil {
		return errProfile
	}
	return nil
}

func loadProfile(dir, name string) (appProfile, error) {
	if !profileID.MatchString(name) {
		return appProfile{}, errProfile
	}
	if err := checkProfileDir(dir); err != nil {
		return appProfile{}, err
	}
	path := profilePath(dir, name)
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return appProfile{}, errNoProfile
	}
	var p appProfile
	data, err := readPrivate(path, 32<<10)
	if err != nil || strictjson.Decode(data, &p) != nil || p.Profile != name || p.Gateway == "" || !bucketPattern.MatchString(p.Bucket) || p.App != "studio.todo" ||
		p.Root == "" || p.ReleaseRoot == "" || p.Version == "" || !filepath.IsAbs(p.GrantPath) || !filepath.IsAbs(p.CatalogPath) {
		return appProfile{}, errProfile
	}
	return p, nil
}

func listProfiles(dir string) ([]appSummary, error) {
	rows := []appSummary{}
	if err := checkProfileDir(dir); err == errNoProfile {
		return rows, nil
	} else if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, errProfile
	}
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), "app-")
		if !ok || !strings.HasSuffix(name, ".json") {
			continue
		}
		p, err := loadProfile(dir, strings.TrimSuffix(name, ".json"))
		if err != nil {
			return nil, err
		}
		rows = append(rows, p.appSummary)
	}
	return rows, nil
}

func removeProfile(dir, name string) error {
	if !profileID.MatchString(name) {
		return errProfile
	}
	if err := checkProfileDir(dir); err != nil {
		return err
	}
	path := profilePath(dir, name)
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return errNoProfile
	}
	if err != nil || !st.Mode().IsRegular() || os.Remove(path) != nil || durablefile.SyncParent(path) != nil {
		return errProfile
	}
	return nil
}
