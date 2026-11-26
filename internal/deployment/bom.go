// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

var factoryVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// BOM is the bill of materials of a verified installation (NFR-8): what the install config, the deployment manifest
// and the roles' qualification records pin, with the digests that tie them together. It has no timestamp of its own,
// so the same inputs always give the same bytes.
type BOM struct {
	data []byte
}

// Marshal returns the BOM's canonical JSON: compact, fields in a fixed order, no HTML escaping, and exactly one
// trailing newline.
func (b BOM) Marshal() []byte { return slices.Clone(b.data) }

// Digest returns "sha256:" and the hex SHA-256 of [BOM.Marshal].
func (b BOM) Digest() string {
	sum := sha256.Sum256(b.data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type bomDoc struct {
	APIVersion   string `json:"apiVersion"`
	Kind         string `json:"kind"`
	Installation string `json:"installation"`
	// InstallRevision is asserted by the operator (`install verify --install-revision`): nothing checks it against git, resolving
	// it from git is follow-up work. InstallConfig is what binds the bytes: the digest of the verified install config.
	InstallRevision    string         `json:"installRevision"`
	InstallConfig      string         `json:"installConfig"`
	FactoryVersion     string         `json:"factoryVersion"`
	DeploymentManifest string         `json:"deploymentManifest"`
	Mode               Mode           `json:"mode"`
	Prerequisites      bomPrereq      `json:"prerequisites"`
	Components         []bomComponent `json:"components"`
	Roles              []bomRole      `json:"roles"`
}

type bomPrereq struct {
	Kubernetes     bomKubernetes `json:"kubernetes"`
	APIs           []bomAPI      `json:"apis"`
	SandboxClasses []bomClass    `json:"sandboxClasses"`
	WorkerPools    []string      `json:"workerPools"`
}

type bomKubernetes struct {
	Min string `json:"min"`
	Max string `json:"max,omitempty"`
}

type bomAPI struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

type bomClass struct {
	Name             string `json:"name"`
	RuntimeClassName string `json:"runtimeClassName"`
	Handler          string `json:"handler"`
	RequiresKVM      bool   `json:"requiresKVM"`
}

type bomComponent struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	File    string `json:"file,omitempty"`
	Service string `json:"service,omitempty"`
	Size    int64  `json:"size"`
	Digest  string `json:"digest"`
}

type bomRole struct {
	Role          string           `json:"role"`
	TupleDigest   string           `json:"tupleDigest"`
	Template      string           `json:"template"`
	Image         string           `json:"image"`
	Harness       install.Harness  `json:"harness"`
	Model         install.Model    `json:"model"`
	Endpoint      string           `json:"endpoint"`
	Tools         []install.Tool   `json:"tools"`
	Qualification bomQualification `json:"qualification"`
}

type bomQualification struct {
	Record        string   `json:"record"`
	SuiteRevision string   `json:"suiteRevision"`
	KeyID         string   `json:"keyId"`
	QualifiedAt   string   `json:"qualifiedAt"`
	Evidence      []string `json:"evidence"`
}

// BOM returns the bill of materials of the verified installation, built by factoryVersion (for example
// version.String()). It returns [install.ErrNoRevision] if the config has no install revision, and an error if
// factoryVersion is not a plain version string.
func (v *Verified) BOM(factoryVersion string) (BOM, error) {
	if v.cfg.Revision() == "" {
		return BOM{}, fmt.Errorf("bill of materials: %w", install.ErrNoRevision)
	}
	if !factoryVersionPattern.MatchString(factoryVersion) {
		return BOM{}, fmt.Errorf("bill of materials: factory version %s must match %s", yamlsafe.Quote(factoryVersion), factoryVersionPattern)
	}
	m := v.manifest
	k := m.Kubernetes()
	doc := bomDoc{
		APIVersion: "factory/v1alpha1", Kind: "BillOfMaterials",
		Installation: v.cfg.Installation().ID, InstallRevision: v.cfg.Revision(), InstallConfig: v.cfg.Digest(),
		FactoryVersion: factoryVersion, DeploymentManifest: v.cfg.DeploymentManifest(), Mode: m.Mode(),
		Prerequisites: bomPrereq{Kubernetes: bomKubernetes{Min: k.Min.String()}, APIs: []bomAPI{}, SandboxClasses: []bomClass{}, WorkerPools: m.WorkerPools()},
		Components:    []bomComponent{},
		Roles:         []bomRole{},
	}
	if k.Max != nil {
		doc.Prerequisites.Kubernetes.Max = k.Max.String()
	}
	for _, a := range m.APIs() {
		doc.Prerequisites.APIs = append(doc.Prerequisites.APIs, bomAPI(a))
	}
	for _, c := range m.SandboxClasses() {
		doc.Prerequisites.SandboxClasses = append(doc.Prerequisites.SandboxClasses, bomClass(c))
	}
	for _, c := range m.Components() {
		doc.Components = append(doc.Components, bomComponent{Kind: c.Kind, Name: c.Name, Version: c.Version, File: c.File, Service: c.Service, Size: c.Size, Digest: c.Digest})
	}
	records := map[string]install.AdmittedRecord{}
	for i := range v.admitted {
		records[v.admitted[i].Role] = v.admitted[i]
	}
	for _, name := range v.cfg.Roles() {
		role, _ := v.cfg.Role(name)
		rec, ok := records[name]
		if !ok {
			return BOM{}, fmt.Errorf("bill of materials: role %s has no admitted record", yamlsafe.Quote(name))
		}
		tools := role.Profile.Tools
		for i := range tools {
			slices.Sort(tools[i].Permissions)
			if tools[i].Permissions == nil {
				tools[i].Permissions = []string{}
			}
		}
		slices.SortFunc(tools, func(a, b install.Tool) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version), slices.Compare(a.Permissions, b.Permissions))
		})
		if tools == nil {
			tools = []install.Tool{}
		}
		doc.Roles = append(doc.Roles, bomRole{
			Role: name, TupleDigest: role.TupleDigest(), Template: role.Profile.Template.Digest, Image: role.Profile.Runtime.Image,
			Harness: role.Profile.Harness, Model: role.Profile.Model, Endpoint: role.Profile.Endpoint.Digest, Tools: tools,
			Qualification: bomQualification{
				Record: rec.RecordDigest, SuiteRevision: rec.SuiteRevision, KeyID: rec.KeyID,
				QualifiedAt: rec.QualifiedAt.UTC().Format(time.RFC3339), Evidence: append([]string{}, rec.Evidence...),
			},
		})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return BOM{}, fmt.Errorf("bill of materials: encode: %w", err)
	}
	return BOM{data: buf.Bytes()}, nil
}
