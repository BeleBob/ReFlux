package transport

import (
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"
)

// placeLinks builds carriers for flowPlacement.pick; each paces, so its
// queue counts bytes as over Mail.ru.
func placeLinks(names ...string) []*transportLink {
	return placeLinksWith(1<<20, names...)
}

// placeLinksWith is placeLinks with a given paced queue size (QueueBytes).
func placeLinksWith(limit int, names ...string) []*transportLink {
	var out []*transportLink
	for _, n := range names {
		inner := &gatePacer{gate: make(chan struct{}), limit: limit}
		b := NewBatchedTransport(inner)
		b.Pace(inner)
		out = append(out, &transportLink{name: n, batched: b})
	}
	return out
}

// backlog queues n bytes on l without sending them.
func backlog(t *testing.T, l *transportLink, n int) {
	t.Helper()
	if ok, _ := l.batched.pacing.admit(make([]byte, n)); !ok {
		t.Fatalf("%s refused %d bytes", l.name, n)
	}
}

// drain empties n bytes of backlog queued by backlog.
func drain(t *testing.T, l *transportLink, n int) {
	t.Helper()
	l.batched.pacing.done(make([]byte, n))
	if q := l.batched.Backlog(); q != 0 {
		t.Fatalf("%s backlog after drain = %d, want 0", l.name, q)
	}
}

// flowPacket is a full-size TCP packet of the flow from local port port.
func flowPacket(port uint16) []byte {
	p := testIPv4(1400, 6)
	copy(p[12:], []byte{10, 0, 0, 2})
	copy(p[16:], []byte{93, 184, 216, 34})
	binary.BigEndian.PutUint16(p[20:], port)
	binary.BigEndian.PutUint16(p[22:], 443)
	return p
}

// collidingPorts returns n local ports whose flows the former address hash
// put on the same one of carriers carriers.
func collidingPorts(n, carriers int) []uint16 {
	var ports []uint16
	var want uint64
	for port := uint16(40000); len(ports) < n; port++ {
		h := flowHashBytes(extractFlowKeyBytes(flowPacket(port))) % uint64(carriers)
		if len(ports) == 0 {
			want = h
		}
		if h == want {
			ports = append(ports, port)
		}
	}
	return ports
}

// Three downloads over a client's three documents get one document each.
// Placed by a hash of their addresses, they could all share one document
// (about 9 KB/s over Mail.ru) while two stood idle.
func TestFlowPlacementSpreadsFlowsTheHashStacked(t *testing.T) {
	top := placeLinks("mailru", "mailru-2", "mailru-3")
	var fp flowPlacement
	now := time.Now()
	used := map[string]bool{}
	for _, port := range collidingPorts(3, 3) {
		used[fp.pick(top, flowPacket(port), now).name] = true
	}
	if len(used) != 3 {
		t.Fatalf("three flows went to %v, want one carrier each", used)
	}
}

// A flow stays on its carrier while it sends, however loaded that carrier
// gets: moving it would reorder its packets.
func TestFlowPlacementKeepsASendingFlowOnItsCarrier(t *testing.T) {
	top := placeLinks("a", "b")
	var fp flowPlacement
	now := time.Now()
	first := fp.pick(top, flowPacket(1000), now)
	backlog(t, first, 20<<10)
	for i := 1; i <= 10; i++ {
		now = now.Add(flowletGap / 2)
		if got := fp.pick(top, flowPacket(1000), now); got != first {
			t.Fatalf("packet %d of the flow moved from %s to %s", i, first.name, got.name)
		}
	}
	if got := fp.pick(top, flowPacket(2000), now); got == first {
		t.Fatalf("a new flow went to the loaded carrier %s", got.name)
	}
}

// A flow quiet for flowletGap has nothing left in flight, so it starts
// again on the least loaded carrier.
func TestFlowPlacementMovesAFlowAfterAPause(t *testing.T) {
	top := placeLinks("a", "b")
	var fp flowPlacement
	now := time.Now()
	first := fp.pick(top, flowPacket(1000), now)
	backlog(t, first, 20<<10)
	if got := fp.pick(top, flowPacket(1000), now.Add(flowletGap)); got == first {
		t.Fatalf("after a pause the flow stayed on the loaded carrier %s", got.name)
	}
}

// A new flow goes where the least waits: a queue counts against a carrier
// along with its active flows.
func TestFlowPlacementWeighsQueuesAndFlows(t *testing.T) {
	top := placeLinks("a", "b")
	var fp flowPlacement
	now := time.Now()
	backlog(t, top[0], 20<<10)
	for i, want := range []string{"b", "b", "b", "b", "b", "a"} {
		// b: 0, 4, 8, 12, 16, then 20 KiB of flows against a's 20 KiB queue.
		if got := fp.pick(top, flowPacket(uint16(1000+i)), now); got.name != want {
			t.Fatalf("flow %d went to %s, want %s", i, got.name, want)
		}
	}
}

