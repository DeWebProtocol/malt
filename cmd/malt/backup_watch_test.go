package main

import (
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/policy"
	"github.com/dewebprotocol/malt-client/workspace"
)

func TestWatchWakeRespectsFailureBackoff(t *testing.T) {
	now := time.Now()
	attempt := scheduledAttempt{next: now.Add(time.Minute)}
	if attempt.due(now) {
		t.Fatal("one-way backup interval was ignored")
	}
	attempt.remoteChanged = true
	if !attempt.due(now) {
		t.Fatal("remote change did not shorten polling interval")
	}
	attempt.failed = true
	if attempt.due(now) {
		t.Fatal("remote change bypassed failure backoff")
	}
	attempt.profile, _ = (policy.Catalog{}).Resolve(policy.SyncDrive, policy.Options{})
	attempt.nextRefresh = now.Add(time.Minute)
	if !attempt.refreshDue(now) {
		t.Fatal("backoff blocked a read-only ref notification")
	}
	attempt.remoteChanged = false
	if attempt.refreshDue(now) || !attempt.refreshDue(attempt.nextRefresh) {
		t.Fatal("ref refresh timer ignored")
	}
	attempt.failed = false
	attempt.watch = workspace.NewWatch("docs", []string{t.TempDir()})
	defer attempt.watch.Close()
	if !attempt.due(now) {
		t.Fatal("dirty watch did not wake scheduler")
	}
	attempt.failed = true
	if attempt.due(now) || !attempt.due(attempt.next) {
		t.Fatal("watch ignored failure backoff")
	}
}
