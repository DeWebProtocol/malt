// Package policy selects local workspace operations. It has no access to
// files, credentials, network I/O, branch state or trusted roots.
package policy

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// ErrForbidden identifies an operation excluded by a device's workspace policy.
var ErrForbidden = errors.New("operation prohibited by local workspace policy")

const (
	SyncDrive = "sync-drive"
	Backup    = "backup"
	GitLike   = "git-like"
	Mirror    = "mirror"
)

// Options is a partial overlay. Empty fields inherit from the previous layer.
type Options struct {
	Commit   string `json:"commit,omitempty"`
	Push     string `json:"push,omitempty"`
	Fetch    string `json:"fetch,omitempty"`
	Pull     string `json:"pull,omitempty"`
	Merge    string `json:"merge,omitempty"`
	Conflict string `json:"conflict,omitempty"`
	Offline  string `json:"offline,omitempty"`
	Debounce string `json:"debounce,omitempty"`
	Interval string `json:"interval,omitempty"`
}

type Definition struct {
	Base string `json:"base"`
	Options
}

type Catalog struct {
	Defaults Options               `json:"defaults,omitzero"`
	Profiles map[string]Definition `json:"profiles,omitempty"`
}

type Profile struct {
	Enabled bool   `json:"enabled"`
	Name    string `json:"name"`
	Options
}

func builtin(name string) (Options, bool) {
	switch name {
	case SyncDrive:
		return Options{Commit: "on-stable", Push: "on-commit", Fetch: "subscribe", Pull: "auto", Merge: "auto", Conflict: "merge", Offline: "coalesce", Interval: "30s"}, true
	case Backup:
		return Options{Commit: "scheduled", Push: "on-commit", Fetch: "on-publish", Pull: "never", Merge: "preserve", Conflict: "notify", Offline: "coalesce", Interval: "24h"}, true
	case GitLike:
		return Options{Commit: "manual", Push: "manual", Fetch: "manual", Pull: "manual", Merge: "preserve", Conflict: "notify", Offline: "freeze", Interval: "30s"}, true
	case Mirror:
		return Options{Commit: "never", Push: "never", Fetch: "subscribe", Pull: "auto", Merge: "preserve", Conflict: "notify", Offline: "coalesce", Interval: "30s"}, true
	}
	return Options{}, false
}

func (o *Options) overlay(next Options) {
	if next.Commit != "" {
		o.Commit = next.Commit
	}
	if next.Push != "" {
		o.Push = next.Push
	}
	if next.Fetch != "" {
		o.Fetch = next.Fetch
	}
	if next.Pull != "" {
		o.Pull = next.Pull
	}
	if next.Merge != "" {
		o.Merge = next.Merge
	}
	if next.Conflict != "" {
		o.Conflict = next.Conflict
	}
	if next.Offline != "" {
		o.Offline = next.Offline
	}
	if next.Debounce != "" {
		o.Debounce = next.Debounce
	}
	if next.Interval != "" {
		o.Interval = next.Interval
	}
}

var validName = regexp.MustCompile("^[a-z][a-z0-9-]{0,62}$")

func (o Options) Validate() error {
	for _, field := range []struct {
		name, value string
		choices     []string
	}{
		{"commit", o.Commit, []string{"manual", "scheduled", "on-stable", "never"}},
		{"push", o.Push, []string{"manual", "on-commit", "never"}},
		{"fetch", o.Fetch, []string{"manual", "on-publish", "poll", "subscribe"}},
		{"pull", o.Pull, []string{"never", "manual", "auto"}},
		{"merge", o.Merge, []string{"auto", "preserve"}},
		{"conflict", o.Conflict, []string{"notify", "merge"}},
		{"offline", o.Offline, []string{"coalesce", "freeze"}},
	} {
		if field.value != "" && !slices.Contains(field.choices, field.value) {
			return fmt.Errorf("invalid %s policy %q", field.name, field.value)
		}
	}
	if o.Debounce != "" {
		if d, err := time.ParseDuration(o.Debounce); err != nil || d < 0 {
			return fmt.Errorf("invalid debounce %q", o.Debounce)
		}
	}
	if o.Interval != "" {
		if d, err := time.ParseDuration(o.Interval); err != nil || d < 5*time.Second {
			return fmt.Errorf("workspace interval must be at least 5s")
		}
	}
	return nil
}

