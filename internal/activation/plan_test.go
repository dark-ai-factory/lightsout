// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func lint() *string { return s(contractYAML(withGates(verifyGate("lint", false)))) }

// A change the store knows as a product change is never a proposal; a mixed change is blocked; a pure product
// change is not a proposal at all. CON-6.
func TestPrepare_ProtectedProposalIsNeverAProductChange_CON6(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"known product change", knownProductChange},
		scenario{"mixed", mixedChange},
		scenario{"pure product", pureProduct},
		scenario{"closed and wrong base", closedAndWrongBase},
	)
}

func knownProductChange(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
	issue, err := r.fg.GetIssue(t.Context(), r.repo, pr)
	if err != nil {
		t.Fatal(err)
	}
	r.putRow(store.Row{
		Kind: store.KindChange, ID: issue.NodeID, Repo: string(r.repo), SchemaVersion: 1,
		Payload: json.RawMessage(`{"type":"product","state":"verifying"}`),
	})
	if _, err = r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonProductChange {
		t.Fatalf("Prepare = %v, want product-change", err)
	}
	// The command is refused, through an audited denial.
	denials := len(r.denialReasons())
	if _, err = r.say(pr, r.alice, command(strings.Repeat("a", 64))); !errors.Is(err, loop.ErrRefused) {
		t.Errorf("command on a product change = %v, want a refusal", err)
	}
	if got := len(r.denialReasons()) - denials; got != 1 {
		t.Errorf("denial records = %d, want 1", got)
	}
}

func mixedChange(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint(), "svc-a/main.go": s("package a // new\n")}))
	if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonMixed {
		t.Fatalf("Prepare = %v, want mixed", err)
	}
}

func pureProduct(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/main.go": s("package a // new\n")}))
	if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonNotProposal {
		t.Fatalf("Prepare = %v, want not-a-proposal", err)
	}
}

func closedAndWrongBase(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk)
	r.bootstrap()
	pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
	if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonNotOpen {
		t.Fatalf("Prepare of a closed pull request = %v", err)
	}
	head := r.mainSHA()
	if err := r.fg.SetRef(t.Context(), r.repo, "refs/heads/release", head); err != nil {
		t.Fatal(err)
	}
	tree := r.edit(map[string]*string{"svc-a/.factory.yaml": lint()})
	if err := r.fg.SetRef(t.Context(), r.repo, "refs/heads/rfeat", r.commit(head, tree)); err != nil {
		t.Fatal(err)
	}
	rel, err := r.fg.AddPullRequest(t.Context(), r.repo, r.carol, r.repo, "rfeat", "release")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.act.Prepare(t.Context(), r.repo, rel.Number); blockedReason(err) != activation.ReasonWrongBase {
		t.Fatalf("Prepare of a pull request to another base = %v", err)
	}
}

// Protected files that reach the default branch without an activation block every activation. CON-6, CON-2.
func TestPrepare_DriftOnDefaultBranchBlocks_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		// A product change on main is not drift.
		r.main["svc-b/main.go"] = "package b // fixed\n"
		r.setMain(r.commit(r.mainSHA(), r.main))
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); err != nil {
			t.Fatalf("Prepare after a product commit on main: %v", err)
		}
		// An administrator pushes a contract change straight to main.
		r.main["svc-b/.factory.yaml"] = contractYAML("")
		r.setMain(r.commit(r.mainSHA(), r.main))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonDrift {
			t.Fatalf("Prepare with drift = %v, want drift", err)
		}
		pr2, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr2); blockedReason(err) != activation.ReasonDrift {
			t.Fatalf("Prepare of another pull request with drift = %v, want drift", err)
		}
	})
}

