package rpc

import (
	"time"

	"golang.org/x/sys/unix"
)

func lastSleep() Sleep {
	var s Sleep
	if tv, err := unix.SysctlTimeval("kern.sleeptime"); err == nil && tv.Sec > 0 {
		s.Slept = time.Unix(tv.Unix()).UTC()
	}
	if tv, err := unix.SysctlTimeval("kern.waketime"); err == nil && tv.Sec > 0 {
		s.Woke = time.Unix(tv.Unix()).UTC()
	}
	return s
}
