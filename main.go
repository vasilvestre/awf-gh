// Command awf-gh turns open pull requests into awf workflow executions.
//
// It polls gh, derives a few events, and POSTs to a running `awf serve`.
// One-shot by design: pair it with a systemd timer or ztick. With --listen it
// keeps running and waits for pull request events between passes.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "awf-gh:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		cfgPath  = flag.String("config", defaultConfigPath(), "path to config.yaml")
		dryRun   = flag.Bool("dry-run", false, "print what would be dispatched, record nothing")
		seed     = flag.Bool("seed", false, "record the current PRs as seen without dispatching (first run)")
		forget   = flag.String("forget", "", "drop recorded keys containing this text (a comment id, or repo#number), then exit")
		listen   = flag.Bool("listen", false, "keep running: poll, then wait for a pull request event before polling again")
		interval = flag.Duration("interval", 15*time.Minute, "with -listen, the longest wait between two polls")
	)
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}

	st, err := loadState(cfg.StatePath)
	if *forget != "" {
		// Forgetting a whole repo#number also drops the "seen" marker, and a PR
		// seen for the first time only fires pr-opened. Forget the comment id.
		switch {
		case errors.Is(err, errNoState):
			return fmt.Errorf("%w: nothing to forget in %s", err, cfg.StatePath)
		case err != nil:
			return err
		}
		n, err := st.forget(*forget)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no key matches %q in %s", *forget, cfg.StatePath)
		}
		fmt.Printf("forgot %d key(s) matching %q, the next run replays them\n", n, *forget)
		return nil
	}
	switch {
	case *seed:
		// Seeding reports the full picture, so it starts from an empty set.
		st = newState(cfg.StatePath)
	case errors.Is(err, errNoState):
		if !*dryRun {
			return fmt.Errorf("%w; run once with --seed to skip the existing backlog", err)
		}
		// A dry run has nothing recorded yet, so it reports the backlog.
		st = newState(cfg.StatePath)
	case err != nil:
		return err
	}

	w := &watcher{
		cfg:    cfg,
		state:  st,
		client: newHTTPClient(),
		dryRun: *dryRun,
		seed:   *seed,
	}
	if *listen {
		return w.listen(*interval)
	}
	_, err = w.poll()
	return err
}

type watcher struct {
	cfg          *Config
	state        *state
	client       httpDoer
	dryRun       bool
	seed         bool
	commentEvent bool // set by listen: this gh knows comment.created.v1
	dispatched   int
	running      int // executions in flight on awf when this pass started
}

// atCap reports whether this pass may not dispatch another run: max_per_run
// bounds one pass, max_running bounds the sum of in-flight runs across passes
// (a run that outlives the tick would otherwise stack with the next passes).
func (w *watcher) atCap() bool {
	if w.dispatched >= w.cfg.MaxPerRun {
		return true
	}
	return w.cfg.MaxRunning > 0 && w.running+w.dispatched >= w.cfg.MaxRunning
}

func (w *watcher) capReached() {
	fmt.Fprintf(os.Stderr, "awf-gh: cap reached (max_per_run=%d, max_running=%d), the rest waits for the next run\n",
		w.cfg.MaxPerRun, w.cfg.MaxRunning)
}

