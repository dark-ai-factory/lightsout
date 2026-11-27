// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package union is the Union scheduler (PIP-5, PIP-11, FLG-3, COST-5): it collects the features whose Acceptance
// passed, and on the repository's cadence runs a train. A train picks one customer CI candidate that contains every
// accepted feature, builds the PIP-5 matrix of manifests for it, has the Union gates run once per distinct
// configuration, judges the results, and records the verdict on the train and on each feature's issue. A train
// that nothing new would join is skipped, and one whose inputs cannot be built is aborted, once, with a page.
//
// The scheduler does I/O only through the ports in ports.go, and its state is rows of kind [store.KindTrain]. It
// writes no acceptance row: it learns of a pass through [acceptance.PassObserver], in the transaction that records
// the pass. Every external effect of a re-read comes before the transaction function it returns and is idempotent,
// so a re-read that fails anywhere is simply run again (NFR-5). The design is in docs/design/union.md.
package union
