package vkteams

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// randomToken returns a hex string of n random bytes for device and session
// uniqueness.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i%len(b)] = byte(now >> (uint(i%8) * 8)) //nolint:gosec // fallback entropy only
		}
	}
	return hex.EncodeToString(b)
}

// uuidV4 is a lowercase random UUID, the shape the SDK sends as device_id.
func uuidV4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails: crypto/rand.Read crashes the process instead
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
