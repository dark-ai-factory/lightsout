// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

func TestParseArgsYesAnywhere(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"-yes", "tour"}, {"tour", "-yes"}, {"-merges", "3", "tour", "-yes"}} {
		o, err := parseArgs(args, "/h")
		if err != nil || o.cmd != "tour" || !o.yes {
			t.Errorf("%v: %+v %v", args, o, err)
		}
	}
	o, err := parseArgs([]string{"drift", "agent-bypass", "-yes"}, "/h")
	if err != nil || o.cmd != "drift" || len(o.rest) != 1 || o.rest[0] != "agent-bypass" || !o.yes {
		t.Errorf("%+v %v", o, err)
	}
	if o, _ := parseArgs(nil, "/h"); o.cmd != "show" {
		t.Errorf("default command %q", o.cmd)
	}
}