// poll runs one pass and returns the open pull requests it saw, so listen can
// wait for their events without listing them twice.
func (w *watcher) poll() ([]listenTarget, error) {
	var targets []listenTarget
	if !w.dryRun {
		w.drainCancels()
	}
	if w.cfg.MaxRunning > 0 && !w.dryRun && !w.seed {
		n, err := countRunning(w.client, w.cfg)
		if err != nil {
			// Without the count a dispatch could overshoot the cap, so the pass
			// waits for the next tick.
			return nil, fmt.Errorf("running executions: %w", err)
		}
		w.running = n
	}
	for _, rc := range w.cfg.Repos {
		if slices.Contains(rc.On, EventPush) {
			sha, err := headSHA(rc.Repo)
			if err != nil {
				fmt.Fprintf(os.Stderr, "awf-gh: %s: %v\n", rc.Repo, err)
			} else {
				stop, err := w.handlePush(rc, sha)
				if err != nil {
					return targets, err
				}
				if stop {
					w.capReached()
					return targets, nil
				}
			}
		}
		prs, err := listPRs(rc.Repo)
		if err != nil {
			// One broken repo must not stop the others.
			fmt.Fprintf(os.Stderr, "awf-gh: %s: %v\n", rc.Repo, err)
			continue
		}
		evs := listenEvents(rc.On, w.commentEvent)
		for _, p := range prs {
			if p.IsDraft || rc.ignores(p.Author.Login) || !rc.allows(p.Author.Login) {
				continue
			}
			if len(evs) > 0 {
				targets = append(targets, listenTarget{
					url:    fmt.Sprintf("https://github.com/%s/pull/%d", rc.Repo, p.Number),
					events: evs,
				})
			}
			// Inline review comments never appear in `gh pr list`, and they cost
			// one call per pull request, so they are fetched only where a review
			// exists and nothing else already needs an answer.
			if slices.Contains(rc.On, EventReviewComment) && len(p.Reviews) > 0 && !p.answerable() {
				cs, err := inlineComments(rc.Repo, p.Number)
				if err != nil {
					fmt.Fprintf(os.Stderr, "awf-gh: %s#%d inline comments: %v\n", rc.Repo, p.Number, err)
				}
				p.Inline = cs
			}
			stop, err := w.handle(rc, p)
			if err != nil {
				return targets, err
			}
			if stop {
				w.capReached()
				return targets, nil
			}
		}
		if !slices.Contains(rc.On, EventIssueOpened) && !slices.Contains(rc.On, EventIssueLabeled) && !slices.Contains(rc.On, EventIssueCommand) {
			continue
		}
		issues, err := listIssues(rc.Repo)
		if err != nil {
			fmt.Fprintf(os.Stderr, "awf-gh: %s: %v\n", rc.Repo, err)
			continue
		}
		for _, iss := range issues {
			stop, err := w.handleIssue(rc, iss)
			if err != nil {
				return targets, err
			}
			if stop {
				w.capReached()
				return targets, nil
			}
		}
	}
	return targets, nil
}

// cancelPrefix marks a seen line that holds an execution id rather than an
// event key: awf accepted the run but the sidecar could not store it and the
// cancel failed too, so the next pass stops it before it polls.
const cancelPrefix = "cancel:"

