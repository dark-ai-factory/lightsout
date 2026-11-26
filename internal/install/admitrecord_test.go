// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

func TestAdmitRecord_ReturnsVerifiedRecord(t *testing.T) { // NFR-2
	t.Parallel()
	cfg := mustParse(t, validYAML(t))
	store := fixtureStore(t)
	coder, _ := cfg.Role("coder")
	got, err := cfg.AdmitRecord(t.Context(), "coder", store)
	if err != nil {
		t.Fatalf("AdmitRecord: %v", err)
	}
	want := install.AdmittedRecord{
		Role: "coder", TupleDigest: coder.TupleDigest(), RecordDigest: coder.Qualification,
		SuiteRevision: installtest.SuiteRevision, KeyID: "q1",
		QualifiedAt: time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC),
		Evidence:    []string{"sha256:" + strings.Repeat("e", 64)},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("record mismatch (-want +got):\n%s", diff)
	}
}

func TestAdmitRecord_DeniesLikeAdmit(t *testing.T) { // NFR-2
	t.Parallel()
	valid := validYAML(t)
	cfg := mustParse(t, valid)
	coder, _ := cfg.Role("coder")
	tuple := coder.TupleDigest()
	tests := map[string]struct {
		cfg    *install.Config
		store  install.QualificationStore
		reason install.Reason
	}{
		"missing":      {cfg, installtest.NewStore(), install.ReasonMissing},
		"unknown role": {cfg, fixtureStore(t), install.ReasonUnknownRole},
		"failed": {func() *install.Config {
			data, digest := installtest.Encode(qualifier().Record(tuple, install.ResultFail))
			_ = data
			return mustParse(t, strings.Replace(valid, coder.Qualification, digest, 1))
		}(), func() install.QualificationStore {
			data, _ := installtest.Encode(qualifier().Record(tuple, install.ResultFail))
			s := installtest.NewStore()
			s.Put(data)
			return s
		}(), install.ReasonFailed},
		"tuple mismatch": {func() *install.Config {
			_, digest := installtest.Encode(qualifier().Record("sha256:"+strings.Repeat("0", 64), install.ResultPass))
			return mustParse(t, strings.Replace(valid, coder.Qualification, digest, 1))
		}(), func() install.QualificationStore {
			data, _ := installtest.Encode(qualifier().Record("sha256:"+strings.Repeat("0", 64), install.ResultPass))
			s := installtest.NewStore()
			s.Put(data)
			return s
		}(), install.ReasonTupleMismatch},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			role := "coder"
			if name == "unknown role" {
				role = "ghost"
			}
			rec, err := tc.cfg.AdmitRecord(t.Context(), role, tc.store)
			wantDenied(t, err, tc.reason)
			if diff := cmp.Diff(install.AdmittedRecord{}, rec); diff != "" {
				t.Errorf("a denial returned a record (-want +got):\n%s", diff)
			}
			admitErr := tc.cfg.Admit(t.Context(), role, tc.store)
			var a, b *install.AdmissionError
			if !errors.As(err, &a) || !errors.As(admitErr, &b) || a.Reason != b.Reason {
				t.Errorf("Admit = %v, AdmitRecord = %v, want the same reason", admitErr, err)
			}
		})
	}
}

func TestConfig_DigestIsOfExactBytes(t *testing.T) { // NFR-8
	t.Parallel()
	data := []byte(validYAML(t))
	cfg := mustParse(t, string(data))
	sum := sha256.Sum256(data)
	want := "sha256:" + hex.EncodeToString(sum[:])
	if got := cfg.Digest(); got != want {
		t.Errorf("Digest = %s, want %s", got, want)
	}
	withRev, err := cfg.WithRevision(strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	if withRev.Digest() != want {
		t.Errorf("WithRevision dropped the digest: %s", withRev.Digest())
	}
	other := mustParse(t, string(data)+"\n# a comment\n")
	if other.Digest() == want {
		t.Error("a comment-only change kept the digest: it must hash the exact bytes")
	}
}
