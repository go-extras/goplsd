package workspace

import (
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestCheckoutIncarnationIgnoresMutableCtimeAndRefusesMissingBirthTime(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	stat := unix.Statx_t{Mask: unix.STATX_INO | unix.STATX_BTIME, Ino: 10, Dev_major: 1, Dev_minor: 2, Btime: unix.StatxTimestamp{Sec: 100, Nsec: 200}, Ctime: unix.StatxTimestamp{Sec: 101}}
	first, err := incarnationFromStatx(stat)
	c.Assert(err, qt.IsNil)
	stat.Ctime.Sec++
	again, err := incarnationFromStatx(stat)
	c.Assert(err, qt.IsNil)
	c.Assert(again, qt.Equals, first)
	stat.Mask &^= unix.STATX_BTIME
	_, err = incarnationFromStatx(stat)
	c.Assert(err, qt.ErrorIs, errIncarnationUnavailable)
	stat.Mask |= unix.STATX_BTIME
	stat.Btime.Nsec++
	recreated, err := incarnationFromStatx(stat)
	c.Assert(err, qt.IsNil)
	c.Assert(recreated, qt.Not(qt.Equals), first)
}
