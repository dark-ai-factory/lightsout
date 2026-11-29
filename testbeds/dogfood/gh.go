// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// GH runs one GitHub call with the owner's credentials. In the testbed it is the gh CLI. It stands in for the human
// owner, never for the factory.
type GH interface {
	// Do runs a REST call. A non-2xx answer is an error; the body, when there is one, is returned with it.
	Do(ctx context.Context, method, path string, body []byte) ([]byte, error)
	// GraphQL runs a query or mutation. The body is returned with any error, so a caller can read the GraphQL errors.
	GraphQL(ctx context.Context, query string, vars map[string]any) ([]byte, error)
}

// ExecGH is the gh CLI.
type ExecGH struct{ Bin string }

func (e ExecGH) bin() string {
	if e.Bin == "" {
		return "gh"
	}
	return e.Bin
}

// Do runs `gh api -X METHOD path`, sending body on stdin when there is one.
func (e ExecGH) Do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	args := []string{"api", "-X", method, path}
	if body != nil {
		args = append(args, "--input", "-")
	}
	return e.run(ctx, fmt.Sprintf("gh api %s %s", method, path), args, body)
}

// GraphQL runs `gh api graphql --input -` with the query and variables as JSON.
func (e ExecGH) GraphQL(ctx context.Context, query string, vars map[string]any) ([]byte, error) {
	in, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, fmt.Errorf("encode graphql request: %w", err)
	}
	return e.run(ctx, "gh api graphql", []string{"api", "graphql", "--input", "-"}, in)
}

func (e ExecGH) run(ctx context.Context, what string, args []string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, e.bin(), args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("%s: %w: %s", what, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
