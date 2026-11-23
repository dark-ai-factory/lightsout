// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"errors"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/store"
)

const subjectForge = "gh-test"

func testSubject(id string) store.Subject {
	return store.Subject{Key: store.SubjectKey{Forge: subjectForge, Repo: "42", Type: "comment", ID: id}}
}

func subjectCAS(e *Env) { // NFR-5: coalescing state is a compare-and-swap row
	ctx := e.T.Context()
	s := testSubject("c1")
	s.Wanted = 1
	err := e.Tx(func(tx store.Txn) error {
		if _, err := tx.GetSubject(ctx, s.Key); !errors.Is(err, store.ErrNotFound) {
			e.T.Errorf("get before create: %v, want ErrNotFound", err)
		}
		v, err := tx.PutSubject(ctx, s, 0)
		if err != nil || v != 1 {
			e.T.Errorf("create = %d, %v, want version 1", v, err)
		}
		if _, err = tx.PutSubject(ctx, s, 0); !errors.Is(err, store.ErrConflict) {
			e.T.Errorf("create twice: %v, want ErrConflict", err)
		}
		s.Wanted, s.Allocated, s.Outstanding = 2, 1, "reread/x/1"
		if _, err = tx.PutSubject(ctx, s, 5); !errors.Is(err, store.ErrConflict) {
			e.T.Errorf("wrong version: %v, want ErrConflict", err)
		}
		if v, err = tx.PutSubject(ctx, s, 1); err != nil || v != 2 {
			e.T.Errorf("update = %d, %v, want version 2", v, err)
		}
		got, err := tx.GetSubject(ctx, s.Key)
		if err != nil {
			return err
		}
		s.Version = 2
		if diff := cmp.Diff(s, got); diff != "" {
			e.T.Errorf("subject (-want +got):\n%s", diff)
		}
		return nil
	})
	if err != nil {
		e.T.Fatal(err)
	}
}

func subjectMonotone(e *Env) { // NFR-5: a stale writer cannot lose a wanted bump or reuse a work key
	ctx := e.T.Context()
	s := testSubject("c1")
	s.Wanted, s.Done, s.Allocated = 3, 2, 2
	if err := e.Tx(func(tx store.Txn) error { _, err := tx.PutSubject(ctx, s, 0); return err }); err != nil {
		e.T.Fatal(err)
	}
	for name, mut := range map[string]func(*store.Subject){
		"wanted back":    func(s *store.Subject) { s.Wanted = 2 },
		"done back":      func(s *store.Subject) { s.Done = 1 },
		"allocated back": func(s *store.Subject) { s.Allocated = 1 },
	} {
		n := s
		mut(&n)
		err := e.Tx(func(tx store.Txn) error { _, err := tx.PutSubject(ctx, n, 1); return err })
		e.wantErr(err, store.ErrInvalid, name)
	}
	bad := s
	bad.Done = bad.Wanted + 1
	err := e.Tx(func(tx store.Txn) error { _, err := tx.PutSubject(ctx, bad, 1); return err })
	e.wantErr(err, store.ErrInvalid, "done past wanted")
	bad = testSubject("../x")
	err = e.Tx(func(tx store.Txn) error { _, perr := tx.PutSubject(ctx, bad, 0); return perr })
	e.wantErr(err, store.ErrInvalid, "bad key")
}

func subjectRollback(e *Env) { // NFR-4: a subject write and the enqueue it pairs with commit or roll back together
	ctx := e.T.Context()
	s := testSubject("c1")
	s.Wanted, s.Allocated, s.Outstanding = 1, 1, "reread/github/42/comment/c1/1"
	err := e.Tx(func(tx store.Txn) error {
		if _, err := tx.PutSubject(ctx, s, 0); err != nil {
			return err
		}
		if err := tx.Enqueue(ctx, Work(s.Outstanding)); err != nil {
			return err
		}
		return errBoom
	})
	e.wantErr(err, errBoom, "tx")
	if err = e.Tx(func(tx store.Txn) error {
		_, gerr := tx.GetSubject(ctx, s.Key)
		return gerr
	}); !errors.Is(err, store.ErrNotFound) {
		e.T.Fatalf("subject survived rollback: %v", err)
	}
	if got := e.lease("w", 5); len(got) != 0 {
		e.T.Fatalf("work item survived rollback: %v", got)
	}
}