func (c Catalog) Validate() error {
	if err := c.Defaults.Validate(); err != nil {
		return err
	}
	for name := range c.Profiles {
		if _, err := c.Resolve(name, Options{}); err != nil {
			return err
		}
	}
	return nil
}

// Resolve uses a single explicit built-in base for each named profile.
// Changing a global preference cannot turn a mirror into a publisher.
func (c Catalog) Resolve(name string, overrides Options) (Profile, error) {
	if !validName.MatchString(name) {
		return Profile{}, fmt.Errorf("invalid workspace profile %q", name)
	}
	base := name
	def, custom := c.Profiles[name]
	if custom {
		if _, exists := builtin(name); exists {
			return Profile{}, fmt.Errorf("profile %q is built in", name)
		}
		base = def.Base
	}
	opts, ok := builtin(base)
	if !ok {
		return Profile{}, fmt.Errorf("unknown workspace profile %q (base %q)", name, base)
	}
	opts.overlay(c.Defaults)
	opts.overlay(def.Options)
	opts.overlay(overrides)
	if err := opts.Validate(); err != nil {
		return Profile{}, fmt.Errorf("profile %q: %w", name, err)
	}
	p := Profile{Name: name, Options: opts}
	if (opts.Commit == "never") != (opts.Push == "never") || base == Mirror && opts.Commit != "never" {
		return Profile{}, fmt.Errorf("read-only profiles require both commit and push set to never")
	}
	if opts.Pull == "auto" && !p.Observes() {
		return Profile{}, fmt.Errorf("automatic pull requires poll or subscribe")
	}
	if opts.Pull == "never" && opts.Merge == "auto" && p.CanPublish() {
		return Profile{}, fmt.Errorf("one-way publication requires merge=preserve")
	}
	if opts.Commit == "scheduled" && opts.Pull == "auto" {
		return Profile{}, fmt.Errorf("scheduled publication requires manual or disabled pull")
	}
	if opts.Commit == "manual" && opts.Push == "on-commit" {
		return Profile{}, fmt.Errorf("manual commit requires explicit push")
	}
	if opts.Push == "manual" && opts.Pull == "auto" && opts.Commit != "manual" {
		return Profile{}, fmt.Errorf("automatic local commits with manual push require manual or disabled pull")
	}
	return p, nil
}

// Period returns the polling or scheduling interval of a resolved profile.
func (p Profile) Period() time.Duration {
	d, _ := time.ParseDuration(p.Interval)
	return d
}

func (p Profile) CanPublish() bool {
	return p.Commit != "" && p.Commit != "never" && p.Push != "" && p.Push != "never"
}
func (p Profile) Observes() bool     { return p.Fetch == "subscribe" || p.Fetch == "poll" }
func (p Profile) WatchesFiles() bool { return p.Commit == "on-stable" }
func (p Profile) Automatic() bool    { return p.Observes() || p.WatchesFiles() || p.Commit == "scheduled" }

// Action is a high-level operation for the application to perform under
// its workspace lease. Manual API calls are separate from background events.
type Action string

const (
	Idle    Action = "idle"
	Fetch   Action = "fetch"
	Pull    Action = "pull"
	Commit  Action = "commit"
	Publish Action = "publish"
	Sync    Action = "sync"
)

// Event coalesces local and remote wakeups. TrackingOnly allows discovery
// while mutating operations are in backoff.
type Event struct {
	Timer, Local, Remote, TrackingOnly bool
}

// Decide handles one coalesced scheduler event. Remote-only notifications
// must not turn a timed backup into an unscheduled publication.
func (p Profile) Decide(event Event) Action {
	due, local, remote := event.Timer, event.Local, event.Remote
	if event.TrackingOnly {
		if p.Observes() {
			return Fetch
		}
		return Idle
	}
	publish := p.Commit == "scheduled" && due || p.WatchesFiles() && (due || local || remote && p.Pull == "auto")
	observe := p.Observes() && (due || remote)
	if publish {
		if p.Push == "manual" {
			return Commit
		}
		if p.Pull == "auto" {
			return Sync
		}
		return Publish
	}
	if observe {
		if p.Pull == "auto" {
			return Pull
		}
		return Fetch
	}
	return Idle
}
