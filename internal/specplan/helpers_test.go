// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan_test

import (
	"errors"

	"github.com/elliott-davis/lightsout/internal/specplan"
)

func asError(err error, target **specplan.Error) bool { return errors.As(err, target) }

func isInvalid(err error) bool { return errors.Is(err, specplan.ErrInvalid) }
