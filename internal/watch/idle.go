package watch

import "time"

// longestIdlePause limits how long a change can stay unnoticed when nobody
// asks about the files.
const longestIdlePause = 30 * time.Second

// IdlePause returns the time between two background observations of files that
// no request has used for the time idle. It starts at interval and grows with
// idle. Each request makes its own observation, so a longer pause only delays
// news that nobody has asked for.
func IdlePause(idle, interval time.Duration) time.Duration {
	return max(interval, min(idle/10, longestIdlePause))
}
