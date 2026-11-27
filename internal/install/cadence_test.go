// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import (
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/install"
)

const cadenceBase = "reviewBudgetLines: 300 }"

func TestInstall_TrainCadenceDefault(t *testing.T) { // PIP-11
	t.Parallel()
	cfg := mustParse(t, validYAML(t))
	if got := cfg.Defaults().TrainCadenceMinutes; got != 1440 || install.DefaultTrainCadenceMinutes != 1440 {
		t.Errorf("TrainCadenceMinutes = %d, want 1440", got)
	}
}

func TestInstall_TrainCadenceFlowsIntoPolicy(t *testing.T) { // PIP-11
	t.Parallel()
	doc := replaceOnce(t, validYAML(t), cadenceBase, "reviewBudgetLines: 300, trainCadenceMinutes: 120 }")
	cfg := mustParse(t, doc)
	if got := cfg.Defaults().TrainCadenceMinutes; got != 120 {
		t.Fatalf("TrainCadenceMinutes = %d, want 120", got)
	}
	base := baselineOf(t, cfg)
	set, err := contract.NewSet(strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := contract.Compile(set, base, cfg.Defaults())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if got := pol.TrainCadence(); got.Value != 2*time.Hour || got.Source != contract.SourceInstallDefault {
		t.Errorf("TrainCadence = %+v, want 2h from the install default", got)
	}
}

func TestInstall_TrainCadenceOutOfRange(t *testing.T) { // PIP-11
	t.Parallel()
	for _, bad := range []string{"0", "29", "10081", "-1", "1.5", `"60"`} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()
			doc := replaceOnce(t, validYAML(t), cadenceBase, "reviewBudgetLines: 300, trainCadenceMinutes: "+bad+" }")
			wantProblem(t, doc, install.CodeSchema, "/contractDefaults/trainCadenceMinutes")
		})
	}
	for _, ok := range []string{"30", "10080"} {
		mustParse(t, replaceOnce(t, validYAML(t), cadenceBase, "reviewBudgetLines: 300, trainCadenceMinutes: "+ok+" }"))
	}
}
