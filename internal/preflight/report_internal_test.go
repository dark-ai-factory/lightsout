// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"strings"
	"testing"
)

func TestBuilder_LongNamesWithSharedPrefixStayDistinct(t *testing.T) { // RUN-9
	t.Parallel()
	prefix := strings.Repeat("p", 300)
	b := newBuilder()
	b.fail("x:"+prefix+"a", "r", "")
	b.fail("x:"+prefix+"b", "r", "")
	b.fail("x:"+prefix+"a", "r", "") // the same raw name again keeps one check
	rep := b.report()
	if len(rep.Checks) != 2 {
		t.Fatalf("%d checks, want 2", len(rep.Checks))
	}
	if rep.Checks[0].Name == rep.Checks[1].Name {
		t.Errorf("both checks are named %q", rep.Checks[0].Name)
	}
	for _, c := range rep.Checks {
		if len(c.Name) > maxField {
			t.Errorf("name is %d bytes", len(c.Name))
		}
	}
}
