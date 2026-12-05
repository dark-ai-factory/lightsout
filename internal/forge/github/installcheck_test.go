// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge/github"
)

// passingInstallation grants exactly what the factory needs and subscribes to every event it needs.
func passingInstallation() github.Installation {
	needs := github.FactoryNeeds()
	return github.Installation{ID: 42, AppID: 12345, Permissions: maps.Clone(needs.Permissions), Events: slices.Clone(needs.Events)}
}

func TestCheckInstallation(t *testing.T) { // SEC-3, INTG-1
	t.Parallel()
	for _, tc := range []struct {
		name string
		mod  func(*github.Installation)
		want []github.InstallationProblem // nil means the installation passes
	}{
		{"complete", func(*github.Installation) {}, nil},
		{"the demo shape", func(i *github.Installation) {
			i.Permissions["pull_requests"] = "read"
			delete(i.Permissions, "merge_queues")
			i.Events = slices.DeleteFunc(i.Events, func(e string) bool { return e == "merge_group" })
		}, []github.InstallationProblem{
			{Kind: github.ProblemEventMissing, Name: "merge_group"},
			{Kind: github.ProblemPermissionMissing, Name: "merge_queues", Want: "read"},
			{Kind: github.ProblemPermissionTooLow, Name: "pull_requests", Have: "read", Want: "write"},
		}},
		{
			"contents write is too high", func(i *github.Installation) { i.Permissions["contents"] = "write" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooHigh, Name: "contents", Have: "write", Want: "read"}},
		},
		{
			"administration write is too high", func(i *github.Installation) { i.Permissions["administration"] = "write" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooHigh, Name: "administration", Have: "write", Want: "read"}},
		},
		{
			"workflows write is too high", func(i *github.Installation) { i.Permissions["workflows"] = "write" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooHigh, Name: "workflows", Have: "write"}},
		},
		{
			"workflows read is too high", func(i *github.Installation) { i.Permissions["workflows"] = "read" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooHigh, Name: "workflows", Have: "read"}},
		},
		{"an extra read-only grant is allowed", func(i *github.Installation) { i.Permissions["statuses"] = "read" }, nil},
		{"a higher level of another permission is allowed", func(i *github.Installation) { i.Permissions["members"] = "write" }, nil},
		{
			"suspended", func(i *github.Installation) { i.SuspendedAt = "2026-12-05T10:00:00Z" },
			[]github.InstallationProblem{{Kind: github.ProblemInstallationSuspended, Name: "installation"}},
		},
		{
			"an unknown level is below the need", func(i *github.Installation) { i.Permissions["pull_requests"] = "write\n\x1b[31m" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooLow, Name: "pull_requests", Have: "unknown", Want: "write"}},
		},
		{
			"an unknown level of an unneeded watched permission is too high", func(i *github.Installation) { i.Permissions["workflows"] = "Write" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooHigh, Name: "workflows", Have: "unknown"}},
		},
		{
			"a control-byte level of an unneeded watched permission is too high and not echoed", func(i *github.Installation) { i.Permissions["workflows"] = "write\n\x1b[31m" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooHigh, Name: "workflows", Have: "unknown"}},
		},
		{
			"an unknown level of a needed permission is too low", func(i *github.Installation) { i.Permissions["administration"] = "Admin" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionTooLow, Name: "administration", Have: "unknown", Want: "read"}},
		},
		{
			"an empty level is missing", func(i *github.Installation) { i.Permissions["checks"] = "" },
			[]github.InstallationProblem{{Kind: github.ProblemPermissionMissing, Name: "checks", Want: "write"}},
		},
		{
			"an event matches exactly", func(i *github.Installation) {
				i.Events = append(slices.DeleteFunc(i.Events, func(e string) bool { return e == "check_run" }), "Check_Run")
			},
			[]github.InstallationProblem{{Kind: github.ProblemEventMissing, Name: "check_run"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inst := passingInstallation()
			tc.mod(&inst)
			err := github.CheckInstallation(inst, github.FactoryNeeds())
			if tc.want == nil {
				if err != nil {
					t.Fatalf("CheckInstallation = %v, want nil", err)
				}
				return
			}
			var ie *github.InstallationError
			if !errors.As(err, &ie) {
				t.Fatalf("CheckInstallation = %v, want an InstallationError", err)
			}
			if ie.InstallationID != 42 {
				t.Errorf("InstallationID = %d", ie.InstallationID)
			}
			if diff := cmp.Diff(tc.want, ie.Problems); diff != "" {
				t.Fatalf("problems (-want +got):\n%s", diff)
			}
			for _, r := range err.Error() {
				if r < 0x20 || r == 0x7f {
					t.Fatalf("the error holds a control byte %q: %q", r, err.Error())
				}
			}
		})
	}
}

