package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var errNoState = errors.New("state file does not exist")

// state is an append-only set of dedup keys. One line per dispatched event,
// which doubles as an audit trail. A `cancel:` line holds an execution id the
// exec sidecar could not store, for the next pass to cancel. An `exec:` line
// holds `<key>:<id>`: the id awf accepted for one execution slot, written
// alongside the sidecar so the run stays cancellable when the sidecar cannot be
// read or written.
//
// shortcut: keys are never pruned, the file grows by a line per PR event.
// Rotate it by hand when it reaches a few thousand lines.
type state struct {
	path string
	seen map[string]struct{}
	// lines is the file's line order, so rewriting the log keeps it.
	lines []string
	// exec is the `exec:` lines replayed in append order, so the last id of a
	// slot is the run a newer dispatch supersedes.
	exec map[string][]string
	// lines keeps the log's append order so a rewrite preserves the replay.
	lines []string
}

func loadState(path string) (*state, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", path, errNoState)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st := &state{path: path, seen: map[string]struct{}{}, exec: map[string][]string{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if _, ok := st.seen[line]; !ok {
			st.lines = append(st.lines, line)
		}
		st.seen[line] = struct{}{}
		st.lines = append(st.lines, line)
		if key, id, ok := parseExec(line); ok {
			st.exec[key] = append(st.exec[key], id)
		}
	}
	return st, sc.Err()
}

func newState(path string) *state {
	return &state{path: path, seen: map[string]struct{}{}, exec: map[string][]string{}}
}

func (s *state) has(key string) bool {
	_, ok := s.seen[key]
	return ok
}

// remember marks a key in memory only. Dry runs use it to stay meaningful.
func (s *state) remember(key string) {
	s.seen[key] = struct{}{}
}

func (s *state) add(key string) error {
	if s.has(key) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := fmt.Fprintln(f, key); err != nil {
		return err
	}
	s.seen[key] = struct{}{}
	s.lines = append(s.lines, key)
	return nil
}

const execPrefix = "exec:"

// addExec appends the id awf accepted for one execution slot to the log. The
// log is the durable copy: an append only adds a line, while the sidecar is a
// rename that can fail or be unreadable. An id is never appended twice.
func (s *state) addExec(key, id string) error {
	line := execPrefix + key + ":" + id
	if s.has(line) {
		return nil
	}
	if err := s.add(line); err != nil {
		return err
	}
	s.exec[key] = append(s.exec[key], id)
	return nil
}

// lastExec is the last id the log holds for a slot, or "". A newer dispatch
// supersedes it even when the sidecar could not record it.
func (s *state) lastExec(key string) string {
	ids := s.exec[key]
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1]
}

// lastExecs is the log's view of every slot: the last id accepted for each. It
// rebuilds a sidecar whose content cannot be parsed.
func (s *state) lastExecs() map[string][]string {
	out := make(map[string][]string, len(s.exec))
	for key, ids := range s.exec {
		if n := len(ids); n > 0 {
			out[key] = []string{ids[n-1]}
		}
	}
	return out
}

// dropExec forgets one replayed id. forget rewrites the log without the line;
// this keeps the replay in step within the same process.
func (s *state) dropExec(key, id string) {
	ids := s.exec[key]
	for i, x := range ids {
		if x == id {
			s.exec[key] = append(ids[:i:i], ids[i+1:]...)
			break
		}
	}
	if len(s.exec[key]) == 0 {
		delete(s.exec, key)
	}
}

// parseExec reads an exec: line. A slot key holds `#` and no `:`, so the last
// colon separates it from the id.
func parseExec(line string) (key, id string, ok bool) {
	rest, ok := strings.CutPrefix(line, execPrefix)
	if !ok {
		return "", "", false
	}
	i := strings.LastIndexByte(rest, ':')
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// errCorruptExec marks a sidecar that cannot be parsed. Its entries are lost
// anyway, so the caller may rebuild it; any other read error leaves a file that
// may still hold every other pull request's ids, which must not be overwritten.
var errCorruptExec = errors.New("corrupt exec map")

// execPath is the mutable sidecar of the append-only log. The seen set cannot
// hold these: an entry is replaced on every dispatch. Each slot lists the
// execution ids still waiting to be cancelled, so a failed cancel is retried and
// a fresh id is always stored. The key carries the workflow and the run kind.
func (s *state) execPath() string { return s.path + ".exec" }

// loadExec returns the stored executions. A missing file is an empty map: the
// first dispatch creates it.
func (s *state) loadExec() (map[string][]string, error) {
	execs := map[string][]string{}
	body, err := os.ReadFile(s.execPath())
	if errors.Is(err, os.ErrNotExist) {
		return execs, nil
	}
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return execs, nil
	}
	if err := json.Unmarshal(body, &execs); err != nil {
		return nil, fmt.Errorf("%s: %w: %v", s.execPath(), errCorruptExec, err)
	}
	// A file holding "null" unmarshals to a nil map with no error; writing to
	// it would panic on every pass.
	if execs == nil {
		execs = map[string][]string{}
	}
	return execs, nil
}

func (s *state) saveExec(execs map[string][]string) error {
	body, err := json.Marshal(execs)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	// Temp file then rename, like forget: a crash mid-write must not leave
	// invalid JSON that makes every later load fail. CreateTemp opens a fresh
	// name with O_EXCL, so a symlink planted at a fixed path cannot point the
	// write at another file.
	f, err := os.CreateTemp(filepath.Dir(s.execPath()), filepath.Base(s.execPath())+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // gone already once the rename succeeds
	if _, err := f.Write(body); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.execPath())
}

// forget drops every key containing match and rewrites the file. The next poll
// treats those keys as new, which is how one comment gets replayed by hand.
func (s *state) forget(match string) (int, error) {
	var kept []string
	dropped := 0
	for _, key := range s.lines {
		if strings.Contains(key, match) {
			if _, ok := s.seen[key]; !ok {
				continue
			}
			delete(s.seen, key)
			if slot, id, ok := parseExec(key); ok {
				s.dropExec(slot, id)
			}
			dropped++
			continue
		}
		kept = append(kept, key)
	}
	if dropped == 0 {
		return 0, nil
	}
	body := strings.Join(kept, "\n")
	if body != "" {
		body += "\n"
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return 0, err
	}
	s.lines = kept
	return dropped, nil
}