// drainCancels stops the runs an earlier pass accepted but could not store or
// cancel. A cancel is idempotent, so a failed prune only repeats itself.
func (w *watcher) drainCancels() {
	var pending []string
	for key := range w.state.seen {
		if id, ok := strings.CutPrefix(key, cancelPrefix); ok {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		return
	}
	slices.Sort(pending)
	for _, id := range pending {
		if err := cancel(w.client, w.cfg, id); err != nil {
			// Keep every id: the next pass retries them.
			fmt.Fprintf(os.Stderr, "awf-gh: cancel %s: %v\n", id, err)
			return
		}
	}
	if _, err := w.state.forget(cancelPrefix); err != nil {
		fmt.Fprintf(os.Stderr, "awf-gh: defer cancel: %v\n", err)
	}
}

// handlePush fires push when the default branch points at a commit never seen.
// The first pass on a repository records the current head silently, like the
// first sight of a pull request, so adding the rule starts no run. A push has
// no author and no number: the key carries the commit.
func (w *watcher) handlePush(rc RepoConfig, sha string) (bool, error) {
	key := pushKey(rc.Repo, sha)
	if w.state.has(key) {
		return false, nil
	}
	if !w.state.has(pushSeenKey(rc.Repo)) {
		if err := w.record(key); err != nil {
			return false, err
		}
		return false, w.record(pushSeenKey(rc.Repo))
	}
	if w.dryRun {
		fmt.Printf("would dispatch %s %s @%s\n", EventPush, rc.Repo, short(sha))
		w.state.remember(key)
		return false, nil
	}
	if !w.seed {
		if w.atCap() {
			return true, nil
		}
		if err := dispatchPush(w.client, w.cfg, rc, sha); err != nil {
			// Not recorded, so the next run retries it.
			fmt.Fprintf(os.Stderr, "awf-gh: %s %s @%s: %v\n", rc.Repo, EventPush, short(sha), err)
			return false, nil
		}
		fmt.Printf("dispatched %s %s @%s -> %s/%s\n", EventPush, rc.Repo, short(sha), rc.Scope, rc.Workflow)
		w.dispatched++
	}
	if err := w.record(key); err != nil {
		return false, err
	}
	return false, w.record(pushSeenKey(rc.Repo))
}

// handleIssue dispatches one issue and reports whether the per-run cap was
// hit. issue-labeled fires once per watched label, issue-opened once.
func (w *watcher) handleIssue(rc RepoConfig, iss issue) (bool, error) {
	if rc.ignores(iss.Author.Login) {
		return false, nil
	}
	type fire struct{ event, label string }
	var fires []fire
	// only_authors names who may open the issue for the other events, and who
	// may write the command for issue-command: the owner takes an issue anyone filed.
	if rc.allows(iss.Author.Login) && slices.Contains(rc.On, EventIssueOpened) {
		fires = append(fires, fire{EventIssueOpened, ""})
	}
	if rc.allows(iss.Author.Login) && slices.Contains(rc.On, EventIssueLabeled) {
		for _, lb := range iss.labels(rc.Labels) {
			fires = append(fires, fire{EventIssueLabeled, lb})
		}
	}
	if slices.Contains(rc.On, EventIssueCommand) {
		// The comment id is the label slot of the key: one dispatch per comment.
		if id, take := iss.takeID(rc); take {
			fires = append(fires, fire{EventIssueCommand, id})
		}
	}
	for _, f := range fires {
		key := issueKey(rc.Repo, iss.Number, f.event, f.label)
		if w.state.has(key) {
			continue
		}
		at := ""
		if f.label != "" {
			at = " @" + f.label
		}
		if w.dryRun {
			fmt.Printf("would dispatch %s %s#%d%s\n", f.event, rc.Repo, iss.Number, at)
			w.state.remember(key)
			continue
		}
		if !w.seed {
			if w.atCap() {
				return true, nil
			}
			if err := dispatchIssue(w.client, w.cfg, rc, iss, f.event, f.label); err != nil {
				// Not recorded, so the next run retries it.
				fmt.Fprintf(os.Stderr, "awf-gh: %s#%d %s: %v\n", rc.Repo, iss.Number, f.event, err)
				continue
			}
			fmt.Printf("dispatched %s %s#%d%s -> %s/%s\n", f.event, rc.Repo, iss.Number, at, rc.Scope, rc.Workflow)
			w.dispatched++
		}
		if err := w.record(key); err != nil {
			return false, err
		}
	}
	return false, nil
}

// handle processes one PR and reports whether the per-run cap was hit.
func (w *watcher) handle(rc RepoConfig, p pr) (bool, error) {
	firstSight := !w.state.has(seenKey(rc.Repo, p.Number))
	p.Command = p.command(rc)

	for _, ev := range p.events(rc.On) {
		key := eventKey(rc.Repo, p.Number, ev, p.ref(ev))
		if w.state.has(key) {
			continue
		}
		// A PR met for the first time only gets pr-opened. Its other events
		// are recorded silently, so they fire on the next push, not now.
		if firstSight && ev != EventOpened {
			if err := w.record(key); err != nil {
				return false, err
			}
			continue
		}
		if w.dryRun {
			fmt.Printf("would dispatch %s %s#%d @%s\n", ev, rc.Repo, p.Number, p.shown(ev))
			w.state.remember(key)
			continue
		}
		if !w.seed {
			if w.atCap() {
				return true, nil
			}
			if ev == EventCommand {
				// A command supersedes the live review. Wait for a readable
				// sidecar when the log names no run to stop: a command that
				// supersedes nothing useful can wait one pass.
				if _, lerr := w.state.loadExec(); lerr != nil && !errors.Is(lerr, errCorruptExec) &&
					w.state.lastExec(execKey(rc.Repo, p.Number, rc.Workflow, execClass(ev))) == "" {
					fmt.Fprintf(os.Stderr, "awf-gh: %s#%d %s: exec map: %v\n", rc.Repo, p.Number, ev, lerr)
					continue
				}
			}
			id, err := dispatch(w.client, w.cfg, rc, p, ev)
			if err != nil {
				// Not recorded, so the next run retries it.
				fmt.Fprintf(os.Stderr, "awf-gh: %s#%d %s: %v\n", rc.Repo, p.Number, ev, err)
				continue
			}
			if err := w.replaceExec(rc, p, ev, id); err != nil {
				// The run is stopped and the event stays unrecorded, so the
				// next pass retries it.
				return false, err
			}
			fmt.Printf("dispatched %s %s#%d @%s -> %s/%s\n", ev, rc.Repo, p.Number, p.shown(ev), rc.Scope, rc.Workflow)
			w.dispatched++
		}
		if err := w.record(key); err != nil {
			return false, err
		}
	}
	if err := w.record(seenKey(rc.Repo, p.Number)); err != nil {
		return false, err
	}
	return false, nil
}

// replaceExec stores the accepted run, then cancels the runs it supersedes. The
// id reaches disk before any cancel, so a failed write leaves the previous run
// alive instead of stopping it for an id nothing can reach. A run nothing can
// store is cancelled at once, because no later dispatch could stop it. A failed
// cancel is logged and retried on the next dispatch; the accepted id stays
// stored.
func (w *watcher) replaceExec(rc RepoConfig, p pr, event, id string) error {
	// An id-less run cannot be stored or cancelled later, so it replaces
	// nothing: keep what is stored rather than killing it for no record.
	if id == "" {
		return nil
	}
	key := execKey(rc.Repo, p.Number, rc.Workflow, execClass(event))
	// The log keeps the accepted id when the sidecar cannot be read, and names
	// the run this dispatch supersedes. It is read before the accepted id is
	// appended, so it never names the run being stored.
	logged := w.state.lastExec(key)
	execs, err := w.state.loadExec()
	if err != nil {
		fmt.Fprintf(os.Stderr, "awf-gh: %s#%d exec map: %v\n", rc.Repo, p.Number, err)
		if !errors.Is(err, errCorruptExec) {
			// An unreadable sidecar may still hold every other pull request's
			// id, so it must not be overwritten. The log can still stop the run
			// it names and hold the accepted one.
			if aerr := w.state.addExec(key, id); aerr != nil {
				return w.untracked(rc, p, id, aerr)
			}
			if logged != "" {
				if cerr := cancel(w.client, w.cfg, logged); cerr != nil {
					fmt.Fprintf(os.Stderr, "awf-gh: %s#%d cancel %s: %v\n", rc.Repo, p.Number, logged, cerr)
					if aerr := w.state.add(cancelPrefix + logged); aerr != nil {
						fmt.Fprintf(os.Stderr, "awf-gh: %s#%d defer cancel %s: %v\n", rc.Repo, p.Number, logged, aerr)
					}
				}
			}
			return nil
		}
		// A corrupt sidecar holds nothing readable: rebuild it from the log.
		execs = w.state.lastExecs()
	}
	prev := execs[key]
	if logged != "" && !slices.Contains(prev, logged) {
		prev = append(prev, logged)
	}
	execs[key] = append(prev, id)
	if err := w.state.saveExec(execs); err != nil {
		return w.untracked(rc, p, id, err)
	}
	if err := w.state.addExec(key, id); err != nil {
		// The sidecar holds the id, so the run is safe. Only the fallback for a
		// later unreadable read is lost.
		fmt.Fprintf(os.Stderr, "awf-gh: %s#%d exec log: %v\n", rc.Repo, p.Number, err)
	}
	kept := make([]string, 0, len(prev))
	for _, old := range prev {
		if old == "" {
			continue
		}
		if err := cancel(w.client, w.cfg, old); err != nil {
			// Keep it so a later dispatch retries the cancel.
			fmt.Fprintf(os.Stderr, "awf-gh: %s#%d cancel %s: %v\n", rc.Repo, p.Number, old, err)
			kept = append(kept, old)
		}
	}
	execs[key] = append(kept, id)
	if err := w.state.saveExec(execs); err != nil {
		fmt.Fprintf(os.Stderr, "awf-gh: %s#%d exec map: %v\n", rc.Repo, p.Number, err)
	}
	return nil
}

// untracked stops a run that reached no durable record, so no later dispatch
// could ever cancel it. A failed cancel is deferred through the seen log, which
// is appended to and needs no sidecar.
func (w *watcher) untracked(rc RepoConfig, p pr, id string, cause error) error {
	if cerr := cancel(w.client, w.cfg, id); cerr != nil {
		fmt.Fprintf(os.Stderr, "awf-gh: %s#%d cancel %s: %v\n", rc.Repo, p.Number, id, cerr)
		if aerr := w.state.add(cancelPrefix + id); aerr != nil {
			fmt.Fprintf(os.Stderr, "awf-gh: %s#%d defer cancel %s: %v\n", rc.Repo, p.Number, id, aerr)
		}
	}
	return fmt.Errorf("%s#%d exec state: %w", rc.Repo, p.Number, cause)
}

// execClass is the slot an event's run occupies. A commit review and a reply
// post different comments, so one never replaces the other: a push cancels the
// review of the old head and leaves the reply to its comment alive, and a new
// comment cancels the previous reply even on an unchanged head.
func execClass(event string) string {
	if event == EventReviewComment {
		return "reply"
	}
	return "review"
}

// record persists a key, or only remembers it during a dry run.
func (w *watcher) record(key string) error {
	if w.dryRun {
		w.state.remember(key)
		return nil
	}
	return w.state.add(key)
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
