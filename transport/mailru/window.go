package mailru

import (
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// mailruInflightTime is how long of its own rate the mail.ru cursor carrier
// declares as in flight for the tunnel's TCP (transport.WindowHinter): the
// round trip of a cursor relayed through the document, taken generously, as
// for cups.online.
const mailruInflightTime = 4500 * time.Millisecond

// InflightBytes implements transport.WindowHinter: what the document
// connection can have in flight, its messages a second (sendRate) times the
// largest frame one message carries, over mailruInflightTime. Without the
// hint the tunnel's TCP fills the pacing queue far faster than the server's
// message allowance drains it: the frames stand for seconds, requests time
// out, and what is dropped is a hole in the TCP stream.
func (t *MailruDocsTransport) InflightBytes() int {
	rate := t.limits.rate
	if rate <= 0 {
		return 0
	}
	return int(rate * float64(mailruMaxFrame) * mailruInflightTime.Seconds())
}

var _ transport.WindowHinter = (*MailruDocsTransport)(nil)