// CON-10: an onboarder bot drafts the first contract; its own approval is denied; owners sponsor it. Contracts
// already on the default branch are areas too. After the merge the generation is 1.
func TestBootstrap_OnboarderDraftSponsoredByOwners_CON10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) {
			o.extra = map[string]string{".factory.yaml": contractYAML(withGates(verifyGate("build", true)))}
		})
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
		pr, head := r.pr(r.onboarder, tree)
		plan := r.prepare(pr)
		if plan.Generation() != 0 || plan.TrustedBase() != r.mainSHA() {
			t.Fatalf("generation %d, base %s", plan.Generation(), plan.TrustedBase())
		}
		// The root contract was never activated, so it is approved too although the proposal does not touch it.
		rootArea := areaOf(t, plan, ".factory.yaml")
		svcArea := areaOf(t, plan, "svc-a/.factory.yaml")
		if rootArea.Key == svcArea.Key {
			t.Fatal("differently owned contracts share an area")
		}
		var out strings.Builder
		if err := plan.Render(&out); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"lint", "build", "Approve with: /lightsout activate-contract " + svcArea.Revision, "svc-a/.factory.yaml"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("rendered plan lacks %q:\n%s", want, out.String())
			}
		}

		// The bot's own approval is denied.
		if _, err := r.say(pr, r.onboarder, command(svcArea.Revision)); err == nil {
			t.Fatal("the onboarder approved its own draft")
		}
		if !slices.Contains(r.denialReasons(), "not-a-person") {
			t.Errorf("denial reasons = %v", r.denialReasons())
		}
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
			t.Fatalf("Approve without the root owner = %v", err)
		}
		r.approveArea(pr, r.carol, ".factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		m := r.merge(pr, head, tree)
		if err := r.observe(m); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		row, ok := r.repoRow()
		pp := decode[policyPayload](t, row)
		if !ok || pp.Generation != 1 || row.CurrentRevision != m.MergedCommit || len(pp.Contracts) != 2 {
			t.Errorf("repo row = %+v, %v, payload %+v", row, ok, pp)
		}
	})
}

// A path no CODEOWNERS rule owns blocks the plan. CON-2.
func TestPrepare_UnownedPathBlocks_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.owners = "/svc-b/ @bob\n" })
		pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(""))}))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonUnownedPath {
			t.Fatalf("Prepare = %v, want unowned-path", err)
		}
		r2 := newRig(t, mk, func(o *rigOpts) { o.owners = "* @carol\n/svc-a/\n" }) // an explicit unowned rule
		pr2, _ := r2.pr(r2.onboarder, r2.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(""))}))
		if _, err := r2.act.Prepare(t.Context(), r2.repo, pr2); blockedReason(err) != activation.ReasonUnownedPath {
			t.Fatalf("Prepare under an ownerless rule = %v, want unowned-path", err)
		}
	})
}

// A proposal with an invalid CODEOWNERS, or whose trusted CODEOWNERS is invalid, blocks. CON-2.
func TestPrepare_InvalidCodeownersBlocks_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"CODEOWNERS": s("* @carol\n!bad @x\n")}))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonCodeownersInvalid {
			t.Fatalf("Prepare with a successor that does not parse = %v", err)
		}
		r2 := newRig(t, mk, func(o *rigOpts) { o.owners = "!bad @x\n" })
		pr2, _ := r2.pr(r2.onboarder, r2.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(""))}))
		if _, err := r2.act.Prepare(t.Context(), r2.repo, pr2); blockedReason(err) != activation.ReasonCodeownersInvalid {
			t.Fatalf("Prepare with an invalid trusted CODEOWNERS = %v", err)
		}
	})
}

// A case manifest must be protected by the trusted policy, match its pin and validate. PIP-13, CON-2.
func TestPrepare_OracleManifest_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		contractAt := func(path, pin string) *string { return s(contractYAML(oracleGate(path, pin))) }
		t.Run("valid and protected", func(t *testing.T) {
			r := newRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": manifestJSON} })
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": contractAt("oracle/cases.yaml", sum(manifestJSON))}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
		})
		t.Run("outside protected paths", func(t *testing.T) {
			r := newRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"ops/cases.yaml": manifestJSON} })
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": contractAt("ops/cases.yaml", sum(manifestJSON))}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonManifestUnprotected {
				t.Fatalf("Prepare = %v, want manifest-unprotected", err)
			}
		})
		t.Run("pin mismatch", func(t *testing.T) {
			r := newRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": manifestJSON} })
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": contractAt("oracle/cases.yaml", sum("other"))}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidManifest {
				t.Fatalf("Prepare = %v, want invalid-manifest", err)
			}
		})
		t.Run("missing manifest", func(t *testing.T) {
			r := newRig(t, mk)
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": contractAt("oracle/cases.yaml", sum(manifestJSON))}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidManifest {
				t.Fatalf("Prepare = %v, want invalid-manifest", err)
			}
		})
		t.Run("pinned but invalid", func(t *testing.T) {
			bad := `{"schema":"lightsout.oracle-cases/v1","cases":[],"boundaries":[],"covers":[]}`
			r := newRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": bad} })
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": contractAt("oracle/cases.yaml", sum(bad))}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidManifest {
				t.Fatalf("Prepare = %v, want invalid-manifest", err)
			}
		})
	})
}

