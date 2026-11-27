// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import "time"

// calendarFrom is the shortest interval for which the working-day calendar applies. A train that runs less than daily
// runs every day, weekends included: only a cadence of a day or more counts working days (PIP-11).
const calendarFrom = 24 * time.Hour

// Interval is the time between the starts of two trains: the cadence, or twice the last train's running time when
// that is longer, so a train that outlasts its slot is not followed at once by another (PIP-11).
func Interval(cadence, lastRun time.Duration) time.Duration {
	return max(cadence, 2*lastRun)
}

// NextDue is when the next train is due: the last slot plus the interval. Only for an interval of a day or more, a
// time that falls on a weekend (UTC) rolls forward to the next Monday at 00:00 UTC. A zero lastSlot means a train
// is due now, under the same calendar. The calendar is UTC: it is the owner's to confirm (WI-26c).
func NextDue(lastSlot time.Time, interval time.Duration, now time.Time) time.Time {
	due := now.UTC()
	if !lastSlot.IsZero() {
		due = lastSlot.UTC().Add(interval)
	}
	if interval < calendarFrom {
		return due
	}
	if due.Weekday() == time.Saturday {
		return time.Date(due.Year(), due.Month(), due.Day()+2, 0, 0, 0, 0, time.UTC)
	}
	if due.Weekday() == time.Sunday {
		return time.Date(due.Year(), due.Month(), due.Day()+1, 0, 0, 0, 0, time.UTC)
	}
	return due
}
