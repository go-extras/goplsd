package watch_test

import (
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestIdlePause(t *testing.T) {
	for _, tt := range []struct{ idle, interval, want time.Duration }{
		{0, time.Second, time.Second},
		{10 * time.Second, time.Second, time.Second},
		{time.Minute, time.Second, 6 * time.Second},
		{5 * time.Minute, time.Second, 30 * time.Second},
		{24 * time.Hour, time.Second, 30 * time.Second},
		{24 * time.Hour, time.Hour, time.Hour},
	} {
		t.Run(tt.idle.String()+" "+tt.interval.String(), func(t *testing.T) {
			qt.New(t).Assert(watch.IdlePause(tt.idle, tt.interval), qt.Equals, tt.want)
		})
	}
}
