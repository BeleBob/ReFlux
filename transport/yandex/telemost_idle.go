package yandex

import (
	"os"
	"strconv"
	"time"
)

// fillerEvery is how many publish ticks one idle filler frame covers.
//
// publishFPS sets the clock so real data leaves with the smallest wait, but a
// tick with nothing to send still puts one datagram per lane on the wire:
// measured 2026-12-06, an idle 3-lane client sent 37.8 KB/s of filler at 120
// fps and 13.4 KB/s at 30 fps. The filler only has to keep the stream looking
// live to the SFU and to the far side's 3-second receive window, so it runs at
// TELEMOST_IDLE_FPS (15 by default - half the rate this transport used before
// the clock was raised: every lane sends its own filler, and 3 lanes at 30 fps
// cost ~6-7 KB/s of a weak LTE uplink, comparable to all its useful traffic).
// 0 keeps every tick, like a value at least publishFPS.
func fillerEvery() int {
	idle := 15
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

// idleFillerHold is how long after its last real frame a lane keeps its
// stream visibly live without filler.
//
// A lane that carries real data already looks like a normal video stream to
// the SFU, and its frames keep the far side's 3-second receive window open;
// filler on the ticks in between only spent uplink on a lane the stripe was
// already using. Once the lane goes quiet the idle filler resumes, well
// inside that window.
const idleFillerHold = time.Second

// fillerDue reports whether a publish tick with no real frames puts an idle
// filler frame on the wire: not while the lane has carried real data within
// idleFillerHold, and otherwise every `every`-th tick (see fillerEvery).
func fillerDue(lastData, now time.Time, tick, every int) bool {
	if !lastData.IsZero() && now.Sub(lastData) < idleFillerHold {
		return false
	}
	return every <= 1 || tick%every == 0
}
