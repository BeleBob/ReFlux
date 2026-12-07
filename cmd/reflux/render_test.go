package main

import (
	"strings"
	"testing"

	"github.com/p1neappleXpress/OpenFlux/share"
)

// The links people see start with reflux://; the rest is the core's link,
// which ReFlux for Android 1.1.1+ reads by swapping the scheme back.
func TestShownLinkIsReflux(t *testing.T) {
	c := Client{Name: "phone", Transport: "mailru", URL: testURL, Backups: []Doc{{"mailru", docB}}}
	key := strings.Repeat("k", 32)
	link, err := shownLink(c, key)
	if err != nil || !strings.HasPrefix(link, "reflux://v1/") {
		t.Fatalf("link %q, %v", link, err)
	}
	cfg, err := share.Decode(share.Prefix + strings.TrimPrefix(link, refluxPrefix))
	if err != nil || cfg.Secret != key || len(cfg.Transports) != 2 {
		t.Fatalf("decoded %+v, %v", cfg, err)
	}
}

// The channels layout names every path under the channel's own directory, so
// several channels can share one container without sharing a key, a socket or
// a cookie jar.
func TestNodeConfInTheChannelsLayout(t *testing.T) {
	c := Client{Name: "phone", Transport: "mailru", URL: testURL}
	conf := nodeConfAt(c, channelNodePaths("phone"))
	for _, want := range []string{
		"EncryptionKeyFile = /config/channels/phone/config/key",
		"ConfigOfferFile = /config/channels/phone/config/offer",
		"CookieStore = /config/channels/phone/state/cookies.json",
		"IPCSocket = /config/channels/phone/state/ipc.sock",
		"ClientLogDir = /config/channels/phone/state/client-logs",
	} {
		if !strings.Contains(conf, want+"\n") {
			t.Errorf("channel node.conf lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "/state/ipc.sock\n") && !strings.Contains(conf, "/config/channels/phone/state/ipc.sock") {
		t.Errorf("channel node.conf keeps a shared path:\n%s", conf)
	}
	// The classic layout is untouched.
	classic := nodeConf(c)
	if !strings.Contains(classic, "IPCSocket = /state/ipc.sock\n") || !strings.Contains(classic, "EncryptionKeyFile = /config/key\n") {
		t.Errorf("classic node.conf changed:\n%s", classic)
	}
}
