// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Ledger entry statuses.
const (
	StatusIntended = "intended"
	StatusDone     = "done"
	StatusUndone   = "undone"
	StatusFailed   = "failed"
)

// LedgerFile is the name of the ledger inside the state directory.
const LedgerFile = "ledger.json"

// Entry is one change the tool made, or meant to make, to the repository.
type Entry struct {
	Seq    int       `json:"seq"`
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Target string    `json:"target"`
	ID     string    `json:"id"`
	// Undo says in words what reverses the change. The undo itself is chosen by Action.
	Undo   string `json:"undo"`
	Status string `json:"status"`
}

// Ledger is the JSON record of every mutation. An entry is written and synced as "intended" before the mutation is
// sent, so a crash leaves a record of what may have happened.
type Ledger struct {
	mu      sync.Mutex
	path    string
	now     func() time.Time
	entries []Entry
}

// OpenLedger opens (creating the directory with mode 0700) the ledger in dir. now is the injected clock.
func OpenLedger(dir string, now func() time.Time) (*Ledger, error) {
	if now == nil {
		return nil, errors.New("dogfood: nil clock")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	l := &Ledger{path: filepath.Join(dir, LedgerFile), now: now}
	data, err := os.ReadFile(l.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return l, nil
	case err != nil:
		return nil, fmt.Errorf("read ledger: %w", err)
	}
	if err = json.Unmarshal(data, &l.entries); err != nil {
		return nil, fmt.Errorf("parse ledger %s: %w", l.path, err)
	}
	return l, nil
}

// Begin records an intended mutation, synced to disk, and returns its sequence number.
func (l *Ledger) Begin(action, target, undo string) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	seq := 1
	if n := len(l.entries); n > 0 {
		seq = l.entries[n-1].Seq + 1
	}
	l.entries = append(l.entries, Entry{Seq: seq, At: l.now().UTC(), Action: action, Target: target, Undo: undo, Status: StatusIntended})
	if err := l.saveLocked(); err != nil {
		l.entries = l.entries[:len(l.entries)-1]
		return 0, err
	}
	return seq, nil
}

// Finish sets the status of an entry, and its ID and target when they are not empty.
func (l *Ledger) Finish(seq int, status, id, target string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.entries {
		if l.entries[i].Seq != seq {
			continue
		}
		e := &l.entries[i]
		e.Status = status
		if id != "" {
			e.ID = id
		}
		if target != "" {
			e.Target = target
		}
		return l.saveLocked()
	}
	return fmt.Errorf("ledger has no entry %d", seq)
}

// Entries returns a copy of the entries.
func (l *Ledger) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry(nil), l.entries...)
}

// Entry returns the entry with the sequence number.
func (l *Ledger) Entry(seq int) (Entry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.entries {
		if e.Seq == seq {
			return e, true
		}
	}
	return Entry{}, false
}

// Owns reports whether the ledger holds a done entry of the action with the ID that has not been undone.
func (l *Ledger) Owns(action, id string) bool {
	return l.find(action, id, func(e Entry) bool { return e.Status == StatusDone }) != nil
}

// OwnsTarget reports whether the ledger holds a done entry of the action with the target that has not been undone.
func (l *Ledger) OwnsTarget(action, target string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.entries {
		if e := l.entries[i]; e.Action == action && e.Target == target && e.Status == StatusDone {
			return true
		}
	}
	return false
}

// OwnsUnfinishedTarget reports whether the ledger holds an intended or failed entry of the action with the target: a
// change that may have reached GitHub without the ledger learning its result.
func (l *Ledger) OwnsUnfinishedTarget(action, target string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.entries {
		if e := l.entries[i]; e.Action == action && e.Target == target && (e.Status == StatusIntended || e.Status == StatusFailed) {
			return true
		}
	}
	return false
}

func (l *Ledger) find(action, id string, ok func(Entry) bool) *Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.entries {
		if e := l.entries[i]; e.Action == action && e.ID == id && id != "" && ok(e) {
			return &e
		}
	}
	return nil
}

// saveLocked writes the whole ledger atomically, so a reader sees the old ledger or the new one.
func (l *Ledger) saveLocked() error {
	data, err := json.MarshalIndent(l.entries, "", "  ")
	if err != nil {
		return fmt.Errorf("encode ledger: %w", err)
	}
	if err = writeFileAtomic(l.path, append(data, '\n'), ".ledger-*"); err != nil {
		return fmt.Errorf("write ledger: %w", err)
	}
	return nil
}

// writeFileAtomic writes data to a temporary file in path's directory (mode 0600), syncs it, renames it over path and
// syncs the directory.
func writeFileAtomic(path string, data []byte, tmpPattern string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tmp := f.Name()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
