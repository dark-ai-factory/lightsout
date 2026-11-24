// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestFixtureBytesSurvive fails when a checkout filter (eol, text=auto) rewrote a fixture whose meaning is its bytes
// (field note 24). The root .gitattributes marks testdata -text for this reason.
func TestFixtureBytesSurvive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		file string
		want []byte
	}{
		{"realistic/crlf-windows-edited.yaml", []byte("\r\n")},
		{"known-bypass/nelraw.yaml", []byte("\xc2\x85")},
		{"known-bypass/rev-in-bom.json", []byte("\xef\xbb\xbf")},
		{"known-bypass/rev-in3-utf16.json", []byte{0x00}},
	} {
		data, err := os.ReadFile(filepath.Join("testdata", tc.file))
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		if !bytes.Contains(data, tc.want) {
			t.Errorf("%s lost its %q bytes: a line-ending or text filter rewrote it", tc.file, tc.want)
		}
	}
}
