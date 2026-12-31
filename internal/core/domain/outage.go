package domain

import (
	"sync/atomic"
	"time"
)

// goneAfter is how many health checks in a row must fail before what an endpoint held counts as
// lost. After the first it gets no requests, but its port may only have been closed for a
// moment, as when a tunnel to it reconnects, and then it still has everything.
const goneAfter = 2

// outage is what is known of an endpoint that gets no requests because of its health.
type outage struct {
	recovered atomic.Int64 // Unix nanoseconds; 0 is never
	goneAt    atomic.Int64 // the same
	backAt    atomic.Int64 // the same
	missed    atomic.Int32 // health checks in a row
	out       atomic.Bool
	gone      atomic.Bool
}

// SetOut records whether the endpoint is out of use because of its health.
func (a *Availability) SetOut(out bool) {
	if a != nil && a.outage.out.Swap(out) && !out {
		a.outage.backAt.Store(time.Now().UnixNano())
	}
}

// BackSince reports whether the endpoint came back into use after the given time.
func (a *Availability) BackSince(then time.Time) bool {
	return a != nil && a.outage.backAt.Load() > then.UnixNano()
}

// BrieflyOut reports whether the endpoint is out of use, but may soon be back with all it held.
func (a *Availability) BrieflyOut() bool {
	return a != nil && a.outage.out.Load() && !a.outage.gone.Load()
}

// NoteCheck records a health check. inUse is whether the endpoint gets requests after it. It
// returns true if what the endpoint held counts as lost from now on.
func (a *Availability) NoteCheck(answered, inUse bool) (gone bool) {
	if a == nil {
		return false
	}
	if a.Removed() {
		return false
	}
	if answered {
		a.outage.missed.Store(0)
		a.outage.gone.Store(false)
		return false
	}
	if a.outage.missed.Add(1) < goneAfter || inUse || a.outage.gone.Load() {
		return false
	}
	a.outage.lose()
	return true
}

func (o *outage) lose() {
	o.goneAt.Store(time.Now().UnixNano())
	o.gone.Store(true)
}

// Gone reports whether the endpoint has been out for so long that what it held counts as lost.
func (a *Availability) Gone() bool { return a != nil && a.outage.gone.Load() }

// GoneSince reports whether that has happened after the given time, even if it is back.
func (a *Availability) GoneSince(then time.Time) bool {
	return a != nil && a.outage.goneAt.Load() > then.UnixNano()
}

// NoteRecovered records that a health check begun at the given time was answered, after others
// that were not.
func (a *Availability) NoteRecovered(at time.Time) {
	if a != nil {
		a.outage.recovered.Store(at.UnixNano())
	}
}

// RecoveredSince reports whether the endpoint came back after the given time. What failed
// since then, but began before, says nothing about it any more.
func (a *Availability) RecoveredSince(began time.Time) bool {
	return a != nil && a.outage.recovered.Load() > began.UnixNano()
}
