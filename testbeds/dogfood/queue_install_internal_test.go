// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestInstallationInfo_DecodesEventsAndSuspension(t *testing.T) { // WI-40l
	t.Parallel()
	for name, tc := range map[string]struct{ suspended, want string }{
		"active":    {`null`, ""},
		"suspended": {`"2026-12-05T10:00:00Z"`, "2026-12-05T10:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var in InstallationInfo
			body := `{"id":7,"app_id":9,"events":["merge_group"],"suspended_at":` + tc.suspended + `,"permissions":{"checks":"write"}}`
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(in.Events, []string{"merge_group"}) {
				t.Errorf("Events = %v", in.Events)
			}
			f := in.toForge()
			if f.SuspendedAt != tc.want || f.ID != 7 || f.AppID != 9 || f.Permissions["checks"] != "write" {
				t.Errorf("toForge = %+v, want SuspendedAt %q", f, tc.want)
			}
		})
	}
}

func TestDiffViews(t *testing.T) { // WI-40l
	t.Parallel()
	v := func(p map[string]string, ev ...string) AppView { return AppView{Permissions: p, Events: ev} }
	tests := []struct {
		name       string
		a, b       AppView
		perms, evs []string
	}{
		{"equal", v(map[string]string{"checks": "write"}, "push"), v(map[string]string{"checks": "write"}, "push"), nil, nil},
		{"level differs", v(map[string]string{"checks": "write"}), v(map[string]string{"checks": "read"}), []string{"checks"}, nil},
		{"permission only in a", v(map[string]string{"checks": "write", "contents": "read"}), v(map[string]string{"checks": "write"}), []string{"contents"}, nil},
		{"permission only in b", v(map[string]string{"checks": "write"}), v(map[string]string{"checks": "write", "contents": "read"}), []string{"contents"}, nil},
		{"event only in a", v(nil, "push", "ping"), v(nil, "push"), nil, []string{"ping"}},
		{"event only in b", v(nil, "push"), v(nil, "push", "ping"), nil, []string{"ping"}},
		{"events in another order", v(nil, "push", "ping"), v(nil, "ping", "push"), nil, nil},
		{"duplicate events", v(nil, "push", "push", "ping"), v(nil, "ping", "ping"), nil, []string{"push"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			perms, evs := diffViews(tc.a, tc.b)
			if d := cmp.Diff(tc.perms, perms); d != "" {
				t.Errorf("perms (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tc.evs, evs); d != "" {
				t.Errorf("events (-want +got):\n%s", d)
			}
		})
	}
}
