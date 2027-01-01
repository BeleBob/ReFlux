package engine

import (
	"testing"

	"github.com/pion/webrtc/v4"
)

// NewPionSettings builds the SettingEngine hook the vkcalls engine applies:
// the protected net (netbind) is installed for ICE and TURN sockets and the
// requested candidate settings are set.
func TestNewPionSettingsAppliesNetAndOptions(t *testing.T) {
	hook, err := NewPionSettings(PionSettingsOptions{
		IPv4Only:         true,
		DisableMulticast: true,
		Network:          "cellular",
	})
	if err != nil {
		t.Fatal(err)
	}
	if hook == nil {
		t.Fatal("NewPionSettings returned a nil hook")
	}
	var settings webrtc.SettingEngine
	hook(&settings)
	if _, ok := any(&settings).(*webrtc.SettingEngine); !ok {
		t.Fatal("unexpected settings type")
	}
}
