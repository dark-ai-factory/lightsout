// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// Backend is a backend under test with the audit source its Store reports into.
type Backend struct {
	// Backend is the holdout backend. It may be a [holdout.DurableBackend]; the suite then builds a Store that
	// requires durability.
	Backend holdout.Backend
	// Audit is the Store's configured auditor: denials, refusals and read-path entries go to it. Success entries of
	// a write go to the write transaction's own [holdout.Auditor] when it has one.
	Audit holdout.Auditor
	// TxAuditor declares that the backend's write transaction is a [holdout.Auditor], so its success entries commit
	// with the state. The suite checks the declaration against the backend and records a problem when they differ,
	// so the commit-time failure case cannot be skipped silently.
	TxAuditor bool
	// Entries returns every audit entry the backend's chains hold, including entries the transaction auditor
	// committed. It is ordered within each audit chain only: a backend with more than one chain concatenates them,
	// so a scenario must not compare positions across chains.
	Entries func(t *testing.T) []audit.Entry
}

// NewBackend returns a fresh, empty Backend for one scenario. clock is the scenario's clock; the audit log must
// stamp entries with it. The scenario owns the Backend until t ends.
type NewBackend func(t *testing.T, clock func() time.Time) Backend

// scenarios holds the backend factory the scenario methods build their Backend from. The scenarios are methods
// rather than helper-style functions so a failure reports the assertion's own line, not the harness's.
type scenarios struct{ nb NewBackend }

