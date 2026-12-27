package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestListenEventsMapsConfigEvents(t *testing.T) {
	cases := []struct {
		name    string
		on      []string
		comment bool
		want    []string
	}{
		{"updated", []string{EventUpdated}, false, []string{evHeadChanged, evCheckSuite}},
		{"checks", []string{EventChecksFailed}, false, []string{evHeadChanged, evCheckSuite}},
		{"review", []string{EventReviewComment}, false, []string{evReviewSubmitted}},
		{"review with comments", []string{EventReviewComment}, true, []string{evReviewSubmitted, evCommentCreated}},
		{"command", []string{EventCommand}, true, []string{evReviewSubmitted, evCommentCreated}},
		{"issues and push have no stream", []string{EventIssueOpened, EventIssueLabeled, EventIssueCommand, EventPush, EventOpened}, true, nil},
	}
	for _, c := range cases {
		if got := listenEvents(c.on, c.comment); !slices.Equal(got, c.want) {
			t.Errorf("%s: listenEvents(%v, %v) = %v, want %v", c.name, c.on, c.comment, got, c.want)
		}
	}
}

// fakeGH puts a gh script on PATH and returns its directory.
func fakeGH(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

func TestPollReturnsListenTargets(t *testing.T) {
	fakeGH(t, `case "$1 $2" in
  "pr list") printf '%s\n' '[{"number":7,"headRefOid":"abc","author":{"login":"me"}}]' ;;
  *) exit 1 ;;
esac`)
	w, _ := newTestWatcher(t)
	w.cfg.Repos = []RepoConfig{{Repo: "o/r", Workflow: "review-pr", On: []string{EventReviewComment}}}
	w.commentEvent = true

	targets, err := w.poll()
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 {
		t.Fatalf("poll returned %d targets, want 1", len(targets))
	}
	if targets[0].url != "https://github.com/o/r/pull/7" {
		t.Errorf("target url = %q", targets[0].url)
	}
	if want := []string{evReviewSubmitted, evCommentCreated}; !slices.Equal(targets[0].events, want) {
		t.Errorf("target events = %v, want %v", targets[0].events, want)
	}
}

func TestWaitEvent(t *testing.T) {
	fakeGH(t, `case "$1 $2" in
  "event listen") printf '%s\n' '{"type":"com.github.pull_request.review.submitted.v1"}' ;;
  *) exit 1 ;;
esac`)
	w, _ := newTestWatcher(t)
	targets := []listenTarget{{url: "https://github.com/o/r/pull/7", events: []string{evReviewSubmitted}}}

	if !w.waitEvent(targets, 5*time.Second) {
		t.Fatal("waitEvent missed the event gh printed")
	}
}

func TestWaitEventReportsUnavailableStream(t *testing.T) {
	fakeGH(t, `echo "Event subscriptions are not enabled for this account" >&2
exit 1`)
	w, _ := newTestWatcher(t)
	targets := []listenTarget{{url: "https://github.com/o/r/pull/7", events: []string{evReviewSubmitted}}}

	if w.waitEvent(targets, 5*time.Second) {
		t.Fatal("waitEvent reported an event from a gh that failed")
	}
}
