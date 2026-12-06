package yandex

import (
	"os"
	"strconv"
)

// fillerEvery is how many publish ticks one idle filler frame covers.
//
// publishFPS sets the clock so real data leaves with the smallest wait, but a
// tick with nothing to send still puts one datagram per lane on the wire:
// measured 2026-12-06, an idle 3-lane client sent 37.8 KB/s of filler at 120
// fps and 13.4 KB/s at 30 fps. The filler only has to keep the stream looking
// live to the SFU and to the far side's 3-second receive window, so it runs at
// TELEMOST_IDLE_FPS (30 by default - the rate this transport used before the
// clock was raised). 0 keeps every tick, like a value at least publishFPS.
func fillerEvery() int {
	idle := 30
	if v := os.Getenv("TELEMOST_IDLE_FPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			idle = n
		}
	}
	if idle <= 0 || idle >= publishFPS {
		return 1
	}
	return max(1, publishFPS/idle)
}
