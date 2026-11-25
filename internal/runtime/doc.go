// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package runtime is the factory-side session interface (RUN-8) and the [Launcher] that every agent session starts
// through.
//
// A [Runtime] knows how to start, stop and observe one sandboxed agent session. Only an adapter under this package
// knows what the runtime behind it is (kagent today, in internal/runtime/kagent). The factory talks to the
// interfaces here and never imports an adapter, which TestKagentOnlyInAdapter enforces.
//
// The [Launcher] is the only way a session starts. It checks, in order, that the install config has a revision
// (RUN-1), that the role is admitted (NFR-2), then audits the admission, starts the session through the Runtime,
// refuses a session that is not in a gVisor or microVM sandbox (RUN-2), runs a different image than the one
// qualified (RUN-6) or has no valid workload identity (RUN-5), and audits the start. A launch that cannot be audited
// does not run. The [Session] it returns audits every tool call, model call and repo write the runtime reports, with
// the identity and template version fixed at launch and the change or issue the session works on (AGT-6, RUN-5).
package runtime
