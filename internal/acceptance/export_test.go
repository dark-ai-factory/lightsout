// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"context"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// LedgerRowID exposes the merge ledger's row ID to the external tests.
func LedgerRowID(node string, repo forge.RepoID, number int) string {
	return ledgerRowID(node, repo, number)
}

// MaxRefundsLimit exposes the largest MaxRefunds the config accepts to the external tests.
const MaxRefundsLimit = maxRefunds

// MaxReceiptBytes exposes the receipt size bound to the external tests.
const MaxReceiptBytes = maxReceiptBytes

// MarkerLine exposes the marker line of a receipt to the external tests.
func MarkerLine(scope, event string) string { return markerLine(scope, event) }

// PostReceipt exposes postReceipt to the external tests.
func (s *Service) PostReceipt(ctx context.Context, repo forge.RepoID, issue int, scope, event, content string) error {
	return s.postReceipt(ctx, repo, issue, scope, event, content)
}

// ChargedAttempts exposes chargedAttempts to the external tests.
var ChargedAttempts = chargedAttempts

// BlockRevision exposes the revision of a runner-unavailable block to the external tests.
func BlockRevision(node string, repo forge.RepoID, issue int, runID string, attempt int) string {
	return blockRevision(node, repo, issue, runnerBlock{RunID: runID, Attempt: attempt})
}

// DifferentBlockRevision exposes differentBlockRevision to the external tests.
var DifferentBlockRevision = differentBlockRevision
