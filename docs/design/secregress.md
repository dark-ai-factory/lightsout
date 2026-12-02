# SEC-11 regression suite (WI-37: SEC-11)

`internal/secregress` is one integration suite for the factory's authorization, isolation and gate controls. It holds
tests only. `make test-sec11` runs it (with `LIGHTSOUT_TEST_POSTGRES_URL` set it also runs over PostgreSQL), and
`make test`, `make test-postgres` and CI run it on every pull request.

## Clauses and tests

| SEC-11 clause | Test | Also covers |
| --- | --- | --- |
| Forged approval is denied | `TestSEC11_ForgedApprovalIsDenied`, `TestSEC11_ReplayedOrMisdeliveredApprovalDoesNothing` | SEC-10 |
| Stale approval is denied | `TestSEC11_StaleOwnerApprovalIsDenied` | SEC-10, CON-8 |
| A matching approval succeeds (the positive control) | `TestSEC11_MatchingApprovalSucceeds` | SEC-10 |
| Unauthorized resume is denied | `TestSEC11_UnauthorizedResumeIsDenied` | SEC-6, SEC-10 |
| Same-name foreign check blocks | `TestSEC11_SameNameForeignCheckBlocks` (the evaluator), `TestSEC11_SameNameForeignCheckBlocksTheVerifier` (the verifier collects the evidence) | PIP-2, CON-4 |
| A coder cannot read a private fixture | `TestSEC11_CoderCannotReadPrivateFixture` | INT-6, AGT-2 |
| A failed acceptance leaks nothing | `TestSEC11_FailedAcceptanceLeaksNothing`, `TestSEC11_BadDriverReportRecordsNothing` | PIP-15, AGT-2 |

Replay coverage: a comment redelivered after the head or revision moved is denied as stale (the replay control is not
what stops it). A comment redelivered at the same lights-on revision, on a new merge group, grants nothing: the consumed
decision ID is skipped when the approval is recorded. Production does not audit that replay (it drops the consumed comment
silently), so the same-revision case now requires exactly zero denials. Recording the replay is follow-up
`replay-silent-no-audit`, which will flip the assertion to one `replayed` denial. The case also posts a fresh approval as
its positive control, so the zero successes before it come from the replay control and not from a broken setup. A resume replay is always stale before it could be a replay, because a granted halt or resume
advances the generation.

Each denial test asserts the audited reason and the decision ID, that no grant entry was appended, and that nothing
changed (no pending approval, no verify pass, the halt state unmoved). A control with a denial test and no positive control could be an
always-deny, so the suite has both.

## What is real and what is faked

Real: the store (in-memory and PostgreSQL), both audit chains, the event loop and router, authz, CODEOWNERS and its
role source, the halt service and gate, the production verifier and its lights-on and path-exception verbs
(`verify.Verifier.Verbs`, registered with the router), the install config, the contract compiler, the gate evaluator, the holdout
store (over `memholdout` or the durable PostgreSQL backend, without `AllowNonDurable`) and the acceptance scheduler and
runner. The forge is the fake forge, which is what every other suite uses.

Faked, each for a reason:

- `holdout.Verifier`: a map from credential to workload. The real one is WI-30.
- The acceptance Plans, Merges, Repairs and Pager: WI-31 supplies the real ones. The `Driver` (`driver.Layered`), `Dispatcher`
  and `Admission` (`dispatch.Pool`) and `Candidates` (`candidates.Picker`) are production code (WI-24c);
  `TestSEC11_ProductionRunnerPortsLeakNothing` runs the production Driver, Dispatcher and Admission over fake ports.
  `Candidates` stays a fake there; the Picker's logging is covered by `TestPicker_LogsNoTreeOrClaimText` in
  `internal/acceptance/candidates`. Their `Environments`, `Executors`, `Artifacts` and `Verifier` adapters are follow-up work (WI-24cb).
  The leak scan's other tests still use a fake driver.

The owner approval is not faked. The verifier is built over the plane's fake forge, store, audit log and halt gate, with
small fakes only for the sources that have no production implementation in a test: the policy (compiled from main's
contracts and CODEOWNERS and the install baseline), the install revision, the plan and proposal sources and the review
source (every reviewer approves). `serve` already wires `activation.Activator` as verify's Policy and Proposals
(`cmd/factory/verify.go`); the suite uses a small fake because driving a real first activation here is follow-up work
(`policy-source-real-activator`). So the self-authorizing CODEOWNERS and CODEOWNERS-revocation cases prove that verify takes
owners from its `PolicySource` and never from the PR head. That the `PolicySource` reads owners at the trusted activated
base is covered by `internal/activation`'s `TestIntake_SuccessorCodeownersCannotAuthorizeItself_CON2` and
`TestActive_ReturnsThePolicyAndOwnersAtTheActiveRevision_SEC10`, not by this suite. The comment names the revision `Verifier.RequiredApprovals` returns, a look
(`RereadRepo` and `RereadPullRequest`, each in a store transaction) consumes the pending approval at intent time, and
the pull request is first put in an active merge group, which the verb requires.

The foreign-check test builds the gate baseline in the identity forms the evaluator documents (`<forge>-app:<id>`,
`<repo>/<workflow path>`) instead of using the install fixture's baseline, whose workflow IDs are file names the
evaluator can never match.

## When to switch to production ports

- The production policy source (`activation.Activator`) and review source, once a real first activation can be driven
  here (`policy-source-real-activator`; `serve` already wires the Activator): replace `policySource` and
  `approvingReviews`, keep the cases, and add: a PR that edits `.factory.yaml` to drop a mandatory gate, a PR that
  rewrites CODEOWNERS, and a CODEOWNERS revocation at the same active revision.
- The WI-30 `Verifier`: replace `workloads`. The holdout cases must still hold with real credentials.
- The WI-24cb adapters (`Environments`, `Executors`, `Artifacts`, `Verifier`): replace the fakes in
  `TestSEC11_ProductionRunnerPortsLeakNothing`. Their failure text is untrusted and must never reach a surface.
- The WI-31 repair prompt: add it to the leak surfaces in `TestSEC11_FailedAcceptanceLeaksNothing`.

## Rule

A new authorization, isolation or gate control adds a case here, with a denial test and a positive control, in the same
change that adds the control.

## Not here

WI-18p (#138) owns the foreign `lightsout/verify` check-run tests.
