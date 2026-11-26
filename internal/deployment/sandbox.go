// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import "slices"

// The two sandbox class names (RUN-2). They equal runtime.IsolationGVisor and runtime.IsolationMicroVM, which a test
// asserts: this package must not import the runtime.
const (
	ClassGVisor  = "gvisor"
	ClassMicroVM = "microvm"
)

// kataHandlers is the exact set of Kata Containers runtime handlers that run a pod in a microVM. A prefix match is not
// enough: kata-runc and kata-crun style names exist for plain containers inside the Kata shim, and a name is only a
// sandbox if it is listed here.
var kataHandlers = []string{
	"kata", "kata-fc", "kata-qemu", "kata-clh", "kata-dragonball",
	"kata-qemu-tdx", "kata-qemu-snp", "kata-qemu-sev", "kata-qemu-se",
}

// SandboxHandler reports whether a RuntimeClass handler really is the sandbox of class (RUN-2). It is an allowlist: a
// gvisor class accepts runsc or gvisor, a microvm class accepts exactly kata, kata-fc, kata-qemu, kata-clh, kata-dragonball, kata-qemu-tdx, kata-qemu-snp,
// kata-qemu-sev and kata-qemu-se, and everything else is false, including kata-runc, kata-crun, runc, crun, youki, nvidia, sysbox-runc, io.containerd.runc.v2 and "". An
// unknown handler therefore fails closed: a plain container runtime can never be labelled a sandbox.
func SandboxHandler(class, handler string) bool {
	switch class {
	case ClassGVisor:
		return handler == "runsc" || handler == "gvisor"
	case ClassMicroVM:
		return slices.Contains(kataHandlers, handler)
	}
	return false
}
