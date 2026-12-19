package yandex

import (
	"strings"
	"testing"

	"github.com/pion/rtcp"
)

// Receiver reports and loss feedback used to come out as one summary line
// per RTCP packet; the loop now rate-limits the reports and logs feedback
// immediately, and the NACK handled by answerNACKs is not repeated.
func TestSummarizeRTCPSplitsReportsAndFeedback(t *testing.T) {
	rr := &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{
		SSRC: 0x1234, FractionLost: 3, TotalLost: 7, LastSequenceNumber: 99, Jitter: 128,
	}}}
	pli := &rtcp.PictureLossIndication{MediaSSRC: 0x5678}
	data, err := rtcp.Marshal([]rtcp.Packet{rr, pli})
	if err != nil {
		t.Fatal(err)
	}
	reports, events := (&TelemostTransport{}).summarizeRTCP(data)
	if !strings.Contains(reports, "RR ssrc=00001234 fracLost=3 lost=7 lastSeq=99") {
		t.Errorf("reports %q", reports)
	}
	if !strings.Contains(events, "PLI ssrc=00005678") {
		t.Errorf("events %q", events)
	}
	if strings.Contains(reports, "PLI") || strings.Contains(events, "RR ") {
		t.Errorf("reports/events mixed: %q / %q", reports, events)
	}
}

func TestSummarizeRTCPNACKOnlyWhenNotAnswered(t *testing.T) {
	nack := &rtcp.TransportLayerNack{MediaSSRC: 0x1111, Nacks: []rtcp.NackPair{{PacketID: 10}}}
	data, err := rtcp.Marshal([]rtcp.Packet{nack})
	if err != nil {
		t.Fatal(err)
	}
	old := nackRTX
	defer func() { nackRTX = old }()

	nackRTX = true
	if _, events := (&TelemostTransport{}).summarizeRTCP(data); events != "" {
		t.Errorf("answered NACK repeated in summary: %q", events)
	}
	nackRTX = false
	if _, events := (&TelemostTransport{}).summarizeRTCP(data); !strings.Contains(events, "NACK ssrc=00001111") {
		t.Errorf("unanswered NACK missing from summary: %q", events)
	}
}

func TestIsPlainAck(t *testing.T) {
	if !isPlainAck(map[string]interface{}{"uid": "u", "ack": map[string]interface{}{}}) {
		t.Error("uid+ack must be a plain ack")
	}
	if isPlainAck(map[string]interface{}{"uid": "u", "ack": nil, "candidate": "x"}) {
		t.Error("an ack with payload must stay inventoried")
	}
	if isPlainAck(map[string]interface{}{"uid": "u"}) {
		t.Error("a message without ack is not an ack")
	}
}

func TestShortSeqsCapsLongNACKLists(t *testing.T) {
	short := []uint16{1, 2, 3}
	if got := shortSeqs(short); got != "[1 2 3]" {
		t.Errorf("short list: %q", got)
	}
	long := make([]uint16, 40)
	for i := range long {
		long[i] = uint16(i)
	}
	got := shortSeqs(long)
	if !strings.HasPrefix(got, "[0 1 2 ") || !strings.HasSuffix(got, "...(+24)") {
		t.Errorf("long list: %q", got)
	}
	if strings.Count(got, " ") > 25 {
		t.Errorf("long list was not capped: %q", got)
	}
}
