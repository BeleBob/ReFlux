package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Several channels in one container. A channel is one client: its documents,
// its key, its state directory, its IPC socket and its client logs, all in
// one .conf - what `reflux render` writes per client today, each as a
// container of its own (reflux-node-<name>).
//
// --channels-dir <dir> serves every channel under <dir>: each subdirectory
// with a node.conf becomes a core of its own, a child process started with
// that file. Child processes, not one process with several channels inside:
// a channel's crash, a slow start on a captcha or a restart after an update
// stays in that channel, and a channel's log keeps its own pace. The parent
// only starts, restarts and forwards signals, and prefixes each line of a
// channel's output with the channel's name, so one `docker logs` reads
// straight.
//
// Nothing about a channel's conf changes: the same file that runs one
// container today runs a child here.

var (
	// channelRestartMin/Max bound the pause before a channel that exited is
	// started again: a wrong key or a document that never opens must not
	// spin. Variables, not constants: a test runs the loop in milliseconds.
	channelRestartMin = time.Second
	channelRestartMax = 30 * time.Second
	// channelStopGrace is how long a channel gets to shut down after a
	// signal before it is killed.
	channelStopGrace = 10 * time.Second
)

// channelDirs lists the channels under dir: every subdirectory that holds a
// node.conf, in name order.
func channelDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		conf := filepath.Join(dir, e.Name(), "node.conf")
		if st, err := os.Stat(conf); err != nil || st.IsDir() {
			continue
		}
		out = append(out, e.Name())
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s holds no channel (no <name>/node.conf)", dir)
	}
	sort.Strings(out)
	return out, nil
}

// prefixWriter puts a channel's name in front of every line it writes.
type prefixWriter struct {
	prefix string
	out    io.Writer
	mu     sync.Mutex
	atLine bool // the next byte starts a line
}

func newPrefixWriter(prefix string, out io.Writer) *prefixWriter {
	return &prefixWriter{prefix: "[" + prefix + "] ", out: out, atLine: true}
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var b strings.Builder
	for _, c := range p {
		if w.atLine {
			b.WriteString(w.prefix)
			w.atLine = false
		}
		b.WriteByte(c)
		if c == '\n' {
			w.atLine = true
		}
	}
	if _, err := io.WriteString(w.out, b.String()); err != nil {
		return 0, err
	}
	return len(p), nil
}

// supervisor is the parent of a process per channel.
type supervisor struct {
	mu       sync.Mutex
	children map[string]*exec.Cmd
	stopping bool
}

func (s *supervisor) add(name string, c *exec.Cmd) {
	s.mu.Lock()
	s.children[name] = c
	s.mu.Unlock()
}

func (s *supervisor) remove(name string) {
	s.mu.Lock()
	delete(s.children, name)
	s.mu.Unlock()
}

func (s *supervisor) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

// stop asks every channel to shut down, then kills what is left after grace.
func (s *supervisor) stop(grace time.Duration) {
	s.mu.Lock()
	s.stopping = true
	kids := make([]*exec.Cmd, 0, len(s.children))
	for _, c := range s.children {
		kids = append(kids, c)
	}
	s.mu.Unlock()
	for _, c := range kids {
		if c.Process != nil {
			_ = c.Process.Signal(syscall.SIGTERM)
		}
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		left := len(s.children)
		s.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.mu.Lock()
	for _, c := range s.children {
		if c.Process != nil {
			_ = c.Process.Kill()
		}
	}
	s.mu.Unlock()
}

// serve runs one channel until stop: start the child, wait for it, start it
// again after a growing pause unless the supervisor is shutting down.
func (s *supervisor) serve(exe, name, conf string, stdout, stderr io.Writer, done <-chan struct{}) {
	pause := channelRestartMin
	for {
		cmd := exec.Command(exe, "--config", conf)
		cmd.Stdout = newPrefixWriter(name, stdout)
		cmd.Stderr = newPrefixWriter(name, stderr)
		cmd.Env = os.Environ()
		// A path a channel's conf leaves relative is its own: two children
		// of one container must not share a cookie jar in the working
		// directory.
		cmd.Dir = filepath.Dir(conf)
		started := time.Now()
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(stderr, "channels: %s: %v\n", name, err)
		} else {
			s.add(name, cmd)
			err := cmd.Wait()
			s.remove(name)
			if s.isStopping() {
				return
			}
			if time.Since(started) > time.Minute {
				pause = channelRestartMin // it ran for a while: start over
			}
			fmt.Fprintf(stderr, "channels: %s: exited (%v), starting again in %v\n", name, err, pause)
		}
		select {
		case <-done:
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, channelRestartMax)
	}
}

// runChannels serves every channel under dir until a signal stops the
// process. It returns the exit code: 0 after a signal, 1 when the directory
// holds no channel or the process cannot run itself.
func runChannels(dir string, stdout, stderr io.Writer) int {
	names, err := channelDirs(dir)
	if err != nil {
		fmt.Fprintf(stderr, "channels: %v\n", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "channels: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Serving %d channel(s) from %s: %s\n", len(names), dir, strings.Join(names, ", "))

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	s := &supervisor{children: make(map[string]*exec.Cmd)}
	var wg sync.WaitGroup
	for _, name := range names {
		name := name
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.serve(exe, name, filepath.Join(dir, name, "node.conf"), stdout, stderr, done)
		}()
	}

	<-sig
	close(done)
	s.stop(channelStopGrace)
	wg.Wait()
	return 0
}
