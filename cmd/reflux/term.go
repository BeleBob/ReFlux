package main

import (
	"bufio"
	"io"
	"os"
	"sync"
	"time"
	"unicode"
)

// Terminal helpers for the interactive menu: tty detection, key input with
// escape sequences and the Russian layout, raw-mode setup (platform files
// term_linux.go / term_darwin.go / term_other.go).

// isCharDevice reports whether v is a *os.File backed by a character device
// (a terminal, /dev/null, ...), the Go way to check a tty without x/term.
func isCharDevice(v any) bool {
	f, ok := v.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

type keyKind int

const (
	keyRune keyKind = iota
	keyUp
	keyDown
	keyLeft
	keyRight
	keyEnter
	keyEsc
	keyCtrlD
	keyCtrlC
	keyBackspace
	keyEOF
	keyTimeout
)

type keyEvent struct {
	kind keyKind
	r    rune
}

type runeResult struct {
	r   rune
	err error
}

// keySource reads runes from the input in a goroutine and turns them into
// keys: escape sequences for the arrows and Esc, and single runes otherwise.
type keySource struct {
	events chan runeResult
	done   chan struct{}
	once   sync.Once
}

func newKeySource(r io.Reader) *keySource {
	k := &keySource{events: make(chan runeResult, 64), done: make(chan struct{})}
	go func() {
		br := bufio.NewReader(r)
		for {
			ru, _, err := br.ReadRune()
			select {
			case k.events <- runeResult{r: ru, err: err}:
			case <-k.done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return k
}

func (k *keySource) close() { k.once.Do(func() { close(k.done) }) }

func (k *keySource) nextRune(timeout time.Duration) (rune, bool, error) {
	var timer *time.Timer
	var tc <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		tc = timer.C
	}
	select {
	case ev := <-k.events:
		return ev.r, true, ev.err
	case <-tc:
		return 0, false, nil
	case <-k.done:
		return 0, false, io.EOF
	}
}

// escapeTimeout is how long to wait for the rest of an escape sequence
// (an arrow is ESC [ A/B/C/D); after it a lone ESC is Esc.
const escapeTimeout = 50 * time.Millisecond

func (k *keySource) read(timeout time.Duration) keyEvent {
	ru, ok, err := k.nextRune(timeout)
	if !ok {
		return keyEvent{kind: keyTimeout}
	}
	if err != nil {
		return keyEvent{kind: keyEOF}
	}
	if ru == 0x1b {
		r1, ok1, err1 := k.nextRune(escapeTimeout)
		if err1 != nil {
			return keyEvent{kind: keyEOF}
		}
		if !ok1 {
			return keyEvent{kind: keyEsc}
		}
		if r1 == '[' || r1 == 'O' {
			r2, ok2, err2 := k.nextRune(escapeTimeout)
			if err2 != nil {
				return keyEvent{kind: keyEOF}
			}
			if !ok2 {
				return keyEvent{kind: keyEsc}
			}
			switch r2 {
			case 'A':
				return keyEvent{kind: keyUp}
			case 'B':
				return keyEvent{kind: keyDown}
			case 'C':
				return keyEvent{kind: keyRight}
			case 'D':
				return keyEvent{kind: keyLeft}
			case '~', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
				// A CSI sequence with parameters (ESC [ 1 ; 2 A): drain to
				// the final byte and map the arrows when it is one.
				for {
					r3, ok3, err3 := k.nextRune(escapeTimeout)
					if err3 != nil || !ok3 {
						return keyEvent{kind: keyEsc}
					}
					if (r3 >= 'A' && r3 <= 'Z') || (r3 >= 'a' && r3 <= 'z') || r3 == '~' {
						switch r3 {
						case 'A':
							return keyEvent{kind: keyUp}
						case 'B':
							return keyEvent{kind: keyDown}
						case 'C':
							return keyEvent{kind: keyRight}
						case 'D':
							return keyEvent{kind: keyLeft}
						}
						return keyEvent{kind: keyEsc}
					}
				}
			}
		}
		return keyEvent{kind: keyEsc}
	}
	switch ru {
	case '\r', '\n':
		return keyEvent{kind: keyEnter}
	case 0x04:
		return keyEvent{kind: keyCtrlD}
	case 0x03:
		return keyEvent{kind: keyCtrlC}
	case 0x7f, 0x08:
		return keyEvent{kind: keyBackspace}
	}
	return keyEvent{kind: keyRune, r: ru}
}

// ruToQwerty maps Cyrillic letters to the Latin key in the same position
// (ЙЦУКЕН -> QWERTY), so the menu works with a Russian keyboard layout.
var ruToQwerty = map[rune]rune{
	'й': 'q', 'ц': 'w', 'у': 'e', 'к': 'r', 'е': 't', 'н': 'y', 'г': 'u',
	'ш': 'i', 'щ': 'o', 'з': 'p', 'х': '[', 'ъ': ']', 'ф': 'a', 'ы': 's',
	'в': 'd', 'а': 'f', 'п': 'g', 'р': 'h', 'о': 'j', 'л': 'k', 'д': 'l',
	'ж': ';', 'э': '\'', 'я': 'z', 'ч': 'x', 'с': 'c', 'м': 'v', 'и': 'b',
	'т': 'n', 'ь': 'm', 'б': ',', 'ю': '.',
}

// normalizeMenuKey maps a typed rune to the key the menu matches: Cyrillic
// goes by position, Latin upper case goes lower, everything else stays.
func normalizeMenuKey(r rune) rune {
	lower := unicode.ToLower(r)
	if q, ok := ruToQwerty[lower]; ok {
		return q
	}
	if lower < 128 {
		return lower
	}
	return r
}
