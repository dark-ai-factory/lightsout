// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package oracle_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

const (
	testDomainA = "lightsout.test-a/v1\x00"
	testDomainB = "lightsout.test-b/v1\x00"
)

func signedArtifact(t *testing.T, domain string, payload []byte) oracle.Artifact {
	t.Helper()
	sig, err := oracle.SignHarnessArtifact(domain, keyID, harnessKey("k"), payload)
	if err != nil {
		t.Fatal(err)
	}
	return oracle.Artifact{Name: "x.sig", SHA256: sum(sig), Bytes: sig}
}

func TestVerifyHarnessSignature_Domain(t *testing.T) { // PIP-13
	t.Parallel()
	payload := []byte("payload")
	keys := map[string]oracle.HarnessKey{keyID: harnessReg("k")}
	gk := refFor(checkID).Key()
	sig := signedArtifact(t, testDomainA, payload)

	if id, err := oracle.VerifyHarnessSignature(sig, payload, testDomainA, keys, repo, gk); err != nil || id != keyID {
		t.Fatalf("verify = %q, %v, want %q", id, err, keyID)
	}
	// The same signature does not verify under another domain, so one key's signatures cannot be replayed across uses.
	if _, err := oracle.VerifyHarnessSignature(sig, payload, testDomainB, keys, repo, gk); !errors.Is(err, oracle.ErrSignatureUnsigned) {
		t.Errorf("other domain: %v, want ErrSignatureUnsigned", err)
	}
	// The report-signature domain is separate from this one.
	oracleSig, err := oracle.SignReport(keyID, harnessKey("k"), payload)
	if err != nil {
		t.Fatal(err)
	}
	art := oracle.Artifact{SHA256: sum(oracleSig), Bytes: oracleSig}
	if _, err := oracle.VerifyHarnessSignature(art, payload, testDomainA, keys, repo, gk); !errors.Is(err, oracle.ErrSignatureUnsigned) {
		t.Errorf("oracle report signature under another domain: %v, want ErrSignatureUnsigned", err)
	}
	for _, bad := range []string{"", "no-nul", "nul-in-the-middle\x00x"} {
		if _, err := oracle.VerifyHarnessSignature(sig, payload, bad, keys, repo, gk); err == nil ||
			errors.Is(err, oracle.ErrSignatureUnsigned) {
			t.Errorf("domain %q: %v, want a domain error", bad, err)
		}
		if _, err := oracle.SignHarnessArtifact(bad, keyID, harnessKey("k"), payload); err == nil {
			t.Errorf("SignHarnessArtifact accepted domain %q", bad)
		}
	}
	for name, mutate := range map[string]func(*oracle.Artifact, *[]byte, *map[string]oracle.HarnessKey, *forge.RepoID){
		"payload changed": func(_ *oracle.Artifact, p *[]byte, _ *map[string]oracle.HarnessKey, _ *forge.RepoID) {
			*p = []byte("other")
		},
		"other repo": func(_ *oracle.Artifact, _ *[]byte, _ *map[string]oracle.HarnessKey, r *forge.RepoID) {
			*r = "acme/other"
		},
		"no keys": func(_ *oracle.Artifact, _ *[]byte, k *map[string]oracle.HarnessKey, _ *forge.RepoID) { *k = nil },
	} {
		a, p, k, r := sig, payload, keys, repo
		mutate(&a, &p, &k, &r)
		if _, err := oracle.VerifyHarnessSignature(a, p, testDomainA, k, r, gk); !errors.Is(err, oracle.ErrSignatureUnsigned) {
			t.Errorf("%s: %v, want ErrSignatureUnsigned", name, err)
		}
	}
	other := gk
	other.CheckID = "other-oracle"
	if _, err := oracle.VerifyHarnessSignature(sig, payload, testDomainA, keys, repo, other); !errors.Is(err, oracle.ErrSignatureUnsigned) {
		t.Errorf("foreign oracle: %v, want ErrSignatureUnsigned", err)
	}
	unbound := sig
	unbound.SHA256 = sum([]byte("else"))
	if _, err := oracle.VerifyHarnessSignature(unbound, payload, testDomainA, keys, repo, gk); !errors.Is(err, oracle.ErrSignatureUnbound) {
		t.Errorf("unbound: %v, want ErrSignatureUnbound", err)
	}
	junk := []byte(`{"schema":"x"}`)
	if _, err := oracle.VerifyHarnessSignature(oracle.Artifact{SHA256: sum(junk), Bytes: junk}, payload, testDomainA, keys, repo, gk); !errors.Is(err, oracle.ErrSignatureMalformed) {
		t.Errorf("junk envelope: %v, want ErrSignatureMalformed", err)
	}
	huge := make([]byte, 8<<10)
	if _, err := oracle.VerifyHarnessSignature(oracle.Artifact{SHA256: sum(huge), Bytes: huge}, payload, testDomainA, keys, repo, gk); !errors.Is(err, oracle.ErrSignatureMalformed) {
		t.Errorf("oversized: %v, want ErrSignatureMalformed", err)
	}
}

func TestVerifyHarnessSignature_RejectsSmallOrderKey(t *testing.T) { // SEC-1
	t.Parallel()
	points := []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"0100000000000000000000000000000000000000000000000000000000000000",
		"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
		"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a",
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
	}
	payload := []byte("payload")
	gk := refFor(checkID).Key()
	for _, h := range points {
		t.Run(h[:8], func(t *testing.T) {
			t.Parallel()
			pub, err := hex.DecodeString(h)
			if err != nil {
				t.Fatal(err)
			}
			// The signature (R, 0) with R the key's own point verifies for every message under a naive verifier.
			forged := append(append([]byte{}, pub...), make([]byte, 32)...)
			env, err := json.Marshal(map[string]string{
				"schema": oracle.SignatureSchema, "keyId": keyID, "signature": base64.StdEncoding.EncodeToString(forged),
			})
			if err != nil {
				t.Fatal(err)
			}
			keys := map[string]oracle.HarnessKey{keyID: {Public: ed25519.PublicKey(pub), Repo: repo, Oracle: gk}}
			art := oracle.Artifact{Name: "x.sig", SHA256: sum(env), Bytes: env}
			if id, err := oracle.VerifyHarnessSignature(art, payload, testDomainA, keys, repo, gk); !errors.Is(err, oracle.ErrSignatureUnsigned) || id != "" {
				t.Errorf("verify = %q, %v, want ErrSignatureUnsigned", id, err)
			}
		})
	}
}
