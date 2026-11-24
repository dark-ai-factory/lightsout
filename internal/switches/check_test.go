// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switches

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

func TestCheckOutput_FitsLimitWithMoreLine_FLG3(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	var recs []Record
	for i := range 400 {
		recs = append(recs, Record{
			Key: fmt.Sprintf("flag-%04d", i), Repo: "o/r", Owner: "owner", Description: strings.Repeat("d", 150),
			Sources: []string{"flags/a.json"}, FirstSeenRevision: "abc", FirstSeenAt: now.Add(-time.Hour), Default: StatusDefaultOff,
		})
	}
	out, err := CheckOutput(recs, now)
	if err != nil {
		t.Fatal(err)
	}
	if out.Title != "Feature switches" || out.Summary != "400 feature switches recorded." {
		t.Errorf("title %q, summary %q", out.Title, out.Summary)
	}
	if len(out.Text) > forge.MaxCheckOutputChars {
		t.Fatalf("text is %d bytes", len(out.Text))
	}
	m := regexp.MustCompile(`\n\n_(\d+) more switches not shown\._\n$`).FindStringSubmatch(out.Text)
	if m == nil {
		t.Fatalf("no trailer at the end of %q", out.Text[len(out.Text)-80:])
	}
	if !strings.HasPrefix(out.Text, "### Feature switches\n\n| Repo | Switch |") {
		t.Errorf("header missing: %q", out.Text[:80])
	}
	body := strings.TrimSuffix(strings.TrimSuffix(out.Text, m[0]), "\n")
	rows := 0
	for _, l := range strings.Split(body, "\n")[4:] {
		if !strings.HasPrefix(l, "| o/r | flag-") || !strings.HasSuffix(l, " |") || strings.Count(l, " | ") != 9 {
			t.Fatalf("row is not intact: %q", l)
		}
		rows++
	}
	if want := strconv.Itoa(400 - rows); m[1] != want {
		t.Errorf("trailer says %s dropped, %d rows kept of 400", m[1], rows)
	}
}

func TestCheckOutput_EmptyAndInvalid_FLG3(t *testing.T) {
	t.Parallel()
	out, err := CheckOutput(nil, time.Time{})
	if err != nil || out.Summary != "0 feature switches recorded." || !strings.Contains(out.Text, "No feature switches recorded.") {
		t.Fatalf("got %+v, %v", out, err)
	}
	if _, err := CheckOutput([]Record{{Key: "k", Qualification: Qualification{Status: QualAcceptancePassed}}}, time.Time{}); err == nil {
		t.Fatal("want the Render error")
	}
}

func TestCheckOutput_HostileRecordsNoMentionNoAnnotation_SEC1(t *testing.T) {
	t.Parallel()
	hostile := "x @octocat @org/team ::error::boom #12 <img src=x> [a](https://e) www.e.com\n::warning::y"
	out, err := CheckOutput([]Record{{
		Key: hostile, Repo: "o/r", Owner: hostile, Description: hostile, Sources: []string{hostile},
		FirstSeenRevision: "abc", FirstSeenAt: time.Unix(0, 0), Default: StatusDefaultOff,
	}}, time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	digit := regexp.MustCompile(`#\d`)
	for _, s := range []string{out.Title, out.Summary, out.Text} {
		for _, bad := range []string{"@", "<", "]("} {
			if strings.Contains(s, bad) {
				t.Errorf("output contains %q: %q", bad, s)
			}
		}
		if digit.MatchString(s) {
			t.Errorf("output has a raw #<digit>: %q", s)
		}
		for _, l := range strings.Split(s, "\n") {
			if strings.HasPrefix(l, "::") {
				t.Errorf("line starts with ::: %q", l)
			}
		}
	}
}
