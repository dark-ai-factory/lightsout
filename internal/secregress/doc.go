// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package secregress is the one integration suite for the factory's authorization, isolation and gate controls
// (SEC-11). It holds tests only: a control that is not denied here is not done.
//
// SEC-11 names seven clauses. Each has a test, and a test fails the build if production code grants or leaks
// something the clause says must be denied:
//
//   - A forged approval is denied: [TestSEC11_ForgedApprovalIsDenied] (a bot, a comment made through an App, a writer
//     who is not an owner, a listed owner with read access only, an edited comment, a replayed comment, a hint that
//     names the wrong repository, a hint that names no command: [TestSEC11_ReplayedOrMisdeliveredApprovalDoesNothing],
//     a quoted command, another pull request's revision and a self-authorizing CODEOWNERS change).
//     Each goes through the production lights-on verb. A consumed approval redelivered at the same revision grants
//     nothing; production drops it without an audit entry, so the case pins zero audit entries today
//     (follow-up replay-silent-no-audit).
//   - A stale approval is denied: [TestSEC11_StaleOwnerApprovalIsDenied] (an old head, a granted approval redelivered
//     after the head moved, an owner removed from CODEOWNERS or who lost write access before the comment, and write-access
//     loss or an edited comment after the approval is pending).
//   - A matching approval succeeds, so the denials above are not an always-deny: [TestSEC11_MatchingApprovalSucceeds].
//   - An unauthorized resume is denied: [TestSEC11_UnauthorizedResumeIsDenied].
//   - A same-name foreign check never satisfies a mandatory gate: [TestSEC11_SameNameForeignCheckBlocks]
//     (the evaluator) and [TestSEC11_SameNameForeignCheckBlocksTheVerifier] (the verifier collects the evidence).
//   - A coder cannot read private holdout fixtures: [TestSEC11_CoderCannotReadPrivateFixture].
//   - A failed acceptance run leaks nothing private: [TestSEC11_FailedAcceptanceLeaksNothing],
//     [TestSEC11_BadDriverReportRecordsNothing] and [TestSEC11_ProductionRunnerPortsLeakNothing] (the production runner,
//     driver and dispatcher).
//
// Whatever can run for real does. The fake forge is the forge. The store is the in-memory store and, when
// LIGHTSOUT_TEST_POSTGRES_URL is set, PostgreSQL (make test-postgres). The audit chains, the event loop and router,
// authz, CODEOWNERS, the halt service, the verifier and its lights-on verb, the contract compiler, the gate evaluator, the holdout store and the acceptance
// scheduler and runner are the production code.
//
// Some things are faked, each because its production counterpart does not exist yet or is not wired:
//
//   - holdout.Verifier: a map from credential to workload. WI-30 supplies the real one.
//   - The acceptance Plans, Merges, Repairs and Pager: WI-31 supplies the real ones. The Driver (Layered), Dispatcher
//     and Admission (dispatch.Pool) are production code (WI-24c) and run in [TestSEC11_ProductionRunnerPortsLeakNothing]
//     over fake ports. Candidates stays a fake there; the Picker's logging is covered by TestPicker_LogsNoTreeOrClaimText
//     in internal/acceptance/candidates. The Environments, Executors, Artifacts and Verifier adapters are follow-up
//     work (WI-24cb). The other leak tests still use a fake driver.
//   - The verifier's policy, install, plan, proposal and review sources: small fakes that feed the production
//     [verify.Verifier]. serve already wires activation.Activator as verify's Policy and Proposals
//     (cmd/factory/verify.go), but driving a real first activation here is follow-up work
//     (policy-source-real-activator). So the self-authorizing CODEOWNERS and CODEOWNERS-revocation cases prove only
//     that verify takes owners from its PolicySource and never from the PR head. That the PolicySource reads owners at
//     the trusted activated base is covered by internal/activation's
//     TestIntake_SuccessorCodeownersCannotAuthorizeItself_CON2 and
//     TestActive_ReturnsThePolicyAndOwnersAtTheActiveRevision_SEC10, not by this suite. The owner approval itself is
//     the production lights-on verb, [verify.Verifier.Verbs], not a stand-in.
package secregress