// A proposal that does not validate under the install baseline blocks. CON-4, CON-3, CON-2.
func TestPrepare_InvalidProposalBlocks_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		t.Run("unregistered gate", func(t *testing.T) {
			r := newRig(t, mk, func(o *rigOpts) { o.missing = []string{"lint"} })
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
				t.Fatalf("Prepare = %v, want invalid-contracts", err)
			}
		})
		t.Run("loosening", func(t *testing.T) {
			r := newRig(t, mk)
			tree := r.edit(map[string]*string{
				".factory.yaml":       s(contractYAML(withGates(verifyGate("build", true)))),
				"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("build", false)))),
			})
			pr, _ := r.pr(r.onboarder, tree)
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
				t.Fatalf("Prepare = %v, want invalid-contracts", err)
			}
		})
		t.Run("misnamed contract file", func(t *testing.T) {
			r := newRig(t, mk)
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yml": s(contractYAML(""))}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
				t.Fatalf("Prepare = %v, want invalid-contracts", err)
			}
		})
		t.Run("not YAML", func(t *testing.T) {
			r := newRig(t, mk)
			pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": s("{{{ not yaml")}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
				t.Fatalf("Prepare = %v, want invalid-contracts", err)
			}
		})
	})
}

// A comment-only edit of a contract file is still a change: the raw bytes differ, so it needs approval. CON-2.
func TestPrepare_CommentOnlyEditNeedsApproval_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		edited := r.main["svc-a/.factory.yaml"] + "# reviewed by security\n"
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": &edited})
		pr, head := r.pr(r.carol, tree)
		plan := r.prepare(pr)
		if len(plan.Areas()) != 1 || !slices.Equal(plan.Areas()[0].Paths, []string{"svc-a/.factory.yaml"}) {
			t.Fatalf("areas = %+v", plan.Areas())
		}
		if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
			t.Fatalf("Approve before approval = %v", err)
		}
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		m := r.merge(pr, head, tree)
		if err := r.observe(m); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		if row, _ := r.repoRow(); decode[policyPayload](t, row).Generation != 2 {
			t.Errorf("generation = %d, want 2", decode[policyPayload](t, row).Generation)
		}
	})
}

// A transient forge answer is an error to retry, never a blocked plan. INTG-1.
func TestPrepare_IncompleteForgeAnswerIsAnError(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		if err := r.fg.InjectIncomplete(t.Context(), "Compare"); err != nil {
			t.Fatal(err)
		}
		_, err := r.act.Prepare(t.Context(), r.repo, pr)
		if !errors.Is(err, forge.ErrIncomplete) || blockedReason(err) != "" {
			t.Fatalf("Prepare = %v, want a plain error wrapping forge.ErrIncomplete", err)
		}
	})
}

// compareHook is a forge whose comparison answer can be rewritten by a test once hook is set, as a truncated or
// malformed answer would be.
type compareHook struct {
	*fake.Forge
	hook *func([]forge.ChangedFile) []forge.ChangedFile
}

func (c compareHook) Compare(ctx context.Context, repo forge.RepoID, baseSHA, headSHA string) ([]forge.ChangedFile, error) {
	fs, err := c.Forge.Compare(ctx, repo, baseSHA, headSHA)
	if err != nil || *c.hook == nil {
		return fs, err
	}
	return (*c.hook)(fs), nil
}

