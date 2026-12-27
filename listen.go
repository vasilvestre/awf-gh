package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Event Streams types (gh 2.105, preview). Issue and push events have no
// stream: the poll still sees them.
const (
	evReviewSubmitted = "com.github.pull_request.review.submitted.v1"
	evCommentCreated  = "com.github.pull_request.comment.created.v1"
	evHeadChanged     = "com.github.pull_request.head.changed.v1"
	evCheckSuite      = "com.github.pull_request.check_suite.status.changed.v1"
)

// listenTarget is one open pull request to wait on: its URL and the stream
// types its repository watches.
type listenTarget struct {
	url    string
	events []string
}

// listenEvents maps the events a repository watches to the stream types that
// announce them. An event with no stream type (pr-opened, issues, push) waits
// for the poll. comment is false on a gh older than 2.108, which rejects the
// whole subscription when one type is unknown.
func listenEvents(on []string, comment bool) []string {
	var evs []string
	if slices.Contains(on, EventUpdated) || slices.Contains(on, EventChecksFailed) {
		evs = append(evs, evHeadChanged, evCheckSuite)
	}
	if slices.Contains(on, EventReviewComment) || slices.Contains(on, EventCommand) {
		evs = append(evs, evReviewSubmitted)
		if comment {
			evs = append(evs, evCommentCreated)
		}
	}
	return evs
}

// ghHasCommentEvent reports whether this gh knows the pull request comment
// event. An older gh rejects the subscription, so the event is left out and
// the poll catches the comment.
func ghHasCommentEvent() bool {
	out, err := exec.Command("gh", "event", "listen", "--help").Output()
	return err == nil && strings.Contains(string(out), "comment.created.v1")
}

// listen polls, then waits for a pull request event before polling again. The
// timer tick stays the net: a machine without Event Streams sleeps the interval
// and polls, exactly like the tick does.
func (w *watcher) listen(interval time.Duration) error {
	w.commentEvent = ghHasCommentEvent()
	for {
		targets, err := w.poll()
		if err != nil {
			fmt.Fprintf(os.Stderr, "awf-gh: %v\n", err)
		}
		if w.dryRun || len(targets) == 0 {
			time.Sleep(interval)
			continue
		}
		start := time.Now()
		if !w.waitEvent(targets, interval) {
			if left := interval - time.Since(start); left > 0 {
				time.Sleep(left)
			}
		}
	}
}

// waitEvent runs one gh event listen per target and returns when the first
// event arrives. It reports whether one did; with none it returns once every
// listener has failed or timed out.
//
// shortcut: one subscription per open pull request, and an account holds a
// limited number; add a cap if a watcher ever sees more than a few dozen.
func (w *watcher) waitEvent(targets []listenTarget, timeout time.Duration) bool {
	type result struct {
		event bool
		why   string
	}
	ch := make(chan result, len(targets))
	var cmds []*exec.Cmd
	for _, t := range targets {
		cmd := exec.Command("gh", "event", "listen",
			"--resource", t.url,
			"--event", strings.Join(t.events, ","),
			"--timeout", timeout.String())
		var errb bytes.Buffer
		cmd.Stderr = &errb
		out, err := cmd.StdoutPipe()
		if err != nil {
			fmt.Fprintf(os.Stderr, "awf-gh: %s: %v\n", t.url, err)
			continue
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "awf-gh: %s: %v\n", t.url, err)
			continue
		}
		cmds = append(cmds, cmd)
		go func(c *exec.Cmd, r io.Reader, e *bytes.Buffer) {
			line, _ := bufio.NewReader(r).ReadString('\n')
			_ = c.Wait()
			ok := strings.TrimSpace(line) != ""
			why := ""
			if !ok && c.ProcessState != nil {
				// Exit 8 is the timeout: the listener worked, nothing happened.
				if code := c.ProcessState.ExitCode(); code != 0 && code != 8 {
					why = strings.TrimSpace(e.String())
				}
			}
			ch <- result{event: ok, why: why}
		}(cmd, out, &errb)
	}
	got, why := false, ""
	for range cmds {
		r := <-ch
		if r.event {
			got = true
			break
		}
		if why == "" {
			why = r.why
		}
	}
	for _, c := range cmds {
		if c.Process != nil {
			_ = c.Process.Kill()
		}
	}
	if !got && why != "" {
		if line, _, _ := strings.Cut(why, "\n"); line != "" {
			fmt.Fprintf(os.Stderr, "awf-gh: event stream: %s\n", line)
		}
	}
	return got
}
