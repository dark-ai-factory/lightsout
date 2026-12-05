// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// updateRecorder is a forge that serves one in-progress factory run per sha and counts the updates.
type updateRecorder struct {
	Forge
	app     string
	updates []string
}

func (f *updateRecorder) ListCheckRuns(_ context.Context, repo forge.RepoID, sha string) ([]forge.CheckRun, error) {
	return []forge.CheckRun{{ID: "run-" + sha, Repo: repo, HeadSHA: sha, Name: CheckName, ProducerAppID: f.app, Status: forge.CheckInProgress}}, nil
}

func (f *updateRecorder) UpdateCheckRun(_ context.Context, _ forge.RepoID, id string, _ forge.CheckStatus, _ forge.CheckConclusion, _ *forge.CheckOutput) (forge.CheckRun, error) {
	f.updates = append(f.updates, id)
	return forge.CheckRun{ID: id}, nil
}

func TestCancelRun_Guards(t *testing.T) { // PIP-2, SEC-2
	t.Parallel()
	const app = "77"
	for _, tc := range []struct {
		name string
		run  forge.CheckRun
		ok   bool
	}{
		{"own in-progress run", forge.CheckRun{ID: "1", Name: CheckName, ProducerAppID: app, Status: forge.CheckInProgress}, true},
		{"foreign app", forge.CheckRun{ID: "2", Name: CheckName, ProducerAppID: "666", Status: forge.CheckInProgress}, false},
		{"wrong name", forge.CheckRun{ID: "3", Name: "ci", ProducerAppID: app, Status: forge.CheckInProgress}, false},
		{"already completed", forge.CheckRun{ID: "4", Name: CheckName, ProducerAppID: app, Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &updateRecorder{app: app}
			v := &Verifier{cfg: Config{FactoryAppID: app}, d: Deps{Forge: f}}
			err := v.cancelRun(t.Context(), "r", tc.run, forge.CheckOutput{Title: "t"})
			if (err == nil) != tc.ok {
				t.Fatalf("cancelRun = %v, want ok=%v", err, tc.ok)
			}
			if got := len(f.updates); got != map[bool]int{true: 1, false: 0}[tc.ok] {
				t.Fatalf("updates = %v, want a request only for the ok case", f.updates)
			}
		})
	}
}

func TestSettleDeparted_CapsTheList(t *testing.T) { // PIP-2
	t.Parallel()
	const app = "77"
	f := &updateRecorder{app: app}
	var logs bytes.Buffer
	v := &Verifier{cfg: Config{FactoryAppID: app}, d: Deps{Forge: f, Logger: slog.New(slog.NewTextHandler(&logs, nil))}}
	prev := &repoState{}
	for i := range maxDeparted + 1 {
		prev.Departed = append(prev.Departed, departedCandidate{SHA: fmt.Sprintf("sha%03d", i)})
	}
	got := v.settleDeparted(t.Context(), "r", prev, nil)
	if len(got) != maxDeparted || len(f.updates) != maxDeparted {
		t.Fatalf("kept %d, updated %d, want %d of each", len(got), len(f.updates), maxDeparted)
	}
	if !strings.Contains(logs.String(), "verify_departed_dropped") || !strings.Contains(logs.String(), "reason=cap") {
		t.Fatalf("the dropped entry is not logged:\n%s", &logs)
	}
	if strings.Contains(logs.String(), "sha063") {
		t.Fatalf("an entry within the cap was dropped:\n%s", &logs)
	}
}
