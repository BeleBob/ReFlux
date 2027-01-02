// Package runtime is ReFlux's stand-in for olcRTC's runtime profile. ReFlux
// sizes carrier queues through its own transport configuration, so the
// ported media code always sees the default (unconstrained) profile.
package runtime

// BuffersAreConstrained reports whether the process runs with small buffers.
// ReFlux's carrier uses the default profile for now.
func BuffersAreConstrained() bool { return false }
