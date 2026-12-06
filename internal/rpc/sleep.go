package rpc

import "time"

// Sleep is the machine's last sleep and wake as macOS records them (kern.sleeptime, kern.waketime); zero off macOS
// and before the first sleep since boot.
type Sleep struct {
	Slept time.Time `json:"slept,omitzero"`
	Woke  time.Time `json:"woke,omitzero"`
}

// LastSleep reads it; tests replace it.
var LastSleep = lastSleep

// AwakeSince is the time from `from` to now outside the last sleep. Earlier sleeps are not on record and count as
// awake, so it can only overstate.
func (s Sleep) AwakeSince(from, now time.Time) time.Duration {
	gap := now.Sub(from)
	if s.Slept.IsZero() || !s.Woke.After(s.Slept) {
		return gap
	}
	start, end := s.Slept, s.Woke
	if from.After(start) {
		start = from
	}
	if now.Before(end) {
		end = now
	}
	if end.After(start) {
		gap -= end.Sub(start)
	}
	return gap
}
