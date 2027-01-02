package engine

import (
	"fmt"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"

	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/protect"
)

// PionSettingsOptions describes per-engine SettingEngine differences.
type PionSettingsOptions struct {
	LoggerFactory    logging.LoggerFactory
	IPv4Only         bool
	DisableMulticast bool
	// Network is the netbind network the ICE and TURN sockets bind to ("" is
	// the default route).
	Network string
}

// PionSettings applies shared network settings to a pion SettingEngine.
type PionSettings func(*webrtc.SettingEngine)

// NewPionSettings prepares the carrier's sockets (netbind) and the shared
// pion settings for one engine session.
func NewPionSettings(opts PionSettingsOptions) (PionSettings, error) {
	protectedNet, err := protect.NewProtectedNet(opts.Network)
	if err != nil {
		return nil, fmt.Errorf("protected net: %w", err)
	}
	return func(settings *webrtc.SettingEngine) {
		settings.SetSRTPReplayProtectionWindow(srtpReplayWindow)
		if opts.LoggerFactory != nil {
			settings.LoggerFactory = opts.LoggerFactory
		}
		if opts.IPv4Only {
			settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		}
		settings.SetNet(protectedNet)
		if opts.DisableMulticast {
			settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
		}
	}, nil
}