func TestCheckInstallation_ErrorText(t *testing.T) { // SEC-3
	t.Parallel()
	inst := passingInstallation()
	inst.Permissions["pull_requests"] = "read"
	err := github.CheckInstallation(inst, github.FactoryNeeds())
	want := "github installation 42 does not grant what the factory needs: permission-too-low pull_requests (has read, needs write): " +
		"grant the factory App pull_requests: write and accept the pending permission request on the installation"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	var ie *github.InstallationError
	if !errors.As(err, &ie) || len(ie.Problems) != 1 {
		t.Fatal("no problem")
	}
	for _, p := range []struct {
		p    github.InstallationProblem
		want string
	}{
		{github.InstallationProblem{Kind: github.ProblemEventMissing, Name: "merge_group"}, "subscribe the factory App to merge_group and accept the pending permission request on the installation"},
		{github.InstallationProblem{Kind: github.ProblemPermissionTooHigh, Name: "workflows"}, "lower the factory App's workflows permission to none"},
		{github.InstallationProblem{Kind: github.ProblemPermissionTooHigh, Name: "contents", Want: "read"}, "lower the factory App's contents permission to read"},
		{github.InstallationProblem{Kind: github.ProblemInstallationSuspended, Name: "installation"}, "unsuspend the factory App's installation"},
	} {
		if got := p.p.OwnerAction(); got != p.want {
			t.Errorf("OwnerAction = %q, want %q", got, p.want)
		}
	}
	if strings.Contains(err.Error(), "\n") {
		t.Error("the error spans lines")
	}
}

func TestCheckInstallation_MergeQueuesReadSuffices(t *testing.T) { // SEC-3
	t.Parallel()
	for _, level := range []string{"read", "write"} {
		inst := passingInstallation()
		inst.Permissions["merge_queues"] = level
		if err := github.CheckInstallation(inst, github.FactoryNeeds()); err != nil {
			t.Errorf("merge_queues %s: %v", level, err)
		}
	}
	inst := passingInstallation()
	delete(inst.Permissions, "merge_queues")
	var ie *github.InstallationError
	if err := github.CheckInstallation(inst, github.FactoryNeeds()); !errors.As(err, &ie) ||
		!slices.Contains(ie.Problems, github.InstallationProblem{Kind: github.ProblemPermissionMissing, Name: "merge_queues", Want: "read"}) {
		t.Errorf("a missing merge_queues grant: %v, want permission-missing", err)
	}
}

func TestFactoryNeeds_IsUnionOfTokenSets(t *testing.T) { // SEC-3
	t.Parallel()
	needs := github.FactoryNeeds()
	for name, set := range map[string]map[string]string{
		"read": github.ReadPermissions(), "write": github.WritePermissions(), "label": github.LabelPermissions(),
	} {
		for perm, level := range set {
			got := needs.Permissions[perm]
			if got == "" {
				t.Errorf("%s token: %s is not in the needs", name, perm)
			}
			if rank := map[string]int{"read": 1, "write": 2, "admin": 3}; rank[got] < rank[level] {
				t.Errorf("%s token: %s needs %s but the union has %s", name, perm, level, got)
			}
		}
	}
	// The queue token is not minted at startup yet: only the read level of merge_queues is needed, for the
	// merge_group subscription. WI-19a adds the write level.
	if needs.Permissions["merge_queues"] != "read" {
		t.Errorf("merge_queues = %q, want read until WI-19a wires Enqueue", needs.Permissions["merge_queues"])
	}
	for perm, level := range github.QueuePermissions() {
		if perm != "merge_queues" && needs.Permissions[perm] == "" {
			t.Errorf("queue token: %s (%s) is not in the needs", perm, level)
		}
	}
	if needs.Permissions["pull_requests"] != "write" {
		t.Errorf("pull_requests = %q, want write (from the label token)", needs.Permissions["pull_requests"])
	}
	for _, never := range []string{"workflows"} {
		if _, ok := needs.Permissions[never]; ok {
			t.Errorf("%s is in the needs", never)
		}
	}
	if !slices.IsSorted(needs.Events) || len(needs.Events) != 7 {
		t.Errorf("events = %v, want seven, sorted", needs.Events)
	}
}