// A comparison that leaves out a changed contract file, whose bytes then differ from the default branch, blocks: the
// delta cannot be shown to be complete. A forge that knows its answer is incomplete returns an error instead. CON-2.
func TestPrepare_TruncatedCompareBlocks_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var hook func([]forge.ChangedFile) []forge.ChangedFile
		r := newRig(t, mk, func(o *rigOpts) {
			o.wrap = func(f *fake.Forge) activation.Forge { return compareHook{Forge: f, hook: &hook} }
		})
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint(), "svc-b/.factory.yaml": s(contractYAML(""))}))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); err != nil {
			t.Fatalf("Prepare with a complete comparison: %v", err)
		}
		hook = func(fs []forge.ChangedFile) []forge.ChangedFile {
			return slices.DeleteFunc(fs, func(f forge.ChangedFile) bool { return f.Path == "svc-a/.factory.yaml" })
		}
		_, err := r.act.Prepare(t.Context(), r.repo, pr)
		if blockedReason(err) != activation.ReasonBehindDefaultBranch {
			t.Fatalf("Prepare with a truncated comparison = %v, want behind-default-branch", err)
		}
	})
}

// The previous policy governs its successor: gate evidence is asked about the TRUSTED policy, so a proposal cannot
// add the gates it will be judged by. CON-6, CON-2.
func TestApprove_GateEvidenceReceivesTheTrustedPolicy_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		// The proposal adds a new mandatory gate "lint" to svc-a.
		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", true))))})
		pr, head := r.pr(r.carol, tree)
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatal(err)
		}
		// What the trusted policy requires of svc-a: the baseline's gates and the root contract's, not the proposal's.
		want := []string{"build", "secret-scan", "smoke"}
		if !slices.Equal(r.gates.mandatory, want) {
			t.Errorf("mandatory gates the evidence was asked about = %v, want %v", r.gates.mandatory, want)
		}
	})
}

// A proposal whose contracts are valid but that edits the repository's CI definitions touches protected paths too:
// a workflow-only edit is a proposal of its own, and mixed with product code it is blocked. CON-6, CON-2.
func TestPrepare_CIDefinitionsAreProtected_CON6(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"workflow only", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			wf := ".github/workflows/ci.yml"
			tree := r.edit(map[string]*string{wf: s("name: ci\n")})
			pr, head := r.pr(r.carol, tree)
			plan := r.prepare(pr)
			if len(plan.Areas()) != 1 || !slices.Equal(plan.Areas()[0].Paths, []string{wf}) {
				t.Fatalf("areas = %+v", plan.Areas())
			}
			r.approveArea(pr, r.carol, wf)
			if err := r.approve(pr, head); err != nil {
				t.Fatalf("Approve: %v", err)
			}
			if err := r.observe(r.merge(pr, head, tree)); err != nil {
				t.Fatalf("Observe: %v", err)
			}
		}},
		scenario{"workflow and product code", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{".github/workflows/ci.yml": s("name: ci\n"), "svc-a/main.go": s("package a // new\n")}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonMixed {
				t.Fatalf("Prepare = %v, want mixed", err)
			}
		}},
	)
}

// A contract file whose name differs only in case is not a contract: a proposal that adds one is blocked. CON-2.
func TestPrepare_CaseVariantContractBlocks_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.Factory.yaml": s(contractYAML(""))}))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidContracts {
			t.Fatalf("Prepare = %v, want invalid-contracts", err)
		}
	})
}

// A repo row whose contract digests are not what the active revision holds is not trusted. CON-2.
func TestPrepare_TamperedActivePolicyIsTrustedInvalid_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		row, _ := r.repoRow()
		var payload map[string]any
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		contracts, _ := payload["contracts"].([]any)
		first, _ := contracts[0].(map[string]any)
		first["sha256"] = strings.Repeat("0", 64)
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		row.Payload = raw
		if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, row, row.Version, row.CurrentRevision)
			return perr
		}); err != nil {
			t.Fatal(err)
		}
		if _, err = r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonTrustedInvalid {
			t.Fatalf("Prepare = %v, want trusted-invalid", err)
		}
	})
}

