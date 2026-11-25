// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package oracle

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// Errors from [VerifyHarnessSignature]. Each says what a caller should do with the artifact: Unbound and Unsigned
// mean the evidence is not what it claims (block), Malformed means the harness or its output is broken (error).
var (
	// ErrSignatureUnbound means the signature bytes do not match the digest the artifact claims.
	ErrSignatureUnbound = errors.New("oracle: signature artifact is not bound to its digest")
	// ErrSignatureMalformed means the signature is too large or is not a well-formed signature envelope.
	ErrSignatureMalformed = errors.New("oracle: signature artifact is malformed")
	// ErrSignatureUnsigned means no registered key for this repo and oracle produced a valid signature.
	ErrSignatureUnsigned = errors.New("oracle: payload is not signed by a registered harness key")
)

// sigError is an error with a fixed kind (one of the sentinels) and a detail message for evidence.
type sigError struct {
	kind error
	msg  string
}

func (e *sigError) Error() string        { return e.msg }
func (e *sigError) Is(target error) bool { return target == e.kind }

func sigErrorf(kind error, format string, args ...any) error {
	return &sigError{kind: kind, msg: fmt.Sprintf(format, args...)}
}

// checkSignatureDomain requires a non-empty domain that ends in a NUL byte, so no domain is a prefix of another
// message the same key signs.
func checkSignatureDomain(domain string) error {
	if domain == "" || !strings.HasSuffix(domain, "\x00") {
		return errors.New("signature domain must be non-empty and end in a NUL byte")
	}
	return nil
}

// signedMessage is the message a harness signs: the domain followed by the SHA-256 of the payload.
func signedMessage(domain string, payload []byte) []byte {
	digest := sha256.Sum256(payload)
	return append([]byte(domain), digest[:]...)
}

// VerifyHarnessSignature checks that sig is a harness signature envelope over payload, made under domain by a key in
// keys that is registered for repo and the oracle gk. The payload is authenticated before the caller parses it. It
// returns the key ID on success. The checks run in this order: the domain, the size, the digest of sig's bytes
// ([ErrSignatureUnbound]), the strict "lightsout.oracle-sig/v1" envelope ([ErrSignatureMalformed]), then the key
// and the Ed25519 signature over domain || sha256(payload) ([ErrSignatureUnsigned]). A registered key that is a
// small-order point never verifies (SEC-1).
//
// A domain error is a programmer error and wraps neither sentinel. Two uses of one key under different domains
// cannot be replayed against each other (PIP-13).
func VerifyHarnessSignature(sig Artifact, payload []byte, domain string, keys map[string]HarnessKey, repo forge.RepoID, gk contract.GateKey) (keyID string, err error) {
	if derr := checkSignatureDomain(domain); derr != nil {
		return "", fmt.Errorf("verify harness signature: %w", derr)
	}
	if len(sig.Bytes) > maxSignatureSize {
		return "", sigErrorf(ErrSignatureMalformed, "signature is %d bytes, the limit is %d", len(sig.Bytes), maxSignatureSize)
	}
	if got := sha256Hex(sig.Bytes); !hexSHA256.MatchString(sig.SHA256) || got != sig.SHA256 {
		return "", sigErrorf(ErrSignatureUnbound, "signature bytes do not match the artifact digest")
	}
	tree, err := parseJSON(sig.Bytes, 2)
	var obj map[string]any
	if err == nil {
		obj, err = exactObject(tree, "schema", "keyId", "signature")
	}
	var raw []byte
	if err == nil {
		if sch, _ := obj["schema"].(string); sch != SignatureSchema {
			err = errors.New("unsupported signature schema")
		} else if keyID, err = str(obj, "keyId"); err == nil {
			var enc string
			if enc, err = str(obj, "signature"); err == nil {
				raw, err = base64.StdEncoding.DecodeString(enc)
			}
		}
	}
	if err != nil {
		return "", sigErrorf(ErrSignatureMalformed, "signature artifact: %v", err)
	}
	hk, ok := keys[keyID]
	if !ok || ValidHarnessKey(hk.Public) != nil || len(raw) != ed25519.SignatureSize {
		return "", sigErrorf(ErrSignatureUnsigned, "signature key %s is not registered or the signature is malformed", keyID)
	}
	// A key signs for the one repo and oracle it was registered for.
	if hk.Repo != repo || hk.Oracle != gk {
		return "", sigErrorf(ErrSignatureUnsigned, "key %s is not registered for this repo and oracle", keyID)
	}
	if !ed25519.Verify(hk.Public, signedMessage(domain, payload), raw) {
		return "", sigErrorf(ErrSignatureUnsigned, "signature by key %s does not verify", keyID)
	}
	return keyID, nil
}

// SignHarnessArtifact returns the signature envelope for payload: the bytes a harness uploads next to the payload.
// The message is domain followed by the SHA-256 of the payload. It is the counterpart of [VerifyHarnessSignature].
func SignHarnessArtifact(domain, keyID string, key ed25519.PrivateKey, payload []byte) ([]byte, error) {
	if err := checkSignatureDomain(domain); err != nil {
		return nil, fmt.Errorf("sign harness artifact: %w", err)
	}
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("sign harness artifact: private key has the wrong size")
	}
	if keyID == "" || len(keyID) > MaxScalar {
		return nil, fmt.Errorf("sign harness artifact: key ID must be 1 to %d bytes", MaxScalar)
	}
	sig := ed25519.Sign(key, signedMessage(domain, payload))
	out, err := json.Marshal(struct {
		Schema    string `json:"schema"`
		KeyID     string `json:"keyId"`
		Signature string `json:"signature"`
	}{SignatureSchema, keyID, base64.StdEncoding.EncodeToString(sig)})
	if err != nil {
		return nil, fmt.Errorf("encode signature: %w", err)
	}
	return out, nil
}
