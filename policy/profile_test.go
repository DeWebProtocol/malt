package policy

import (
	"testing"
	"time"
)

func TestProfileActions(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		options                        Options
		timer, local, remote, tracking Action
	}{
		{SyncDrive, Options{}, Sync, Sync, Sync, Fetch},
		{Backup, Options{}, Publish, Idle, Idle, Idle},
		{GitLike, Options{}, Idle, Idle, Idle, Idle},
		{Mirror, Options{}, Pull, Idle, Pull, Fetch},
		{Backup, Options{Fetch: "subscribe"}, Publish, Idle, Fetch, Fetch},
		{GitLike, Options{Fetch: "poll"}, Fetch, Idle, Fetch, Fetch},
		{SyncDrive, Options{Pull: "manual", Push: "manual"}, Commit, Commit, Fetch, Fetch},
	} {
		p, err := (Catalog{}).Resolve(tc.name, tc.options)
		if err != nil {
			t.Fatal(err)
		}
		for e, want := range map[Event]Action{
			{}: Idle, {Timer: true}: tc.timer, {Remote: true}: tc.remote,
			{Local: true}: tc.local, {Timer: true, Local: true, Remote: true}: tc.timer,
			{TrackingOnly: true, Local: true, Timer: true}: tc.tracking,
		} {
			if got := p.Decide(e); got != want {
				t.Errorf("%+v event %+v got %s want %s", p, e, got, want)
			}
		}
		if p.Automatic() != (tc.timer != Idle) || p.CanPublish() == (tc.name == Mirror) {
			t.Errorf("wrong automation or permissions for %+v", p)
		}
	}
}

func TestProfileLayersAndValidation(t *testing.T) {
	c := Catalog{Defaults: Options{Interval: "10m", Debounce: "5s"}, Profiles: map[string]Definition{
		"photos": {Base: Backup, Options: Options{Interval: "1h", Offline: "freeze"}},
	}}
	p, err := c.Resolve("photos", Options{Debounce: "7s"})
	if err != nil || p.Period() != time.Hour || p.Debounce != "7s" || p.Offline != "freeze" || p.Pull != "never" || p.Merge != "preserve" {
		t.Fatalf("unexpected profile %+v (%v)", p, err)
	}
	for _, tc := range []struct {
		name string
		o    Options
	}{
		{"unknown", Options{}}, {"", Options{}},
		{SyncDrive, Options{Commit: "sometimes"}}, {SyncDrive, Options{Fetch: "manual"}},
		{SyncDrive, Options{Commit: "never"}}, {SyncDrive, Options{Commit: "scheduled"}},
		{GitLike, Options{Push: "on-commit"}}, {Mirror, Options{Commit: "manual", Push: "manual"}},
		{Backup, Options{Merge: "auto"}}, {Backup, Options{Interval: "1s"}}, {SyncDrive, Options{Debounce: "-1s"}},
	} {
		if _, err := c.Resolve(tc.name, tc.o); err == nil {
			t.Errorf("invalid profile %+v accepted", tc)
		}
	}
	for _, name := range []string{"../x", SyncDrive, "Mixed Case"} {
		if err := (Catalog{Profiles: map[string]Definition{name: {Base: GitLike}}}).Validate(); err == nil {
			t.Errorf("accepted name %q", name)
		}
	}
}
