package main

import (
	"encoding/json"
	"fmt"
	"time"
)

// Archiving hides finished work without deleting it: archived streams and
// tasks leave the board (Z shows them), stay in the log and in exports,
// and can be restored. Finished tasks archive themselves after a day;
// a stream archives when all its tasks are archived.

const archiveAfter = 24 * time.Hour

// SetArchived archives or restores a stream or task.
func (s *Store) SetArchived(id string, on bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.Task(id) != nil:
		s.Task(id).Archived = on
	case s.Stream(id) != nil:
		s.Stream(id).Archived = on
	default:
		return "", fmt.Errorf("no task or stream %q", id)
	}
	verb := "archived"
	if !on {
		verb = "restored"
	}
	s.logLocked("archive", id, verb)
	return verb + " " + id, s.saveLocked()
}

// autoArchive archives tasks finished more than a day ago (unless a
// worker branch still waits to be merged) and streams whose tasks are all
// archived. Returns how many it archived.
func (m *model) autoArchive() int {
	st := m.store
	n := 0
	st.mu.Lock()
	for _, t := range st.Tasks {
		if t.Archived || openStatus(t.Status) || time.Since(t.Updated) < archiveAfter {
			continue
		}
		if m.mergeTargetLocked(t) {
			continue // still needs your M M
		}
		t.Archived = true
		st.logLocked("archive", t.ID, "auto: finished "+t.Updated.Format("Jan 2"))
		n++
	}
	for _, s := range st.Streams {
		if s.Archived {
			continue
		}
		ts, all := 0, true
		for _, t := range st.Tasks {
			if t.Stream == s.ID {
				ts++
				all = all && t.Archived
			}
		}
		if ts > 0 && all {
			s.Archived = true
			st.logLocked("archive", s.ID, "auto: all tasks archived")
			n++
		}
	}
	if n > 0 {
		_ = st.saveLocked()
	}
	st.mu.Unlock()
	return n
}

// mergeTargetLocked is mergeTarget for callers holding the store lock.
func (m *model) mergeTargetLocked(t *Task) bool {
	for _, id := range t.Agents {
		for _, a := range m.store.Agents {
			if a.ID == id && a.Branch != "" && !a.Merged && dirExists(a.Dir) {
				return true
			}
		}
	}
	return false
}

// HideSession hides (or shows again) a Claude session in the sessions
// view. Only cccos's own list: the transcript is never touched.
func (s *Store) HideSession(id string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Hidden == nil {
		s.Hidden = map[string]bool{}
	}
	if on {
		s.Hidden[id] = true
	} else {
		delete(s.Hidden, id)
	}
	_ = s.saveLocked()
}

func init() {
	handlers["archive"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct {
			Target, By string
			Restore    bool
		}
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m != nil {
			stream := a.Target
			if t := c.store.Task(a.Target); t != nil {
				stream = t.Stream
			}
			if err := c.m.pmGuard(a.By, stream); err != nil {
				return nil, err
			}
		}
		return c.store.SetArchived(a.Target, !a.Restore)
	}
}
