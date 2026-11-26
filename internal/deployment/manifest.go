// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"cmp"
	"fmt"
	"slices"
)

// Mode is how the installation runs.
type Mode string

// Modes. Hosted is Milestone A only: it exempts the NFR-8 completeness checks and needs public GitHub.
const (
	ModeDisconnected Mode = "disconnected"
	ModeHosted       Mode = "hosted"
)

// Component kinds, a closed set. A disconnected install must list at least one component of every kind in
// [CompleteKinds].
const (
	KindForge           = "forge"
	KindActionsRunner   = "actions-runner"
	KindAction          = "action"
	KindChart           = "chart"
	KindImage           = "image"
	KindGitDependency   = "git-dependency"
	KindModelWeights    = "model-weights"
	KindHarness         = "harness"
	KindTool            = "tool"
	KindScannerDB       = "scanner-db"
	KindTestFixture     = "test-fixture"
	KindTemplate        = "template"
	KindEndpoint        = "endpoint"
	ServiceFactory      = "factory"
	ServicePostgreSQL   = "postgresql"
	ServiceRegistry     = "registry"
	ServiceSnapshot     = "snapshot-store"
	ServiceKagent       = "kagent"
	ServiceAgentgateway = "agentgateway"
)

// CompleteKinds returns the kinds a disconnected manifest must list (NFR-8).
func CompleteKinds() []string {
	return []string{
		KindForge, KindActionsRunner, KindAction, KindChart, KindImage, KindGitDependency, KindModelWeights,
		KindHarness, KindTool, KindScannerDB, KindTestFixture,
	}
}

// CompleteServices returns the image services a disconnected manifest must list (NFR-8).
func CompleteServices() []string {
	return []string{ServiceFactory, ServicePostgreSQL, ServiceRegistry, ServiceSnapshot, ServiceKagent, ServiceAgentgateway}
}

// Version is a Kubernetes major.minor version.
type Version struct {
	Major, Minor int
}

// Compare returns -1, 0 or 1.
func (v Version) Compare(o Version) int {
	return cmp.Or(cmp.Compare(v.Major, o.Major), cmp.Compare(v.Minor, o.Minor))
}

// String renders "major.minor".
func (v Version) String() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

// KubernetesRange is the Kubernetes versions the installation supports. Max is nil when there is no upper bound.
type KubernetesRange struct {
	Min Version
	Max *Version
}

// API is a Kubernetes API resource the installation needs the cluster to serve. Group "" is the core group.
type API struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

// SandboxClass pins one sandbox class (RUN-2): the RuntimeClass that implements it and the handler behind it.
type SandboxClass struct {
	Name             string // gvisor or microvm
	RuntimeClassName string
	Handler          string
	RequiresKVM      bool
}

// Component is one pinned artifact. Index is its position in the manifest file.
type Component struct {
	Kind, Name, Version, File, Service, Digest string
	Size                                       int64
	Index                                      int
}

// Manifest is a validated deployment manifest. It is immutable and safe for concurrent use: every accessor returns a
// copy.
type Manifest struct {
	digest     string
	mode       Mode
	kube       KubernetesRange
	apis       []API
	classes    []SandboxClass
	pools      []string
	components []Component
}

// Digest returns "sha256:" and the hex SHA-256 of the exact bytes the manifest was parsed from.
func (m *Manifest) Digest() string { return m.digest }

// Mode returns the manifest's mode.
func (m *Manifest) Mode() Mode { return m.mode }

// Kubernetes returns the supported Kubernetes range.
func (m *Manifest) Kubernetes() KubernetesRange {
	k := m.kube
	if k.Max != nil {
		v := *k.Max
		k.Max = &v
	}
	return k
}

// APIs returns the required API resources in file order.
func (m *Manifest) APIs() []API { return slices.Clone(m.apis) }

// SandboxClasses returns the pinned sandbox classes in file order.
func (m *Manifest) SandboxClasses() []SandboxClass { return slices.Clone(m.classes) }

// SandboxClass returns the class called name.
func (m *Manifest) SandboxClass(name string) (SandboxClass, bool) {
	for _, c := range m.classes {
		if c.Name == name {
			return c, true
		}
	}
	return SandboxClass{}, false
}

// WorkerPools returns the pinned worker pools in file order.
func (m *Manifest) WorkerPools() []string { return slices.Clone(m.pools) }

// Components returns every component sorted by kind, name, version, file and digest.
func (m *Manifest) Components() []Component { return slices.Clone(m.components) }