// A plan with more owner areas than one batch can authorize is blocked. CON-2.
func TestPrepare_TooManyAreasBlocks_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var owners strings.Builder
		owners.WriteString("* @carol\n")
		files := map[string]*string{}
		for i := range 65 {
			dir := fmt.Sprintf("d%02d", i)
			owners.WriteString("/" + dir + "/ @alice\n") // one rule, so one area, per directory
			files[dir+"/.factory.yaml"] = s(contractYAML(""))
		}
		r := newRig(t, mk, func(o *rigOpts) { o.owners = owners.String() })
		pr, _ := r.pr(r.onboarder, r.edit(files))
		if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonTooManyAreas {
			t.Fatalf("Prepare with 65 areas = %v, want too-many-areas", err)
		}
		delete(files, "d64/.factory.yaml")
		pr, _ = r.pr(r.onboarder, r.edit(files))
		if plan, err := r.act.Prepare(t.Context(), r.repo, pr); err != nil || len(plan.Areas()) != 64 {
			t.Fatalf("Prepare with 64 areas = %v", err)
		}
	})
}

// A path that is not a valid repository path blocks the plan, and so does a change too large to classify within the
// policy's work budget (activation maps contract.ErrTooComplex from Resolve; the contract package proves Resolve
// returns it above MaxResolvePaths, see TestResolve_BoundsAreErrors). CON-3, CON-7.
func TestPrepare_UnclassifiablePathsBlock_CON3(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"invalid path", func(t *testing.T, mk storeMaker) {
			t.Helper()
			// The fake refuses to store an invalid path, so the answer is rewritten as a forge could return it.
			var hook func([]forge.ChangedFile) []forge.ChangedFile
			r := newRig(t, mk, func(o *rigOpts) {
				o.wrap = func(f *fake.Forge) activation.Forge { return compareHook{Forge: f, hook: &hook} }
			})
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			hook = func(fs []forge.ChangedFile) []forge.ChangedFile {
				return append(fs, forge.ChangedFile{Path: "svc-a/../CODEOWNERS", Status: forge.FileModified})
			}
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonInvalidPath {
				t.Fatalf("Prepare = %v, want invalid-path", err)
			}
		}},
		scenario{"too complex", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			files := map[string]*string{}
			for i := range contract.MaxResolvePaths + 1 {
				files[fmt.Sprintf("bulk/f%05d", i)] = s("x\n")
			}
			pr, _ := r.pr(r.carol, r.edit(files))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonTooComplex {
				t.Fatalf("Prepare = %v, want too-complex", err)
			}
		}},
	)
}

// Drift also includes a default branch that no longer contains the active revision: a three-dot comparison would
// call it clean. CON-6, CON-2.
func TestPrepare_ActiveRevisionNotAnAncestorIsDrift_CON6(t *testing.T) {
	t.Parallel()
	forEachScenario(t,
		scenario{"branch rewound onto an older history", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			older := r.mainSHA()
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); err != nil {
				t.Fatalf("Prepare before the rewrite: %v", err)
			}
			// History is rewritten: main is a product-only commit on the older history, without the active revision.
			r.setMain(r.commit(older, map[string]string{
				"CODEOWNERS": r.main["CODEOWNERS"], "README.md": "rewritten\n", "svc-a/main.go": "package a\n", "svc-b/main.go": "package b\n",
			}))
			if _, err := r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonDrift {
				t.Fatalf("Prepare = %v, want drift", err)
			}
		}},
		scenario{"branch replaced by an unrelated history", func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := newRig(t, mk)
			r.bootstrap()
			pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
			orphan, err := r.fg.CommitTree(t.Context(), r.repo, nil, "orphan", entries(r.main))
			if err != nil {
				t.Fatal(err)
			}
			r.setMain(orphan)
			if _, err = r.act.Prepare(t.Context(), r.repo, pr); blockedReason(err) != activation.ReasonDrift {
				t.Fatalf("Prepare = %v, want drift", err)
			}
		}},
	)
}
