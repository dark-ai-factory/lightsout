// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

// verifyArgs returns the arguments of "install <cmd>" for a bundle written to disk.
func verifyArgs(t *testing.T, cmd string, b deploymenttest.Bundle) []string {
	t.Helper()
	return []string{"install", cmd, "--mirror", b.Dir, "--install-revision", deploymenttest.Revision, writeInstall(t, string(b.InstallYAML))}
}

func newBundle(t *testing.T, opts ...deploymenttest.Option) deploymenttest.Bundle {
	t.Helper()
	return deploymenttest.NewBundle(t, []byte(installYAML(t)), opts...)
}

func TestInstallVerify_OK(t *testing.T) { // RUN-1
	t.Parallel()
	out, _, err := runCLI(t, verifyArgs(t, "verify", newBundle(t))...)
	if err != nil {
		t.Fatalf("install verify = %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if lines[len(lines)-1] != "ok (offline checks only; cluster preflight not run)" || !strings.Contains(out, "ok admission:coder\n") || strings.Contains(out, "fail ") {
		t.Errorf("stdout:\n%s", out)
	}
}

func TestInstallVerify_ReportsFailures(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	var fixture deployment.Component
	for _, c := range b.Manifest.Components() {
		if c.Kind == deployment.KindTestFixture {
			fixture = c
		}
	}
	b.DropBlob(t, fixture.Digest)
	out, _, err := runCLI(t, verifyArgs(t, "verify", b)...)
	if err == nil || !strings.Contains(err.Error(), "1 failed check") {
		t.Fatalf("install verify err = %v", err)
	}
	if want := "fail component:" + strconv.Itoa(fixture.Index) + ": not-in-mirror"; !strings.Contains(out, want) {
		t.Errorf("stdout lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "offline checks only") {
		t.Error("a failed verification printed ok")
	}
}

func TestInstallVerify_RequiresMirrorAndRevision(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	file := writeInstall(t, string(b.InstallYAML))
	for name, args := range map[string][]string{
		"no mirror":    {"install", "verify", "--install-revision", deploymenttest.Revision, file},
		"no revision":  {"install", "verify", "--mirror", b.Dir, file},
		"no file":      {"install", "verify", "--mirror", b.Dir, "--install-revision", deploymenttest.Revision},
		"bad revision": {"install", "verify", "--mirror", b.Dir, "--install-revision", "main", file},
		"two files":    {"install", "verify", "--mirror", b.Dir, "--install-revision", deploymenttest.Revision, file, file},
	} {
		if _, _, err := runCLI(t, args...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestInstallBOM_WritesBOM(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	out, _, err := runCLI(t, verifyArgs(t, "bom", b)...)
	if err != nil {
		t.Fatalf("install bom = %v", err)
	}
	if !strings.HasSuffix(out, "}\n") || strings.Count(out, "\n") != 1 {
		t.Errorf("the BOM must be one line with one trailing newline: %.80q", out)
	}
	var doc struct {
		Kind            string `json:"kind"`
		InstallRevision string `json:"installRevision"`
		InstallConfig   string `json:"installConfig"`
		Roles           []struct {
			Role string `json:"role"`
		} `json:"roles"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if doc.Kind != "BillOfMaterials" || doc.InstallRevision != deploymenttest.Revision || doc.InstallConfig != b.Config.Digest() {
		t.Errorf("BOM header = %+v", doc)
	}
	var roles []string
	for _, r := range doc.Roles {
		roles = append(roles, r.Role)
	}
	if got, want := strings.Join(roles, ","), strings.Join(b.Config.Roles(), ","); got != want {
		t.Errorf("roles = %s, want %s", got, want)
	}
}

func TestInstallBOM_RefusesUnverified(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t, deploymenttest.WithoutKind(deployment.KindForge))
	out, errOut, err := runCLI(t, verifyArgs(t, "bom", b)...)
	if err == nil {
		t.Fatal("install bom wrote a BOM for an incomplete installation")
	}
	if out != "" {
		t.Errorf("stdout = %.80q, want nothing", out)
	}
	if !strings.Contains(errOut, "fail incomplete:forge") {
		t.Errorf("stderr lacks the report:\n%s", errOut)
	}
}

func TestInstallBOM_RequiresRevision(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	if _, _, err := runCLI(t, "install", "bom", "--mirror", b.Dir, writeInstall(t, string(b.InstallYAML))); err == nil {
		t.Error("install bom without --install-revision succeeded")
	}
}

// installGitHub is a fake GitHub that answers the two requests "install verify" makes, and counts every request.
type installGitHub struct {
	srv      *httptest.Server
	requests atomic.Int64
	perms    map[string]string
	events   []string
	suspend  string
	auth     atomic.Value // the Authorization header of the last request
}

func newInstallGitHub(t *testing.T) *installGitHub {
	t.Helper()
	g := &installGitHub{perms: maps.Clone(github.FactoryNeeds().Permissions), events: slices.Clone(github.FactoryNeeds().Events)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) {
		g.auth.Store(r.Header.Get("Authorization"))
		fmt.Fprintf(w, `{"id":%s,"slug":"lightsout-factory"}`, serveAppID)
	})
	mux.HandleFunc("GET /app/installations/{id}", func(w http.ResponseWriter, r *http.Request) {
		doc := map[string]any{
			"id": json.Number(r.PathValue("id")), "app_id": json.Number(serveAppID), "permissions": g.perms, "events": g.events,
			"repository_selection": "selected",
		}
		if g.suspend != "" {
			doc["suspended_at"] = g.suspend
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

// githubInstallVerify runs "install verify" against the fake with the GitHub flags and an install config whose
// installation is 42 and whose forge hosts are forgeHosts (the fake's host when empty).
func (g *installGitHub) run(t *testing.T, forgeHost string, extra ...string) (stdout string, err error) {
	t.Helper()
	if forgeHost == "" {
		forgeHost = strings.TrimPrefix(g.srv.URL, "http://")
	}
	doc := strings.Replace(installYAML(t), `installation: { id: "inst-1", forge: github }`,
		fmt.Sprintf(`installation: { id: "42", forge: github, forgeHosts: [%q] }`, forgeHost), 1)
	b := deploymenttest.NewBundle(t, []byte(doc))
	return g.runBundle(t, b, extra...)
}

func (g *installGitHub) runBundle(t *testing.T, b deploymenttest.Bundle, extra ...string) (string, error) {
	t.Helper()
	key, kerr := rsa.GenerateKey(rand.Reader, 2048)
	if kerr != nil {
		t.Fatal(kerr)
	}
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	pemText := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if werr := os.WriteFile(keyFile, pemText, 0o600); werr != nil {
		t.Fatal(werr)
	}
	args := []string{"--mirror", b.Dir, "--install-revision", deploymenttest.Revision}
	if len(extra) == 0 {
		extra = []string{"--github-app-id", serveAppID, "--github-private-key-file", keyFile, "--github-api-url", g.srv.URL + "/"}
	}
	args = append(args, extra...)
	args = append(args, writeInstall(t, string(b.InstallYAML)))
	var out, errOut bytes.Buffer
	err := installVerify(t.Context(), args, &out, &errOut, installEnv{HTTPClient: g.srv.Client(), Now: time.Now})
	if strings.Contains(out.String()+errOut.String(), string(pemText[:40])) {
		t.Error("the key text was printed")
	}
	return out.String(), err
}

func TestInstallVerify_GitHubInstallationOK(t *testing.T) { // SEC-3, INTG-1
	t.Parallel()
	g := newInstallGitHub(t)
	out, err := g.run(t, "")
	if err != nil {
		t.Fatalf("install verify = %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	const want = "ok (offline checks and GitHub installation grants and subscriptions; webhook delivery and cluster preflight not checked)"
	if lines[len(lines)-1] != want || !strings.Contains(out, "ok github-installation\n") || strings.Contains(out, "fail ") {
		t.Errorf("stdout:\n%s", out)
	}
	if a, _ := g.auth.Load().(string); !strings.HasPrefix(a, "Bearer ") || strings.Contains(out, strings.TrimPrefix(a, "Bearer ")) {
		t.Errorf("the request was not authenticated as the App, or the JWT was printed")
	}
}

func TestInstallVerify_GitHubInstallationProblems(t *testing.T) { // SEC-3
	t.Parallel()
	t.Run("the demo shape", func(t *testing.T) {
		t.Parallel()
		g := newInstallGitHub(t)
		g.perms["pull_requests"] = "read"
		delete(g.perms, "merge_queues")
		g.events = slices.DeleteFunc(g.events, func(e string) bool { return e == "merge_group" })
		out, err := g.run(t, "")
		if err == nil || !strings.Contains(err.Error(), "3 failed check(s)") {
			t.Fatalf("install verify err = %v\n%s", err, out)
		}
		for _, want := range []string{
			"fail github-installation: event-missing merge_group: subscribe the factory App to merge_group and accept the pending permission request on the installation\n",
			"fail github-installation: permission-missing merge_queues: grant the factory App merge_queues: read and accept the pending permission request on the installation\n",
			"fail github-installation: permission-too-low pull_requests: grant the factory App pull_requests: write and accept the pending permission request on the installation\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout lacks %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "ok (") || strings.Contains(out, "ok github-installation") {
			t.Errorf("a failed check printed ok:\n%s", out)
		}
	})
	t.Run("counted with the offline failures", func(t *testing.T) {
		t.Parallel()
		g := newInstallGitHub(t)
		g.suspend = "2026-12-05T10:00:00Z"
		doc := strings.Replace(installYAML(t), `installation: { id: "inst-1", forge: github }`,
			fmt.Sprintf(`installation: { id: "42", forge: github, forgeHosts: [%q] }`, strings.TrimPrefix(g.srv.URL, "http://")), 1)
		b := deploymenttest.NewBundle(t, []byte(doc))
		var fx deployment.Component
		for _, c := range b.Manifest.Components() {
			if c.Kind == deployment.KindTestFixture {
				fx = c
			}
		}
		b.DropBlob(t, fx.Digest)
		out, err := g.runBundle(t, b)
		if err == nil || !strings.Contains(err.Error(), "2 failed check(s)") {
			t.Fatalf("install verify err = %v\n%s", err, out)
		}
		if !strings.Contains(out, "fail github-installation: installation-suspended installation: unsuspend the factory App's installation\n") {
			t.Errorf("stdout lacks the suspension:\n%s", out)
		}
	})
}

func TestInstallVerify_GitHubFlagsUsage(t *testing.T) {
	t.Parallel()
	g := newInstallGitHub(t)
	for name, extra := range map[string][]string{
		"only the app id":   {"--github-app-id", serveAppID},
		"only the key file": {"--github-private-key-file", "key.pem"},
		"zero app id":       {"--github-app-id", "0", "--github-private-key-file", "key.pem"},
		"app id not a num":  {"--github-app-id", "abc", "--github-private-key-file", "key.pem"},
		"negative app id":   {"--github-app-id", "-5", "--github-private-key-file", "key.pem"},
	} {
		if _, err := g.run(t, "", extra...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if n := g.requests.Load(); n != 0 {
		t.Errorf("%d requests reached the server for a usage error", n)
	}
}

func TestInstallVerify_APIHostMustBeForgeHost(t *testing.T) { // SEC-1
	t.Parallel()
	g := newInstallGitHub(t)
	out, err := g.run(t, "ghe.example.net:443")
	if err == nil || !strings.Contains(err.Error(), "--github-api-url must name") {
		t.Fatalf("install verify = %v\n%s", err, out)
	}
	if n := g.requests.Load(); n != 0 {
		t.Fatalf("%d requests reached the server: the App JWT went to a host the install config does not name", n)
	}
}

func TestInstallVerify_WithoutGitHubFlagsUnchanged(t *testing.T) {
	t.Parallel()
	g := newInstallGitHub(t)
	b := newBundle(t)
	var out, errOut bytes.Buffer
	args := []string{"--mirror", b.Dir, "--install-revision", deploymenttest.Revision, writeInstall(t, string(b.InstallYAML))}
	if err := installVerify(t.Context(), args, &out, &errOut, installEnv{HTTPClient: g.srv.Client(), Now: time.Now}); err != nil {
		t.Fatal(err)
	}
	cli, _, err := runCLI(t, verifyArgs(t, "verify", b)...)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != cli {
		t.Errorf("output differs from the plain CLI:\n%s\nvs\n%s", out.String(), cli)
	}
	if !strings.HasSuffix(out.String(), "ok (offline checks only; cluster preflight not run)\n") || strings.Contains(out.String(), "github") {
		t.Errorf("stdout:\n%s", out.String())
	}
	if n := g.requests.Load(); n != 0 {
		t.Errorf("%d requests were made without the GitHub flags", n)
	}
}
