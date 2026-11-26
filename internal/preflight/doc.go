// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package preflight checks, before the factory serves, that an installation can run (RUN-9): that the install config,
// the deployment manifest and the mirror agree (RUN-1, NFR-8), that every enabled role is admitted (NFR-2), that the
// cluster meets the manifest's prerequisites and places sessions in the sandbox classes the manifest pins (RUN-2), and
// that a real, throwaway session of every role starts, is sandboxed and stops.
//
// [Offline] needs no cluster. [Run] adds the cluster checks and the session probes. Both return a [Report] of named
// checks, every one of which is reported, not only the first failure, so one run tells an operator everything that
// is wrong. A cancelled context is an error, never a failed check.
//
// The cluster, the placements and the prober are interfaces defined here and implemented by adapters, so the package
// imports neither Kubernetes nor kagent. Everything they return is untrusted (SEC-1): text from them reaches a
// report only escaped, and a name they supply becomes part of a check name only if it is a DNS-1123 name.
package preflight
