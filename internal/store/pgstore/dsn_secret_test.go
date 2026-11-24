// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// A connection string pgx cannot parse must never come back in an error, because pgx quotes parts of it, secrets
// included (AGENTS.md: never log secrets or credentials). These need no database: the parse fails before any
// connection.
func TestOpen_MalformedURLErrorHasNoSecret(t *testing.T) {
	t.Parallel()
	for _, dsn := range []string{
		"host=localhost port=abc password = SECRETONE sslpassword=SECRETTWO",
		"password = SECRETONE sslpassword=SECRETTWO port=99999999",
		"postgres://u:SECRETONE@localhost:badport/db?sslpassword=SECRETTWO",
	} {
		_, err := pgstore.Open(t.Context(), pgstore.Config{URL: dsn, Clock: time.Now})
		if err == nil {
			t.Fatalf("Open(%q) succeeded", dsn)
		}
		if strings.Contains(err.Error(), "SECRETONE") || strings.Contains(err.Error(), "SECRETTWO") {
			t.Errorf("Open(%q) leaked a secret: %v", dsn, err)
		}
	}
}

// A DSN that parses but cannot connect must come back as a fixed message: pgconn.ConnectError quotes the user and
// database from the DSN, and a typo there can pull a password into them.
func TestOpen_ConnectErrorHasNoDSNFields(t *testing.T) {
	t.Parallel()
	for _, dsn := range []string{
		"host=127.0.0.1 port=1 user=factorypassword=SECRETX connect_timeout=2",
		"host=127.0.0.1 port=1 dbname=SECRETZ connect_timeout=2",
	} {
		_, err := pgstore.Open(t.Context(), pgstore.Config{URL: dsn, Clock: time.Now})
		if err == nil {
			t.Fatalf("Open(%q) succeeded", dsn)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("Open(%q) leaked a DSN field: %v", dsn, err)
		}
		if !errors.Is(err, pgstore.ErrConnect) {
			t.Errorf("Open(%q) = %v, want it to wrap ErrConnect", dsn, err)
		}
	}
}