// Run runs every scenario as a parallel subtest of t, each over a Backend of its own from newBackend.
//
// A test that holds a Backend from the factory must (i) not open another Backend while it or any ancestor test holds
// one, (ii) not start a parallel subtest, at any depth, and (iii) call t.Parallel(), if at all, before it opens a
// Backend. Otherwise a factory that blocks on a cap, such as the PostgreSQL suite's, could wait on a test that waits
// on it: the cleanup of a test with parallel subtests runs only after them. Run enforces (i) at runtime and fails the
// test that breaks it. A source check in this package's tests checks (ii) and (iii) on a best-effort basis. The PostgreSQL suite
// also bounds its cap wait, so a breach that slips through fails the test instead of hanging the package.
func Run(t *testing.T, newBackend NewBackend) {
	t.Helper()
	h := &backendHolders{names: map[string]bool{}}
	s := scenarios{nb: h.guard(newBackend)}
	t.Run("AbandonedAttemptNeverRecordsAfterAClockStep", s.abandonedAttemptNeverRecordsAfterAClockStep)
	t.Run("AbandonmentIsAuditedOnceAndOnlyForOpenedAttempts", s.abandonmentIsAuditedOnceAndOnlyForOpenedAttempts)
	t.Run("ApprovalClearsTheLastRejection", s.approvalClearsTheLastRejection)
	t.Run("ApprovalWithBundleOnlyScenarios", s.approvalWithBundleOnlyScenarios)
	t.Run("Approval_ReleasedAttemptDoesNotBlockSuccessor", s.approvalReleasedAttemptDoesNotBlockSuccessor)
	t.Run("Approve_AbandonedEntryFlushedAfterIntentLookup", s.approveAbandonedEntryFlushedAfterIntentLookup)
	t.Run("AssignmentReuseDefeatedAndRunnersAreBound", s.assignmentReuseDefeatedAndRunnersAreBound)
	t.Run("AttestCoverage", s.attestCoverage)
	t.Run("AttestCoverageOnUnusableRevisionRefused", s.attestCoverageOnUnusableRevisionRefused)
	t.Run("AttestationBounds", s.attestationBounds)
	t.Run("AttestationCarriesDisclosedCasesIntoRenamedSuccessor", s.attestationCarriesDisclosedCasesIntoRenamedSuccessor)
	t.Run("AttestationIndependentMonotonicAndCarriedForward", s.attestationIndependentMonotonicAndCarriedForward)
	t.Run("AuditEntriesHoldNoPrivateBytes", s.auditEntriesHoldNoPrivateBytes)
	t.Run("AuditSurvivesCancelledCaller", s.auditSurvivesCancelledCaller)
	t.Run("BackendErrorsAreNotDenials", s.backendErrorsAreNotDenials)
	t.Run("BadBlobsReleaseNothing", s.badBlobsReleaseNothing)
	t.Run("BlockingClearsWhenTheHeadIsEligible", s.blockingClearsWhenTheHeadIsEligible)
	t.Run("BuffersAreNotAliased", s.buffersAreNotAliased)
	t.Run("CapRefusalsReadNoBackend", s.capRefusalsReadNoBackend)
	t.Run("FirstBindCommitFailureLeavesNoNode", s.firstBindCommitFailureLeavesNoNode)
	t.Run("ProposeRefusalsNeverNameTheUnboundNode", s.proposeRefusalsNeverNameTheUnboundNode)
	t.Run("SuiteAttrIsNotTruncated", s.suiteAttrIsNotTruncated)
	t.Run("UnboundSuiteSuccessUsesRepoSubject", s.unboundSuiteSuccessUsesRepoSubject)
	t.Run("ConcurrentOpenSucceedsOnce", s.concurrentOpenSucceedsOnce)
	t.Run("ConcurrentProposeForksNothing", s.concurrentProposeForksNothing)
	t.Run("CorrectionMustCiteThisRevisionsFailedRun", s.correctionMustCiteThisRevisionsFailedRun)
	t.Run("CorrectionOfUnfrozenRevisionRefused", s.correctionOfUnfrozenRevisionRefused)
	t.Run("DenialsAreAudited", s.denialsAreAudited)
	t.Run("DeniedCallerDrivesNoIssueLookup", s.deniedCallerDrivesNoIssueLookup)
	t.Run("EligibleNeedsCurrentIntentAndAttestation", s.eligibleNeedsCurrentIntentAndAttestation)
	t.Run("ExpiryBoundary", s.expiryBoundary)
	t.Run("FailedAuditReleasesNothing", s.failedAuditReleasesNothing)
	t.Run("FencedFailureNeedsNoForge", s.fencedFailureNeedsNoForge)
	t.Run("FencedAttemptMayStillReportAFailure", s.fencedAttemptMayStillReportAFailure)
	t.Run("FencedAttempts", s.fencedAttempts)
	t.Run("FileBlobsAreSeparateAndChecked", s.fileBlobsAreSeparateAndChecked)
	t.Run("FlushIsTheLastStepOfEveryWrite", s.flushIsTheLastStepOfEveryWrite)
	t.Run("FreezeAndCorrection", s.freezeAndCorrection)
	t.Run("FreezeBypass_FailureAfterSupersedeAttempt", s.freezeBypassFailureAfterSupersedeAttempt)
	t.Run("FreezeBypass_PreProposedSuccessor", s.freezeBypassPreProposedSuccessor)
	t.Run("FrozenStaysFrozenAfterIntentChange", s.frozenStaysFrozenAfterIntentChange)
	t.Run("GrantAuditMatchesWhatIsStored", s.grantAuditMatchesWhatIsStored)
	t.Run("HostilePathSpellingsRefused", s.hostilePathSpellingsRefused)
	t.Run("IssueNodeBoundOnce", s.issueNodeBoundOnce)
	t.Run("IssueSubjectIsNode", s.issueSubjectIsNode)
	t.Run("IssueGrantValidation", s.issueGrantValidation)
	t.Run("IssueGrant_AllowedAgainAfterSuccessorRejected", s.issueGrantAllowedAgainAfterSuccessorRejected)
	t.Run("IssueGrant_CorrectionPendingRefusesFrozenParent", s.issueGrantCorrectionPendingRefusesFrozenParent)
	t.Run("IssueGrant_GrantBeforeProposalStillOpens", s.issueGrantGrantBeforeProposalStillOpens)
	t.Run("IssueGrant_NonProposedHeadFailsClosed", s.issueGrantNonProposedHeadFailsClosed)
	t.Run("IssueGrant_PersistsSwitchKeyAndCanonicalConfig", s.issueGrantPersistsSwitchKeyAndCanonicalConfig)
	t.Run("IssueGrant_SuccessorPendingRefusesReplacementAndNewRuns", s.issueGrantSuccessorPendingRefusesReplacementAndNewRuns)
	t.Run("LateOutcomeRefused", s.lateOutcomeRefused)
	t.Run("LayerCapsRefuseUnknownAndOverCap", s.layerCapsRefuseUnknownAndOverCap)
	t.Run("LeakCheck", s.leakCheck)
	t.Run("LeakCheckByReviewer", s.leakCheckByReviewer)
	t.Run("LeakCheckEmptyFiles", s.leakCheckEmptyFiles)
	t.Run("LeakCheck_PublicPathsUseRepoRule", s.leakCheckPublicPathsUseRepoRule)
	t.Run("Lifecycle", s.lifecycle)
	t.Run("MaxRunDurationRequired", s.maxRunDurationRequired)
	t.Run("MetadataCapAtAndPastLimit", s.metadataCapAtAndPastLimit)
	t.Run("MismatchErrorDoesNotEchoBundleOnlyIDs", s.mismatchErrorDoesNotEchoBundleOnlyIDs)
	t.Run("MissingRecordsFailClosed", s.missingRecordsFailClosed)
	t.Run("NoReplacementAttemptAfterAnOutcome", s.noReplacementAttemptAfterAnOutcome)
	t.Run("OpenAfterSupersedeDenied", s.openAfterSupersedeDenied)
	t.Run("OpenPinned_DeniedBeforeRead", s.openPinnedDeniedBeforeRead)
	t.Run("OpenPinned_MatchingPinsOpens", s.openPinnedMatchingPinsOpens)
	t.Run("OpenPinned_MismatchDeniedWithoutOpening", s.openPinnedMismatchDeniedWithoutOpening)
	t.Run("OpenPinned_MismatchDoesNotBlockSuccessor", s.openPinnedMismatchDoesNotBlockSuccessor)
	t.Run("OpenPinned_OtherRefusalsTakePrecedenceOverPins", s.openPinnedOtherRefusalsTakePrecedenceOverPins)
	t.Run("OpenPinned_PinsCheckedBeforeIntentCheck", s.openPinnedPinsCheckedBeforeIntentCheck)
	t.Run("OpenPinned_SwappedSwitchKeyRefusedUnopened", s.openPinnedSwappedSwitchKeyRefusedUnopened)
	t.Run("Open_DurableWithoutRowsTxFailsClosed", s.openDurableWithoutRowsTxFailsClosed)
	t.Run("Open_HaltReadFailsClosed", s.openHaltReadFailsClosed)
	t.Run("Open_HaltReadInWriteTx", s.openHaltReadInWriteTx)
	t.Run("Open_HaltedOpensNothing", s.openHaltedOpensNothing)
	t.Run("Open_ReaderCarriesRunPins", s.openReaderCarriesRunPins)
	t.Run("Open_RefusalBeforeHaltRead", s.openRefusalBeforeHaltRead)
	t.Run("Open_RefusedAfterPinsRelease", s.openRefusedAfterPinsRelease)
	t.Run("OutcomeBounds", s.outcomeBounds)
	t.Run("OutcomeValidation", s.outcomeValidation)
	t.Run("PassedAttemptDoesNotBlock", s.passedAttemptDoesNotBlock)
	t.Run("ProposeBounds", s.proposeBounds)
	t.Run("ProposeCAS", s.proposeCAS)
	t.Run("ProposeRejectsCollidingPaths", s.proposeRejectsCollidingPaths)
	t.Run("ProposeValidation", s.proposeValidation)
	t.Run("Propose_PathBoundMatchesStorable", s.proposePathBoundMatchesStorable)
	t.Run("Propose_RefusesC1Controls", s.proposeRefusesC1Controls)
	t.Run("Propose_RefusesLineSeparators", s.proposeRefusesLineSeparators)
	t.Run("Propose_ShortNameRuleIsAnchored", s.proposeShortNameRuleIsAnchored)
	t.Run("QEAndReviewerNeedThisSuitesAssignment", s.qeAndReviewerNeedThisSuitesAssignment)
	t.Run("MismatchedStoredSuiteFailsClosed", s.mismatchedStoredSuiteFailsClosed)
	t.Run("ReadIntentFailureIsAnError", s.readIntentFailureIsAnError)
	t.Run("Reader_BindingsAreCopies", s.readerBindingsAreCopies)
	t.Run("RecordOutcome_DurableBackendWithoutRowsTxFailsClosedEvenWithAllowNonDurable", s.recordOutcomeDurableBackendWithoutRowsTxFailsClosedEvenWithAllowNonDurable)
	t.Run("RecordOutcome_DurableWithoutRowsTxFailsClosed", s.recordOutcomeDurableWithoutRowsTxFailsClosed)
	t.Run("RecordOutcome_HaltReadFailsClosed", s.recordOutcomeHaltReadFailsClosed)
	t.Run("RecordOutcome_HaltReadInWriteTx", s.recordOutcomeHaltReadInWriteTx)
	t.Run("RecordOutcome_HaltedRecordsNothing", s.recordOutcomeHaltedRecordsNothing)
	t.Run("RecordOutcome_HaltedRefusalReleasesFenced", s.recordOutcomeHaltedRefusalReleasesFenced)
	t.Run("RecordOutcome_RefusalBeforeHaltRead", s.recordOutcomeRefusalBeforeHaltRead)
	t.Run("RecordOutcome_RefusedAfterRelease", s.recordOutcomeRefusedAfterRelease)
	t.Run("RecordOutcome_SymptomsValidated", s.recordOutcomeSymptomsValidated)
	t.Run("RefusalForInvalidSuiteIsAudited", s.refusalForInvalidSuiteIsAudited)
	t.Run("RefusalsAreAudited", s.refusalsAreAudited)
	t.Run("RejectAcceptsOnlyApprovedPublicIDs", s.rejectAcceptsOnlyApprovedPublicIDs)
	t.Run("RejectNamesAtMostMaxScenarios", s.rejectNamesAtMostMaxScenarios)
	t.Run("RejectReasonStaysOutOfTheAuditLog", s.rejectReasonStaysOutOfTheAuditLog)
	t.Run("RejectedBundleCannotBeProposedAgain", s.rejectedBundleCannotBeProposedAgain)
	t.Run("ReleaseAttempt_AllowedWhileHalted", s.releaseAttemptAllowedWhileHalted)
	t.Run("ReleaseAttempt_Denials", s.releaseAttemptDenials)
	t.Run("ReleaseAttempt_EndsOpenedAttempt", s.releaseAttemptEndsOpenedAttempt)
	t.Run("ReleaseAttempt_NonRunnerRolesDenied", s.releaseAttemptNonRunnerRolesDenied)
	t.Run("ReleaseAttempt_RepeatIsIdempotent", s.releaseAttemptRepeatIsIdempotent)
	t.Run("ReleaseAttempt_RunnerCannotClaimPinsOrUnknownCause", s.releaseAttemptRunnerCannotClaimPinsOrUnknownCause)
	t.Run("ReplacementMustKeepThePinnedInputs", s.replacementMustKeepThePinnedInputs)
	t.Run("ReturnedFilesComeFromMetadataAndTheAddressIsChecked", s.returnedFilesComeFromMetadataAndTheAddressIsChecked)
	t.Run("ReviewChecksBoundScenariosAgainstApproved", s.reviewChecksBoundScenariosAgainstApproved)
	t.Run("ReviewIndependenceAndAuthority", s.reviewIndependenceAndAuthority)
	t.Run("ReviewRejectNeedsIDs", s.reviewRejectNeedsIDs)
	t.Run("ReviewRejectReturnsMismatchedIDs", s.reviewRejectReturnsMismatchedIDs)
	t.Run("LimitErrorFailsClosed", s.limitErrorFailsClosed)
	t.Run("LimitOutOfRangeFailsClosed", s.limitOutOfRangeFailsClosed)
	t.Run("NoLimitReadBelowBase", s.noLimitReadBelowBase)
	t.Run("ProposeLimitRaiseReopensCorrection", s.proposeLimitRaiseReopensCorrection)
	t.Run("StatusDeniedReadsNoLimit", s.statusDeniedReadsNoLimit)
	t.Run("StatusLimitReadAfterSnapshot", s.statusLimitReadAfterSnapshot)
	t.Run("StatusReportsLimit", s.statusReportsLimit)
	t.Run("StatusHeadNumberIsStablePerRevision", s.statusHeadNumberIsStablePerRevision)
	t.Run("StatusBrokenParentChainFailsClosed", s.statusBrokenParentChainFailsClosed)
	t.Run("StatusIntentFailureIsAnError", s.statusIntentFailureIsAnError)
	t.Run("StuckNeedsSuccessor", s.stuckNeedsSuccessor)
	t.Run("StuckPredicate", s.stuckPredicate)
	t.Run("RevisionCapAtAndPastLimit", s.revisionCapAtAndPastLimit)
	t.Run("RevisionCapRefusesCorrection", s.revisionCapRefusesCorrection)
	t.Run("RunRecord_ValidateSwitchFields", s.runRecordValidateSwitchFields)
	t.Run("RunResult_DeniedBeforeRead", s.runResultDeniedBeforeRead)
	t.Run("RunResult_Finality", s.runResultFinality)
	t.Run("RunResult_OtherRepoIsNotFound", s.runResultOtherRepoIsNotFound)
	t.Run("RunResult_ReleasedFencedAttemptDoesNotBlockPass", s.runResultReleasedFencedAttemptDoesNotBlockPass)
	t.Run("RunResult_SettleMakesPassFinal", s.runResultSettleMakesPassFinal)
	t.Run("Run_AuditFlushWithoutTxAuditor", s.runAuditFlushWithoutTxAuditor)
	t.Run("Run_AuditFlushedOnlyOnCommit", s.runAuditFlushedOnlyOnCommit)
	t.Run("Run_CommitConflictIsAudited", s.runCommitConflictIsAudited)
	t.Run("RunnerDenialReasonsAreAudited", s.runnerDenialReasonsAreAudited)
	t.Run("RunnerGrantAbuse", s.runnerGrantAbuse)
	t.Run("RunnerLookupHasNoExistenceOracle", s.runnerLookupHasNoExistenceOracle)
	t.Run("RunnerPathsDoNoIssueLookup", s.runnerPathsDoNoIssueLookup)
	t.Run("RunnerUpdateFailureIsAudited", s.runnerUpdateFailureIsAudited)
	t.Run("SEC11_DeniedCallersUniformAndNoBackendRead", s.sec11DeniedCallersUniformAndNoBackendRead)
	t.Run("SEC11_RolesNotListedAreDeniedEverywhere", s.sec11RolesNotListedAreDeniedEverywhere)
	t.Run("SEC11_UnauditableRepoDenialIsAudited", s.sec11UnauditableRepoDenialIsAudited)
	t.Run("SchedulerRun_UnknownRunIsNotADenial", s.schedulerRunUnknownRunIsNotADenial)
	t.Run("SettleRun_LateFailureRefusedAfterSettle", s.settleRunLateFailureRefusedAfterSettle)
	t.Run("StagedAuditPairsWithState", s.stagedAuditPairsWithState)
	t.Run("StaleMarkIsPermanentOnReapproval", s.staleMarkIsPermanentOnReapproval)
	t.Run("StaleAndPendingIntentBlock", s.staleAndPendingIntentBlock)
	t.Run("Status", s.status)
	t.Run("StatusDeniedUniformly", s.statusDeniedUniformly)
	t.Run("StatusRefusesAnInvalidSuite", s.statusRefusesAnInvalidSuite)
	t.Run("StatusSuiteIssueRange", s.statusSuiteIssueRange)
	t.Run("UnresolvedIssueRefusesPropose", s.unresolvedIssueRefusesPropose)
	t.Run("UpdateFailureIsAudited", s.updateFailureIsAudited)
	t.Run("ViewFailureIsAudited", s.viewFailureIsAudited)
	t.Run("WedgedAttemptUnblocksAfterReportDeadline", s.wedgedAttemptUnblocksAfterReportDeadline)
}
