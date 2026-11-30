// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import "github.com/elliott-davis/lightsout/internal/forge"

// LedgerRowID exposes the merge ledger's row ID to the external tests.
func LedgerRowID(node string, repo forge.RepoID, number int) string {
	return ledgerRowID(node, repo, number)
}