// When a carrier stops reaching the peer, its flows move on their next
// packet; when it is back, new flows find it empty and go there.
func TestFlowPlacementFollowsCarriersLeavingAndReturning(t *testing.T) {
	top := placeLinks("a", "b")
	var fp flowPlacement
	now := time.Now()
	var onA []uint16
	for port := uint16(1000); len(onA) < 2; port++ {
		if fp.pick(top, flowPacket(port), now).name == "a" {
			onA = append(onA, port)
		}
	}
	for _, port := range onA {
		if got := fp.pick(top[1:], flowPacket(port), now); got.name != "b" {
			t.Fatalf("flow %d stayed on %s after it left", port, got.name)
		}
	}
	now = now.Add(time.Second)
	for _, port := range onA {
		if got := fp.pick(top, flowPacket(port), now); got.name != "b" {
			t.Fatalf("flow %d moved back to %s while sending", port, got.name)
		}
	}
	if got := fp.pick(top, flowPacket(9000), now); got.name != "a" {
		t.Fatalf("a new flow went to %s, want the returned carrier a", got.name)
	}
}

// Pins of flows quiet for flowForget are dropped, and the table is bounded.
func TestFlowPlacementForgetsQuietFlows(t *testing.T) {
	top := placeLinks("a", "b")
	var fp flowPlacement
	now := time.Now()
	for i := 0; i < maxPinnedFlows+100; i++ {
		fp.pick(top, flowPacket(uint16(i)), now)
	}
	if n := len(fp.flows); n != maxPinnedFlows {
		t.Fatalf("%d flows pinned, want the bound %d", n, maxPinnedFlows)
	}
	fp.pick(top, flowPacket(60000), now.Add(flowForget+time.Second))
	if n := len(fp.flows); n != 1 {
		t.Fatalf("%d flows pinned after the others went quiet, want 1", n)
	}
	if c := fp.flowCounts(now.Add(flowForget + time.Second)); c["a"]+c["b"] != 1 {
		t.Fatalf("active flows %v, want the one just placed", c)
	}
}

// When the top-priority carriers hold a queue that takes seconds to drain,
// new flows spill over to the next priority: on 2026-12-31 cups.online
// carried 4-5 KB/s with a 1.5-5.7 s queue while two mail.ru documents stood
// idle, and a first site waited 6-18 s. Flows already placed stay on their
// carrier (pin); once the queue drains, new flows go back to the top
// priority alone.
func TestSpilloverWhenTopBacklogged(t *testing.T) {
	// cups.online paces a 8 KiB queue, and a flow may hold half of it: 4 KiB.
	const cupsQueue = 8 << 10
	links := placeLinksWith(cupsQueue, "cups", "mailru", "mailru-2")
	links[0].priority = 100
	links[1].priority, links[2].priority = 50, 50
	now := time.Now()
	var fp flowPlacement

	// An idle top carrier takes every new flow.
	top := topLinks(links)
	if got := linkNameList(top); len(got) != 1 || got[0] != "cups" {
		t.Fatalf("idle top group = %v, want [cups]", got)
	}
	if got := fp.pick(top, flowPacket(1000), now); got.name != "cups" {
		t.Fatalf("new flow on an idle top went to %s, want cups", got.name)
	}

	// A short queue below half of the paced queue does not pull the next
	// priority in.
	backlog(t, links[0], 2<<10)
	if got := linkNameList(topLinks(links)); len(got) != 1 || got[0] != "cups" {
		t.Fatalf("top group with a short queue = %v, want [cups]", got)
	}
	drain(t, links[0], 2<<10)

	// The top queue fills to half of its 8 KiB: a flow's share, about 0.8 s
	// at the 4-5 KB/s cups carries over a weak LTE link.
	const queued = 4 << 10
	backlog(t, links[0], queued)
	top = topLinks(links)
	if got := linkNameList(top); len(got) != 3 || got[0] != "cups" || got[1] != "mailru" || got[2] != "mailru-2" {
		t.Fatalf("backlogged top group = %v, want cups and both mail.ru carriers", got)
	}
	// The flow already on cups stays there; new flows spill over to the
	// next priority, which balances them over both mail.ru carriers.
	if got := fp.pick(top, flowPacket(1000), now.Add(time.Second)); got.name != "cups" {
		t.Fatalf("an old flow moved from cups to %s while cups was backlogged", got.name)
	}
	first := fp.pick(top, flowPacket(2000), now.Add(time.Second))
	if first.priority != 50 {
		t.Fatalf("a new flow went to %s (priority %d), want the next priority 50", first.name, first.priority)
	}
	second := fp.pick(top, flowPacket(3000), now.Add(time.Second))
	if second.priority != 50 || second == first {
		t.Fatalf("the next spilled flow went to %s, want the other mail.ru carrier", second.name)
	}

	// The queue drains: new flows go back to the top priority alone.
	drain(t, links[0], queued)
	top = topLinks(links)
	if got := linkNameList(top); len(got) != 1 || got[0] != "cups" {
		t.Fatalf("drained top group = %v, want [cups]", got)
	}
	if got := fp.pick(top, flowPacket(4000), now.Add(2*time.Second)); got.name != "cups" {
		t.Fatalf("after the queue drained a new flow went to %s, want cups", got.name)
	}
}

