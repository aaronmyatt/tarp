package record

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// maxCastLineBytes bounds one cast line; a single event holds at most a
	// flush interval's worth of one pane's output.
	maxCastLineBytes = 64 << 20
	// maxCastEvents bounds a read; at one event per flush interval this is
	// months of continuous output for one pane.
	maxCastEvents = 50_000_000
	// castReadBufBytes sizes the reader's initial buffer.
	castReadBufBytes = 64 << 10
)

// CastEvent is one replayed output event.
type CastEvent struct {
	Data    string
	Elapsed float64
}

// Cast is a parsed cast file.
type Cast struct {
	Events        []CastEvent
	Width, Height int
	Timestamp     int64
}

// ReadCast parses an asciicast v2 file. Crash tolerance is the point
// (design §4.3): an append-only file killed mid-write has at most one
// truncated trailing line, which is silently tolerated; corruption anywhere
// else is an error.
func ReadCast(path string) (*Cast, error) {
	assert.Always(path != "", "cast path must be non-empty")
	//nolint:gosec // G304: cast paths come from tarp's own data dir and catalog
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("record: open cast: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only close

	// bufio.Reader, not Scanner: event lines can exceed Scanner's cap, the
	// same trap as control-mode lines (design §4.1).
	br := bufio.NewReaderSize(f, castReadBufBytes)
	headerLine, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("record: cast has no complete header: %w", err)
	}
	var header castHeader
	if err := json.Unmarshal([]byte(headerLine), &header); err != nil {
		return nil, fmt.Errorf("record: bad cast header: %w", err)
	}
	if header.Version != castVersion {
		return nil, fmt.Errorf("record: unsupported cast version %d", header.Version)
	}
	cast := &Cast{Width: header.Width, Height: header.Height, Timestamp: header.Timestamp}

	for range maxCastEvents { // bounded read (Power of Ten rule 2)
		line, readErr := br.ReadString('\n')
		assert.Alwaysf(len(line) <= maxCastLineBytes, "cast line of %d bytes exceeds bound", len(line))
		if readErr != nil {
			// EOF without a trailing newline = the one tolerated truncation.
			return cast, nil
		}
		event, kind, ok := parseCastEvent(line)
		if !ok {
			return nil, fmt.Errorf("record: corrupt cast event %d", len(cast.Events))
		}
		if kind == "o" {
			cast.Events = append(cast.Events, event)
		}
	}
	return nil, fmt.Errorf("record: cast exceeds %d events", maxCastEvents)
}

// parseCastEvent decodes one [elapsed, kind, data] line. Kinds other than
// output ("i" input, "r" resize, "m" marker) parse fine; the caller decides
// what to keep. Ref: https://docs.asciinema.org/manual/asciicast/v2/#event-stream
func parseCastEvent(line string) (CastEvent, string, bool) {
	assert.Always(line != "", "event line must be non-empty")
	assert.Alwaysf(len(line) <= maxCastLineBytes, "event line of %d bytes exceeds bound", len(line))
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil || len(raw) != 3 {
		return CastEvent{}, "", false
	}
	var elapsed float64
	var kind, data string
	badElapsed := json.Unmarshal(raw[0], &elapsed) != nil
	badKind := json.Unmarshal(raw[1], &kind) != nil
	badData := json.Unmarshal(raw[2], &data) != nil
	if badElapsed || badKind || badData {
		return CastEvent{}, "", false
	}
	return CastEvent{Elapsed: elapsed, Data: data}, kind, true
}
