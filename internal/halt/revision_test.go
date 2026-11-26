// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/halt"
)

const goldenRevision = "c0d418ee0d4f3de88dd2378036ecafc3df13e1497f1c7c35c63845c850c7c70a"

func TestRevision_GoldenAndEncoding(t *testing.T) { // SEC-6
	t.Parallel()
	epoch := strings.Repeat("ab", 32)
	got, err := halt.Revision("halt-inst-7", epoch, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got != goldenRevision {
		t.Errorf("Revision = %s, want the pinned %s", got, goldenRevision)
	}
	// Recomputed from the written-out encoding: domain, then three length-prefixed fields.
	var buf []byte
	buf = append(buf, "lightsout/halt-state/v1\n"...)
	field := func(b []byte) {
		buf = binary.BigEndian.AppendUint64(buf, uint64(len(b)))
		buf = append(buf, b...)
	}
	field([]byte("halt-inst-7"))
	field([]byte(epoch))
	field(binary.BigEndian.AppendUint64(nil, 3))
	sum := sha256.Sum256(buf)
	if want := hex.EncodeToString(sum[:]); got != want {
		t.Errorf("Revision = %s, recomputed %s", got, want)
	}
}

func TestRevision_DiffersByInstallEpochAndGeneration(t *testing.T) { // SEC-6
	t.Parallel()
	e1, e2 := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	seen := map[string]string{}
	for name, in := range map[string]struct {
		id, epoch string
		gen       uint64
	}{
		"base": {"inst-a", e1, 0}, "install": {"inst-b", e1, 0}, "epoch": {"inst-a", e2, 0}, "generation": {"inst-a", e1, 1},
		"high generation": {"inst-a", e1, 1 << 40},
	} {
		got, err := halt.Revision(in.id, in.epoch, in.gen)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("%s and %s have the same revision", name, prev)
		}
		seen[got] = name
	}
}

func TestRevision_RejectsBadInputs(t *testing.T) { // SEC-6
	t.Parallel()
	good := strings.Repeat("ab", 32)
	for name, in := range map[string][2]string{
		"empty install":      {"", good},
		"install with space": {"inst a", good},
		"install too long":   {strings.Repeat("a", 129), good},
		"leading dash":       {"-inst", good},
		"short epoch":        {"inst", good[:62]},
		"uppercase epoch":    {"inst", strings.Repeat("AB", 32)},
		"non-hex epoch":      {"inst", strings.Repeat("zz", 32)},
		"empty epoch":        {"inst", ""},
	} {
		if _, err := halt.Revision(in[0], in[1], 1); err == nil {
			t.Errorf("%s: Revision accepted %q, %q", name, in[0], in[1])
		}
	}
}