func subjectDirtyScan(e *Env) { // NFR-5: the repair scan finds dirty subjects with nothing outstanding
	ctx := e.T.Context()
	dirty, busy, clean := testSubject("a"), testSubject("b"), testSubject("c")
	dirty.Wanted, dirty.Done = 2, 1
	busy.Wanted, busy.Outstanding = 1, "reread/x/1"
	clean.Wanted, clean.Done = 1, 1
	if err := e.Tx(func(tx store.Txn) error {
		for _, s := range []store.Subject{clean, busy, dirty} {
			if _, err := tx.PutSubject(ctx, s, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.T.Fatal(err)
	}
	var got []store.Subject
	if err := e.Tx(func(tx store.Txn) error {
		var err error
		got, err = tx.DirtySubjects(ctx, store.SubjectKey{}, 10)
		if err == nil {
			_, err = tx.DirtySubjects(ctx, store.SubjectKey{}, 0)
			e.wantErr(err, store.ErrInvalid, "limit 0")
			err = nil
		}
		return err
	}); err != nil {
		e.T.Fatal(err)
	}
	dirty.Version = 1
	if diff := cmp.Diff([]store.Subject{dirty}, got); diff != "" {
		e.T.Fatalf("dirty subjects (-want +got):\n%s", diff)
	}
}

func subjectDirtyOrder(e *Env) { // NFR-5: both stores list dirty subjects in the same order, and honor the limit
	ctx := e.T.Context()
	repos := []string{"a", "4Z", "B", "4.y", "4-x", "4"} // "B" before "a": byte order, whatever the database locale
	if err := e.Tx(func(tx store.Txn) error {
		for _, r := range repos {
			s := testSubject("a")
			s.Key.Repo, s.Wanted = r, 1
			if _, err := tx.PutSubject(ctx, s, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.T.Fatal(err)
	}
	var got []string
	if err := e.Tx(func(tx store.Txn) error {
		ss, err := tx.DirtySubjects(ctx, store.SubjectKey{}, 6)
		for i := range ss {
			got = append(got, ss[i].Key.Repo)
		}
		return err
	}); err != nil {
		e.T.Fatal(err)
	}
	if diff := cmp.Diff([]string{"4", "4-x", "4.y", "4Z", "B", "a"}, got); diff != "" {
		e.T.Fatalf("dirty subjects (-want +got):\n%s", diff)
	}
}

func subjectDirtyLimit(e *Env) { // NFR-5: the scan's limit applies after ordering
	ctx := e.T.Context()
	for _, id := range []string{"c", "a", "b"} {
		s := testSubject(id)
		s.Wanted = 1
		if err := e.Tx(func(tx store.Txn) error { _, err := tx.PutSubject(ctx, s, 0); return err }); err != nil {
			e.T.Fatal(err)
		}
	}
	var got []string
	if err := e.Tx(func(tx store.Txn) error {
		ss, err := tx.DirtySubjects(ctx, store.SubjectKey{}, 2)
		for i := range ss {
			got = append(got, ss[i].Key.ID)
		}
		return err
	}); err != nil {
		e.T.Fatal(err)
	}
	if diff := cmp.Diff([]string{"a", "b"}, got); diff != "" {
		e.T.Fatalf("dirty subjects with limit 2 (-want +got):\n%s", diff)
	}
}

func subjectDirtyCursor(e *Env) { // NFR-5: a cursor pages through the scan, so nothing behind a full batch is starved
	ctx := e.T.Context()
	var want []string
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		s := testSubject(id)
		s.Wanted = 1
		if err := e.Tx(func(tx store.Txn) error { _, err := tx.PutSubject(ctx, s, 0); return err }); err != nil {
			e.T.Fatal(err)
		}
		want = append(want, id)
	}
	var got []string
	after := store.SubjectKey{}
	for range 5 {
		var page []store.Subject
		if err := e.Tx(func(tx store.Txn) error {
			var err error
			page, err = tx.DirtySubjects(ctx, after, 2)
			return err
		}); err != nil {
			e.T.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for i := range page {
			got = append(got, page[i].Key.ID)
		}
		after = page[len(page)-1].Key
	}
	if diff := cmp.Diff(want, got); diff != "" {
		e.T.Fatalf("paged dirty subjects (-want +got):\n%s", diff)
	}
}

func subjectDeadOutstandingIsDirty(e *Env) { // NFR-5: a subject whose outstanding item is dead cannot wedge
	ctx := e.T.Context()
	live, dead := testSubject("live"), testSubject("dead")
	live.Wanted, live.Outstanding = 1, "reread/live"
	dead.Wanted, dead.Outstanding = 1, "reread/dead"
	if err := e.Tx(func(tx store.Txn) error {
		for _, s := range []store.Subject{live, dead} {
			if _, err := tx.PutSubject(ctx, s, 0); err != nil {
				return err
			}
			w := Work(s.Outstanding)
			if err := tx.Enqueue(ctx, w); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.T.Fatal(err)
	}
	ls := e.lease("w", 10)
	for _, l := range ls {
		if l.Key == "reread/dead" {
			if err := e.Tx(func(tx store.Txn) error { return tx.DeadLetter(ctx, l, "x") }); err != nil {
				e.T.Fatal(err)
			}
		}
	}
	var got []store.Subject
	if err := e.Tx(func(tx store.Txn) error {
		var err error
		got, err = tx.DirtySubjects(ctx, store.SubjectKey{}, 10)
		return err
	}); err != nil {
		e.T.Fatal(err)
	}
	if len(got) != 1 || got[0].Key.ID != "dead" {
		e.T.Fatalf("dirty subjects = %+v, want only the one whose outstanding work item is dead", got)
	}
}
