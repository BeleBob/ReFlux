package mobile

import (
	"sync"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/control"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
)

// The exit may tell the client its current configuration (control.ConfigOffer,
// sent by ReFlux exits when the channel's documents change). The core keeps
// the newest offer for the app (PendingConfigOffer) and, when the app asks,
// applies it to the live Session (ApplyConfigOffer): changed or added
// carriers are rebuilt and swapped in place, unchanged carriers keep
// carrying traffic, and the new profile is returned for the app to save.

var configOffers struct {
	sync.Mutex
	pending string // the newest offer not taken yet, as JSON
	version int64  // the newest version seen by this process
}

// configProfile is the main client Session as started: enough to apply a
// ConfigOffer that only changes carrier documents without restarting it.
type configProfile struct {
	specsJSON  string
	specs      []sessionSpec
	secret     string
	context    string
	alternates []string
	classic    bool
	codec      string
	strict     bool
	m          *manager.Manager
	sess       *transport.Session
	types      map[string]string
	keys       map[string]string
	proxy      *authProxy
}

var liveProfile struct {
	sync.Mutex
	p *configProfile
}

func setConfigProfile(p *configProfile) {
	liveProfile.Lock()
	liveProfile.p = p
	liveProfile.Unlock()
}

func currentConfigProfile() *configProfile {
	liveProfile.Lock()
	defer liveProfile.Unlock()
	return liveProfile.p
}

// receiveConfigOffer is the manager's control callback on the client side.
func receiveConfigOffer(sub control.Subtype, payload []byte) {
	if sub != control.SubtypeConfigOffer {
		return
	}
	o, err := control.DecodeConfigOffer(payload)
	if err != nil {
		appendLog("[CONFIG] ignored a config offer: " + err.Error())
		return
	}
	b, err := o.Encode()
	if err != nil {
		return
	}
	configOffers.Lock()
	defer configOffers.Unlock()
	if o.Version <= configOffers.version {
		return
	}
	configOffers.version = o.Version
	configOffers.pending = string(b)
}

// PendingConfigOffer returns the newest configuration the exit offered since
// the last call, as {"link":"reflux://...","version":N} (openflux:// from an
// older server), or "" when there is none. The link parses with
// ParseShareLink once its scheme is openflux://.
func PendingConfigOffer() string {
	configOffers.Lock()
	defer configOffers.Unlock()
	p := configOffers.pending
	configOffers.pending = ""
	return p
}
