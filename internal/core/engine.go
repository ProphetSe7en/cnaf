// Package core reads what the bash engine writes and works out what the UI
// shows: the engine's effective settings, its events and its log, and which
// containers belong to which master.
package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// Paths the engine writes. Kept in one place so tests can point them at a
// temporary directory.
type Paths struct {
	State     string // engine's effective settings, /tmp/cnaf/state.json
	Events    string // pass steps, /config/events.jsonl
	Log       string // the engine's log file
	Templates string // Unraid templates, /templates
}

// DefaultPaths are the paths inside the CNAF container.
func DefaultPaths() Paths {
	logFile := os.Getenv("LOG_FILE")
	if logFile == "" {
		logFile = "/var/log/containernetwork-autofix.log"
	}
	return Paths{
		State:     "/tmp/cnaf/state.json",
		Events:    "/config/events.jsonl",
		Log:       logFile,
		Templates: "/templates",
	}
}

// Setting is one engine setting as the engine applied it.
type Setting struct {
	Value  string `json:"value"`
	Source string `json:"source"` // env, ui or default
}

// EngineState is the engine's state.json.
type EngineState struct {
	PID      int                `json:"pid"`
	Updated  string             `json:"updated"`
	Masters  []string           `json:"masters"`
	Settings map[string]Setting `json:"settings"`
}

// ReadEngineState reads state.json. A missing file means the engine has not
// written it yet (it is starting); that is returned as os.ErrNotExist.
func ReadEngineState(path string) (*EngineState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st EngineState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// maxTailBytes bounds how much of a file the tail readers look at.
const maxTailBytes = 2 << 20

// tailBytes returns up to the last maxTailBytes of a file, starting at a
// line boundary.
func tailBytes(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := int64(0)
	if fi.Size() > maxTailBytes {
		off = fi.Size() - maxTailBytes
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTailBytes))
	if err != nil {
		return nil, err
	}
	if off > 0 {
		// Drop the partial first line.
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, nil
}

// TailLines returns the last n lines of a text file. A missing file gives
// no lines and no error: the log only exists once the engine wrote to it.
func TailLines(path string, n int) ([]string, error) {
	b, err := tailBytes(path)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	// Split by hand rather than with bufio.Scanner, whose line limit would
	// make one oversized line fail the whole read. A very long line is cut.
	const maxLine = 16 << 10
	b = bytes.TrimSuffix(b, []byte("\n"))
	all := bytes.Split(b, []byte("\n"))
	if len(b) == 0 {
		all = nil
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	lines := make([]string, 0, len(all))
	for _, l := range all {
		if len(l) > maxLine {
			l = append(l[:maxLine:maxLine], []byte(" [cut]")...)
		}
		lines = append(lines, string(l))
	}
	return lines, nil
}

// Event is one line of events.jsonl.
type Event struct {
	TS     string            `json:"ts"`
	Pass   string            `json:"pass"`
	Master string            `json:"master"`
	Step   string            `json:"step"`
	State  string            `json:"state"`
	Target string            `json:"target"`
	Detail map[string]string `json:"detail"`
}

// ReadEvents returns the last n events. Lines that do not parse are skipped,
// so one damaged line (a crash mid-write) does not hide the rest.
func ReadEvents(path string, n int) ([]Event, error) {
	lines, err := TailLines(path, n)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(lines))
	for _, l := range lines {
		var e Event
		if json.Unmarshal([]byte(l), &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}
