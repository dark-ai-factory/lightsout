// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

var update = flag.Bool("update", false, "rewrite the golden files of testdata")

// The fixtures in testdata/issuekey are hand-written. The golden files record what the v1 grammar makes of each, and
// are rewritten only with -update. The v1 grammar must never change: an issue created under it is looked up by it for
// as long as the issue lives, so a diff in a golden file is a break, not an update.
func TestParseMarker_PermanentFixtures(t *testing.T) { // INTG-1
	t.Parallel()
	files, err := filepath.Glob(filepath.Join("testdata", "issuekey", "*.txt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".txt")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			body, repo, key, ok := parseMarker(string(raw))
			got := fmt.Sprintf("ok: %v\nrepo: %q\nkey: %q\nbody: %q\n", ok, repo, key, body)
			golden := strings.TrimSuffix(file, ".txt") + ".golden"
			if *update {
				if werr := os.WriteFile(golden, []byte(got), 0o600); werr != nil {
					t.Fatal(werr)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(string(want), got); diff != "" {
				t.Fatalf("parseMarker (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseMarker_RoundTrip(t *testing.T) { // INTG-1
	t.Parallel()
	bodies := []string{
		"", "text", "text\n", "text\r\n", "a\r\nb\r\n\r\nc", "line\n\n", "\n", "\r", "tail\r", "x\n\r\n", "<!-- other comment -->",
		"two\n\nparagraphs", "crlf\r\n\r\n", "ends in marker-like <!-- lightsout:issue-key:v1:1:k -->\n",
	}
	for _, b := range bodies {
		raw := b + footer("1000", "key-1")
		got, repo, key, ok := parseMarker(raw)
		if !ok || got != b || repo != "1000" || key != "key-1" {
			t.Errorf("parseMarker(%q) = %q, %q, %q, %v, want the body %q back", raw, got, repo, key, ok, b)
		}
		// A forge that normalizes line ends and trims or pads the end of the text still gives the body back.
		crlf := strings.ReplaceAll(b, "\n", "\r\n")
		got, _, _, ok = parseMarker(crlf + "\r\n\r\n" + markerPrefix + "1000:key-1" + markerSuffix + "\r\n")
		if !ok || got != crlf {
			t.Errorf("parseMarker(CRLF form of %q) = %q, %v, want the body %q back", b, got, ok, crlf)
		}
	}
}

func TestFooter_BodyHeadroom(t *testing.T) { // INTG-1
	t.Parallel()
	repo := forge.RepoID(strings.Repeat("9", 20))
	key := strings.Repeat("k", 128)
	if n := forge.MaxIssueBodyBytes + len(footer(repo, key)); n > 65536 {
		t.Fatalf("a maximal body and footer take %d bytes, over GitHub's 65536", n)
	}
	if _, r, k, ok := parseMarker("x" + footer(repo, key)); !ok || r != repo || k != key {
		t.Fatalf("the longest footer does not parse: %q %q %v", r, k, ok)
	}
}

func TestHasMarkerText(t *testing.T) { // INTG-1
	t.Parallel()
	for s, want := range map[string]bool{
		"":                           false,
		"plain":                      false,
		"<!-- lightsout:issue-key":   true,
		"x <!-- LightsOut:Issue-KEY": true,
		"<!--lightsout:issue-key":    false,
		"<!-- lightsout:other":       false,
	} {
		if got := hasMarkerText(s); got != want {
			t.Errorf("hasMarkerText(%q) = %v, want %v", s, got, want)
		}
	}
}
