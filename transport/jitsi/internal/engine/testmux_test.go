package jitsi

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// A minimal windowed stream multiplexer for the relay-window tests.
//
// Upstream (olcRTC) drives the six-pull scenario over xtaci/smux, which
// ReFlux does not depend on. This file carries the same contract the test
// needs: streams opened by the client, a byte stream per stream in order,
// and a per-stream send window (MaxStreamBuffer) that the receiver refills as
// it reads. A stalled receiver therefore lets a sender put exactly one
// window per stream into the relay, as a phone's smux windows do; nothing
// else of smux (keepalives, versions, buffers) is reproduced.
//
// Wire frames, one Write per frame:
//
//	[id byte][kind byte][len uint16 big-endian][payload]
//
// kindOpen (client -> server), kindData, kindWindow (4-byte increment),
// kindClose.

const (
	muxKindOpen   byte = 0
	muxKindData   byte = 1
	muxKindWindow byte = 2
	muxKindClose  byte = 3
)

type testMuxConfig struct {
	MaxFrameSize    int
	MaxStreamBuffer int
}

type testMuxSession struct {
	conn    io.ReadWriteCloser
	cfg     testMuxConfig
	client  bool
	wmu     sync.Mutex
	mu      sync.Mutex
	streams map[byte]*testMuxStream
	accept  chan *testMuxStream
	nextID  byte
	done    chan struct{}
	once    sync.Once
}

type testMuxStream struct {
	mux    *testMuxSession
	id     byte
	wake   chan struct{}
	mu     sync.Mutex
	buf    []byte
	eof    bool
	closed bool
	credit int64
	dl     time.Time
}

func newTestMux(conn io.ReadWriteCloser, cfg testMuxConfig, client bool) *testMuxSession {
	m := &testMuxSession{conn: conn, cfg: cfg, client: client, streams: map[byte]*testMuxStream{}, accept: make(chan *testMuxStream, 16), done: make(chan struct{})}
	go m.readLoop()
	return m
}

func newTestMuxServer(conn io.ReadWriteCloser, cfg testMuxConfig) *testMuxSession {
	return newTestMux(conn, cfg, false)
}

func newTestMuxClient(conn io.ReadWriteCloser, cfg testMuxConfig) *testMuxSession {
	return newTestMux(conn, cfg, true)
}

func (m *testMuxSession) wake(s *testMuxStream) {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (m *testMuxSession) send(id byte, kind byte, payload []byte) error {
	var hdr [4]byte
	hdr[0] = id
	hdr[1] = kind
	binary.BigEndian.PutUint16(hdr[2:], uint16(len(payload)))
	m.wmu.Lock()
	defer m.wmu.Unlock()
	if _, err := m.conn.Write(append(hdr[:], payload...)); err != nil {
		return err
	}
	return nil
}

func (m *testMuxSession) readLoop() {
	hdr := make([]byte, 4)
	for {
		if _, err := io.ReadFull(m.conn, hdr); err != nil {
			m.Close()
			return
		}
		n := int(binary.BigEndian.Uint16(hdr[2:]))
		payload := make([]byte, n)
		if _, err := io.ReadFull(m.conn, payload); err != nil {
			m.Close()
			return
		}
		id, kind := hdr[0], hdr[1]
		m.mu.Lock()
		st := m.streams[id]
		m.mu.Unlock()
		switch kind {
		case muxKindOpen:
			if m.client || st != nil {
				continue
			}
			st = &testMuxStream{mux: m, id: id, wake: make(chan struct{}, 1), credit: int64(m.cfg.MaxStreamBuffer)}
			m.mu.Lock()
			m.streams[id] = st
			m.mu.Unlock()
			select {
			case m.accept <- st:
			case <-m.done:
				return
			}
		case muxKindData:
			if st == nil {
				continue
			}
			st.mu.Lock()
			st.buf = append(st.buf, payload...)
			st.mu.Unlock()
			m.wake(st)
		case muxKindWindow:
			if st == nil || len(payload) != 4 {
				continue
			}
			add := int64(binary.BigEndian.Uint32(payload))
			st.mu.Lock()
			st.credit += add
			st.mu.Unlock()
			m.wake(st)
		case muxKindClose:
			if st == nil {
				continue
			}
			st.mu.Lock()
			st.eof = true
			st.mu.Unlock()
			m.wake(st)
		}
	}
}

func (m *testMuxSession) OpenStream() (*testMuxStream, error) {
	if !m.client {
		return nil, errors.New("testmux: only the client opens streams")
	}
	m.mu.Lock()
	m.nextID++
	id := m.nextID
	st := &testMuxStream{mux: m, id: id, wake: make(chan struct{}, 1)}
	m.streams[id] = st
	m.mu.Unlock()
	if err := m.send(id, muxKindOpen, nil); err != nil {
		return nil, err
	}
	return st, nil
}

func (m *testMuxSession) AcceptStream() (*testMuxStream, error) {
	select {
	case st := <-m.accept:
		return st, nil
	case <-m.done:
		return nil, io.EOF
	}
}

func (m *testMuxSession) Close() error {
	m.once.Do(func() {
		close(m.done)
		_ = m.conn.Close()
	})
	return nil
}

func (s *testMuxStream) Read(p []byte) (int, error) {
	for {
		s.mu.Lock()
		if len(s.buf) > 0 {
			n := copy(p, s.buf)
			s.buf = s.buf[n:]
			eof := s.eof && len(s.buf) == 0
			s.mu.Unlock()
			if s.mux.client {
				var inc [4]byte
				binary.BigEndian.PutUint32(inc[:], uint32(n))
				if err := s.mux.send(s.id, muxKindWindow, inc[:]); err != nil {
					return n, err
				}
			}
			if eof && n == 0 {
				return 0, io.EOF
			}
			return n, nil
		}
		if s.eof {
			s.mu.Unlock()
			return 0, io.EOF
		}
		dl := s.dl
		s.mu.Unlock()
		var timer <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			t := time.NewTimer(d)
			defer t.Stop()
			timer = t.C
		}
		select {
		case <-s.wake:
		case <-timer:
			return 0, os.ErrDeadlineExceeded
		case <-s.mux.done:
			return 0, io.EOF
		}
	}
}

func (s *testMuxStream) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.dl = t
	s.mu.Unlock()
	return nil
}

func (s *testMuxStream) Write(p []byte) (int, error) {
	total := 0
	maxFrame := s.mux.cfg.MaxFrameSize
	if maxFrame <= 0 {
		maxFrame = 12 << 10
	}
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxFrame {
			chunk = chunk[:maxFrame]
		}
		if err := s.takeCredit(len(chunk)); err != nil {
			return total, err
		}
		if err := s.mux.send(s.id, muxKindData, chunk); err != nil {
			return total, err
		}
		total += len(chunk)
		p = p[len(chunk):]
	}
	return total, nil
}

func (s *testMuxStream) takeCredit(n int) error {
	for {
		s.mu.Lock()
		if s.credit >= int64(n) {
			s.credit -= int64(n)
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-s.mux.done:
			return io.EOF
		}
	}
}

func (s *testMuxStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	return s.mux.send(s.id, muxKindClose, nil)
}
