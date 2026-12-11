package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"cnaf/internal/core"
)

// maxStreamClients bounds open live streams. A homelab UI has a handful;
// the bound stops a client that opens streams in a loop.
const maxStreamClients = 32

// message is one server-sent event.
type message struct {
	kind string // "event" or "log"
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
	// The server's write timeout is for ordinary requests; a stream stays
	// open for as long as the page does.
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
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
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
		case m := <-c:
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.kind, m.data); err != nil {
				return
			}
		}
		if rc.Flush() != nil {
			return
		}
	}
}

// tailer reads lines appended to a file. When the file is replaced (the
// engine trims it with tail and mv) it continues at the end of the new file:
// the trimmed file holds the same last lines, so nothing is sent twice.
type tailer struct {
	path    string
	off     int64
	ino     uint64
	partial []byte
}

func fileIno(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func (t *tailer) skipToEnd() {
	if fi, err := os.Stat(t.path); err == nil {
		t.off, t.ino = fi.Size(), fileIno(fi)
	}
}

// read returns the complete lines added since the last call, at most 1 MiB.
func (t *tailer) read() [][]byte {
	fi, err := os.Stat(t.path)
	if err != nil {
		t.off, t.ino, t.partial = 0, 0, nil
		return nil
	}
	if ino := fileIno(fi); ino != t.ino {
		if t.ino == 0 {
			// The file appeared since the last look: read it from the start.
			t.off = 0
		} else {
			t.off = fi.Size()
		}
		t.ino, t.partial = ino, nil
	}
	if fi.Size() < t.off {
		t.off, t.partial = 0, nil
	}
	if fi.Size() == t.off {
		return nil
	}
	f, err := os.Open(t.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(t.off, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	t.off += int64(len(b))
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
