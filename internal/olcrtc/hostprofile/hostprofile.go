// Package hostprofile is ReFlux's stand-in for olcRTC's host memory profile.
// ReFlux sizes carrier buffers through its own transport configuration, so
// the ported engine code always sees the default (unconstrained) profile.
package hostprofile

// BuffersAreConstrained reports whether the process runs with small buffers
// (a phone extension). ReFlux's carrier uses the default profile for now.
func BuffersAreConstrained() bool { return false }
