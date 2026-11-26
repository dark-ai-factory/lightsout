// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package kagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Placement reports where kagent places the role's sessions: the adapter's namespace, the WorkerPool the role's
// Agent runs on, and the sandbox classes that pool lists with the RuntimeClass of each, in the pool's order (the
// first is its default). It walks Agent, Harness and WorkerPool exactly as Start does, with the same lookups and
// refusals, but judges nothing: a pool that lists no class, a class name that is not a sandbox and a RuntimeClass
// that does not match its name are all reported as they are. Preflight compares the report with the deployment
// manifest (RUN-2, RUN-9). Everything in it is untrusted (SEC-1).
//
// The JSON path read beyond Start's is WorkerPool spec.sandboxClasses[].runtimeClassName (ate.dev/v1).
func (a *Adapter) Placement(ctx context.Context, role string) (runtime.Placement, error) {
	agent, ok := a.cfg.Agents[role]
	if !ok {
		return runtime.Placement{}, fmt.Errorf("kagent placement: %w: %s", ErrUnknownRole, yamlsafe.Quote(role))
	}
	in, pool, err := a.walk(ctx, ResourceReference{Namespace: a.cfg.Namespace, Name: agent}, nil)
	if err != nil {
		return runtime.Placement{}, fmt.Errorf("kagent placement: inspect agent: %w", err)
	}
	var poolDoc struct {
		Metadata *struct {
			ResourceVersion *string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec *struct {
			SandboxClasses []struct {
				Name             string `json:"name"`
				RuntimeClassName string `json:"runtimeClassName"`
			} `json:"sandboxClasses"`
		} `json:"spec"`
	}
	if err = json.Unmarshal(pool.Resource.Value, &poolDoc); err != nil {
		return runtime.Placement{}, fmt.Errorf("kagent placement: decode worker pool resource: %w", err)
	}
	if poolDoc.Metadata == nil || poolDoc.Metadata.ResourceVersion == nil || *poolDoc.Metadata.ResourceVersion == "" {
		return runtime.Placement{}, errors.New("kagent placement: worker pool resource has no metadata.resourceVersion")
	}
	if poolDoc.Spec == nil {
		return runtime.Placement{}, errors.New("kagent placement: worker pool resource has no spec")
	}
	out := runtime.Placement{Namespace: a.cfg.Namespace, Pool: in.workerPool}
	for _, c := range poolDoc.Spec.SandboxClasses {
		out.Classes = append(out.Classes, runtime.PlacementClass{Name: c.Name, RuntimeClassName: c.RuntimeClassName})
	}
	return out, nil
}
