package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"cnaf/internal/core"
	"cnaf/internal/docker"
)

// maxStreamClients bounds open live streams. A homelab UI has a handful;
// the bound stops a client that opens streams in a loop.
const maxStreamClients = 32

// streamWriteTimeout is how long one write to a live stream may take.
const streamWriteTimeout = 15 * time.Second

// message is one server-sent event.
type message struct {
	kind string // "event", "log" or "docker"
	data []byte // JSON
}

// Hub follows the engine's events file and log file and fans new lines out
// to every open stream.
type Hub struct {
	mu      sync.Mutex
	clients map[chan message]struct{}
}

// NewHub starts following the two files until ctx ends.
func NewHub(ctx context.Context, events, logFile string) *Hub {
	h := &Hub{clients: map[chan message]struct{}{}}
	ev := &tailer{path: events}
	lg := &tailer{path: logFile}
	ev.skipToEnd()
	lg.skipToEnd()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				for _, line := range ev.read() {
					var e core.Event
					if json.Unmarshal(line, &e) == nil {
						b, _ := json.Marshal(e)
						h.broadcast(message{"event", b})
					}
				}
				for _, line := range lg.read() {
					b, _ := json.Marshal(string(line))
					h.broadcast(message{"log", b})
				}
			}
		}
	}()
	return h
}

// FollowDocker tells open pages when a container starts, stops or changes,
// so the overview updates within a second instead of on its next poll.
// Changes are coalesced: a recreate pass sends a burst of events and the
// page only needs to know that something moved.
func (h *Hub) FollowDocker(ctx context.Context, d *docker.Client) {
	var pending atomic.Bool
	go func() {
		t := time.NewTicker(300 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if pending.Swap(false) {
					h.broadcast(message{"docker", []byte("{}")})
				}
			}
		}
	}()
	go func() {
		wait := time.Second
		failed := false
		for ctx.Err() == nil {
			start := time.Now()
			err := d.Events(ctx, func() { pending.Store(true) })
			if ctx.Err() != nil {
				return
			}
			if time.Since(start) > time.Minute {
				wait = time.Second
				failed = false
			}
			if !failed {
				log.Printf("lost Docker's event stream (%v); the overview falls back to polling until it is back", err)
				failed = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if wait < 30*time.Second {
				wait *= 2
			}
			// Anything may have changed while the stream was down.
			pending.Store(true)
		}
	}()
}

func (h *Hub) broadcast(m message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c <- m:
		default:
			// A client that does not keep up misses lines rather than
			// holding everyone else back; it reloads on reconnect.
		}
	}
}

func (h *Hub) subscribe() (chan message, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) >= maxStreamClients {
		return nil, false
	}
	c := make(chan message, 256)
	h.clients[c] = struct{}{}
	return c, true
}

func (h *Hub) unsubscribe(c chan message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, c)
}

// ServeHTTP is GET /api/stream: new events and log lines as they are
// written, as server-sent events.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, ok := h.subscribe()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "too many open live views")
		return
	}
	defer h.unsubscribe(c)

	rc := http.NewResponseController(w)
	// The server's timeouts are for ordinary requests; a stream stays open
	// for as long as the page does. The read deadline must go too: when it
	// passes, net/http cancels the request context and the stream would end
	// every 30 seconds. Each write gets its own short deadline instead, so a
	// client that stops reading is dropped rather than held forever.
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 3000\n\n")
	_ = rc.Flush()

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
		case m := <-c:
			_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.kind, m.data); err != nil {
				return
			}
		}
		if rc.Flush() != nil {
			return
		}
	}
}

// tailer reads lines appended to a file. The engine trims its files by
// writing the last lines to a new file and moving it over the old one, and it
// often does so right after a pass ends. The new file starts with the end of
// the old one, so the tailer finds the last bytes it has already seen in the
// new file and goes on right after them: lines written just before the trim
// are still sent, and nothing is sent twice.
type tailer struct {
	path    string
	off     int64
	ino     uint64
	partial []byte
	seen    []byte // the last bytes read, to find the place again after a trim
}

const tailSeen = 4 << 10

func fileIno(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func (t *tailer) remember(b []byte) {
	t.seen = append(t.seen, b...)
	if len(t.seen) > tailSeen {
		t.seen = append([]byte(nil), t.seen[len(t.seen)-tailSeen:]...)
	}
}

func (t *tailer) skipToEnd() {
	fi, err := os.Stat(t.path)
	if err != nil {
		return
	}
	t.off, t.ino = fi.Size(), fileIno(fi)
	f, err := os.Open(t.path)
	if err != nil {
		return
	}
	defer f.Close()
	start := max(t.off-tailSeen, 0)
	b := make([]byte, t.off-start)
	if n, _ := f.ReadAt(b, start); n > 0 {
		t.remember(b[:n])
	}
}

// resync finds where to go on in a file that was replaced or cut.
func (t *tailer) resync(f *os.File) {
	t.off = 0
	if len(t.seen) == 0 {
		t.partial = nil
		return
	}
	head, _ := io.ReadAll(io.LimitReader(f, 4<<20))
	// The kept part is longer than what the tailer remembers: find the
	// remembered bytes in it.
	if i := bytes.Index(head, t.seen); i >= 0 {
		t.off = int64(i + len(t.seen))
		return
	}
	// The kept part is shorter: the file starts with the end of what was
	// remembered. Take the longest such start that ends a line.
	for p := min(len(t.seen), len(head)); p > 0; p-- {
		if head[p-1] == '\n' && bytes.HasSuffix(t.seen, head[:p]) {
			// Anything after the match is read again, an unfinished line too.
			t.off, t.partial = int64(p), nil
			return
		}
	}
	// Not found: a different file altogether. Read it from the start.
	t.partial, t.seen = nil, nil
}

// read returns the complete lines added since the last call, at most 1 MiB.
func (t *tailer) read() [][]byte {
	f, err := os.Open(t.path)
	if err != nil {
		t.off, t.ino, t.partial = 0, 0, nil
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	if ino := fileIno(fi); ino != t.ino || fi.Size() < t.off {
		t.ino = ino
		t.resync(f)
	}
	if fi.Size() <= t.off {
		return nil
	}
	if _, err := f.Seek(t.off, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	t.off += int64(len(b))
	t.remember(b)
	b = append(t.partial, b...)
	last := bytes.LastIndexByte(b, '\n')
	if last < 0 {
		t.partial = b
		if len(t.partial) > 64<<10 {
			t.partial = nil // a runaway line without an end: drop it
		}
		return nil
	}
	t.partial = append([]byte(nil), b[last+1:]...)
	var lines [][]byte
	for _, l := range bytes.Split(b[:last], []byte("\n")) {
		if len(l) > 0 {
			lines = append(lines, l)
		}
	}
	return lines
}
