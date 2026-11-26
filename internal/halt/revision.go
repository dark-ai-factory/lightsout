// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

const (
	revisionDomain    = "lightsout/halt-state/v1\n"
	unreachableDomain = "lightsout/halt-unreachable/v1\n"
)

// Revision returns the revision a halt or resume command binds to: the lowercase hex SHA-256 of
//
//	"lightsout/halt-state/v1\n"
//	u64(len(installID)) installID
//	u64(len(epoch)) epoch
//	u64(8) u64(generation)
//
// where u64 is 8 big-endian bytes. The epoch is 32 random bytes, fixed when the halt row is created, so the revision
// of a generation cannot be worked out from public data, and a halt row recreated after a database loss starts a new
// sequence that no earlier command matches. The installID must be a valid install ID and the epoch 64 lowercase hex
// digits.
func Revision(installID, epoch string, generation uint64) (string, error) {
	if !validInstallID(installID) {
		return "", fmt.Errorf("halt revision: install ID %q is not a valid install ID", installID)
	}
	if !isHex64(epoch) {
		return "", errors.New("halt revision: epoch is not 64 lowercase hex digits")
	}
	h := sha256.New()
	h.Write([]byte(revisionDomain))
	field(h, []byte(installID))
	field(h, []byte(epoch))
	field(h, u64be(generation))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// unreachableRevision returns a revision that is not claimed and that no state has. A command that does not fit the
// current state is authorized against it, so it is denied as stale whatever the command names: the current revision
// is never offered as the target of a grant that must not happen.
func unreachableRevision(installID, claimed string) string {
	for i := uint64(0); ; i++ {
		h := sha256.New()
		h.Write([]byte(unreachableDomain))
		field(h, []byte(installID))
		field(h, []byte(claimed))
		field(h, u64be(i))
		if r := hex.EncodeToString(h.Sum(nil)); r != claimed {
			return r
		}
	}
}

type writer interface{ Write([]byte) (int, error) }

func field(w writer, b []byte) {
	_, _ = w.Write(u64be(uint64(len(b))))
	_, _ = w.Write(b)
}

func u64be(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}

// validInstallID reports whether s matches ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$, the schema's install ID.
func validInstallID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if alnum {
			continue
		}
		punct := c == '.' || c == '_' || c == ':' || c == '/' || c == '-'
		if i == 0 || !punct {
			return false
		}
	}
	return true
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
