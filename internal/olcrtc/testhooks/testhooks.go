// Package testhooks is the release side of olcRTC's testhooks: the names the
// ported engines call, with every hook empty, so a release build contains no
// environment-driven test knobs (the olcRTC test build's hooks are not
// ported). Tests that need a seam replace a session field instead.
package testhooks

import "context"

// Enabled is false: this build carries no test hooks.
const Enabled = false

// BeforeBridgeOpen does nothing in a release build.
func BeforeBridgeOpen() {}

// DropProviderAfter does nothing in a release build.
func DropProviderAfter(context.Context, func()) {}

// AllowPrivateTargets is false: a release server always keeps its egress policy.
func AllowPrivateTargets() bool { return false }

// RelayWindowFixed is 0: a release session sizes its relay windows per leg.
func RelayWindowFixed() uint64 { return 0 }

// ICERelayTURNS443 is false: a release session never restricts its ICE servers.
func ICERelayTURNS443() bool { return false }