// The spill threshold follows the carrier's own paced queue (QueueBytes):
// a mail.ru document's 24 KiB queue spills at 12 KiB, not at cups.online's
// 4 KiB, and a short queue never spills.
func TestSpilloverFollowsPacedQueue(t *testing.T) {
	const mailruQueue = 24 << 10
	links := placeLinksWith(mailruQueue, "mailru", "mailru-2")
	links[0].priority = 50
	links[1].priority = 40

	backlog(t, links[0], 4<<10)
	if got := linkNameList(topLinks(links)); len(got) != 1 || got[0] != "mailru" {
		t.Fatalf("top group at 4 KiB of a 24 KiB queue = %v, want [mailru]", got)
	}
	drain(t, links[0], 4<<10)

	backlog(t, links[0], 12<<10)
	if got := linkNameList(topLinks(links)); len(got) != 2 || got[0] != "mailru" || got[1] != "mailru-2" {
		t.Fatalf("top group at 12 KiB of a 24 KiB queue = %v, want [mailru mailru-2]", got)
	}
	drain(t, links[0], 12<<10)
}

// A top group left with lossy carriers also lets the next priority take
// new flows: the loss rule leaves all carriers in use only when none of
// them delivers well, and new flows need not all pile onto the top one.
func TestSpilloverWhenTopIsLossy(t *testing.T) {
	links := placeLinks("cups", "mailru", "mailru-2")
	links[0].priority = 100
	links[1].priority, links[2].priority = 50, 50
	now := time.Now()
	var fp flowPlacement

	links[0].lossy.excluded = true
	top := topLinks(links)
	if got := linkNameList(top); len(got) != 3 || got[0] != "cups" {
		t.Fatalf("lossy top group = %v, want cups and both mail.ru carriers", got)
	}
	if got := fp.pick(top, flowPacket(1000), now); got.name != "cups" {
		t.Fatalf("first flow went to %s, want cups", got.name)
	}
	// The flow already on cups stays; the next new one prefers the next
	// priority, which has no active flow.
	if got := fp.pick(top, flowPacket(1000), now.Add(time.Second)); got.name != "cups" {
		t.Fatalf("an old flow moved from cups to %s on a lossy top", got.name)
	}
	if got := fp.pick(top, flowPacket(2000), now.Add(time.Second)); got.priority != 50 {
		t.Fatalf("a new flow on a lossy top went to %s (priority %d), want 50", got.name, got.priority)
	}
}

// Through a Session: flows the former hash stacked on one of three
// carriers of equal priority each get their own, and all of it arrives.
func TestSessionSpreadsFlowsOverEqualCarriers(t *testing.T) {
	client, exit, cw, _ := linkedSessionsWith(t, func(int) int { return 100 }, "mailru", "mailru-2", "mailru-3")
	var got atomic.Int32
	exit.Receive(func([]byte) { got.Add(1) })
	startPair(t, client, exit)
	eventually(t, "all three carriers heard", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.liveLinksLocked()) == 3
	})
	before := map[string]int{}
	for name, w := range cw {
		before[name] = sentCount(w)
	}

	const perFlow = 20
	for i := 0; i < perFlow; i++ {
		for _, port := range collidingPorts(3, 3) {
			if err := client.Send(flowPacket(port)); err != nil {
				t.Fatal(err)
			}
		}
	}
	eventually(t, "every packet delivered", func() bool { return got.Load() == 3*perFlow })
	counts := client.placement.flowCounts(time.Now())
	if len(counts) != 3 {
		t.Fatalf("flows per carrier %v, want one on each of three", counts)
	}
	for name, w := range cw {
		if sentCount(w) == before[name] {
			t.Fatalf("carrier %s carried none of the flows", name)
		}
	}
}

// The status tells, per carrier, whether it reaches the peer and what it
// carried: the host shows a client's documents by it.
func TestSessionLinkStatuses(t *testing.T) {
	client, exit, cw, ew := linkedSessionsWith(t, func(int) int { return 100 }, "mailru", "mailru-2")
	var got atomic.Int32
	exit.Receive(func([]byte) { got.Add(1) })
	startPair(t, client, exit)
	eventually(t, "both carriers heard", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.liveLinksLocked()) == 2
	})
	ports := collidingPorts(2, 2)
	for _, port := range ports {
		if err := client.Send(flowPacket(port)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "both packets delivered", func() bool { return got.Load() == 2 })
	blackhole(cw["mailru-2"], ew["mailru-2"])
	client.MarkStalled("mailru-2")

	st := client.LinkStatuses()
	if len(st) != 2 || st[0].Name != "mailru" || st[1].Name != "mailru-2" {
		t.Fatalf("statuses %+v, want mailru then mailru-2", st)
	}
	if !st[0].Attached || !st[0].Live || st[0].HeardMs == 0 || st[0].Flows != 1 {
		t.Fatalf("mailru: %+v, want attached, live, heard, one flow", st[0])
	}
	if !st[1].Attached || st[1].Live || st[1].Flows != 1 {
		t.Fatalf("mailru-2: %+v, want attached, not live, one flow", st[1])
	}
}
