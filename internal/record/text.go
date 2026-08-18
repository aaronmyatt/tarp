package record

import (
	"bytes"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// ftsChunkTargetBytes is the plaintext chunk size fed to FTS5 (design
	// §4.3, "~4 KiB, aligned to line breaks"). Small enough that a hit points
	// at a narrow slice of time, large enough that phrases survive intact.
	ftsChunkTargetBytes = 4 << 10
	// ftsChunkHardLimit cuts a chunk even without a line break — a pane
	// emitting one enormous line must not grow the buffer without bound.
	ftsChunkHardLimit = 64 << 10
	// The C0 controls that steer escape parsing.
	// Ref: https://invisible-island.net/xterm/ctlseqs/ctlseqs.html
	byteESC = 0x1b
	byteBEL = 0x07
	byteDEL = 0x7f
	// bytePrintableMin is the first non-control byte.
	bytePrintableMin = 0x20
	// CSI final bytes fall in this inclusive range.
	csiFinalMin = 0x40
	csiFinalMax = 0x7e
)

// stripState is the ANSI/VT parser's position. A state machine, deliberately
// not a regex (design §4.3): escape sequences routinely straddle two pty
// writes, and only a stateful parser survives that.
// Sequence grammar ref: https://invisible-island.net/xterm/ctlseqs/ctlseqs.html
type stripState int

const (
	// stateGround: ordinary text.
	stateGround stripState = iota
	// stateEsc: an ESC (0x1b) was seen; the next byte selects the sequence.
	stateEsc
	// stateCSI: inside ESC [ ... consuming until a final byte (0x40-0x7e).
	stateCSI
	// stateString: inside a string sequence (OSC/DCS/APC/PM/SOS), which ends
	// at BEL or at a String Terminator (ESC \).
	stateString
	// stateStringEsc: saw ESC inside a string sequence; '\' ends it.
	stateStringEsc
	// stateSkipOne: consume exactly one byte (charset selectors like ESC ( B).
	stateSkipOne
)

// ansiStripper reduces terminal output to searchable plaintext. It is
// stateful across calls precisely because sequences split across writes.
type ansiStripper struct {
	state stripState
}

// strip appends the plaintext of src to dst and returns it. Printable bytes,
// newlines, and tabs survive; escape sequences and other control bytes do
// not. Bytes >= 0x80 pass through untouched, keeping UTF-8 intact.
func (s *ansiStripper) strip(dst, src []byte) []byte {
	assert.Always(s != nil, "strip requires a stripper")
	for _, c := range src { // bounded by len(src)
		switch s.state {
		case stateGround:
			dst = s.stripGround(dst, c)
		case stateEsc:
			s.state = escapeNext(c)
		case stateCSI:
			// Final byte of a CSI sequence is 0x40-0x7e; params/intermediates
			// (0x20-0x3f) are consumed silently.
			if c >= csiFinalMin && c <= csiFinalMax {
				s.state = stateGround
			}
		case stateString:
			s.state = stringNext(c)
		case stateStringEsc:
			// ESC \ is the String Terminator; ESC anything-else restarts the
			// string body rather than losing the byte's framing.
			if c == '\\' {
				s.state = stateGround
			} else {
				s.state = stateString
			}
		case stateSkipOne:
			s.state = stateGround
		default:
			assert.Never("unhandled ANSI strip state")
		}
	}
	return dst
}

// stripGround handles one byte of ordinary text.
func (s *ansiStripper) stripGround(dst []byte, c byte) []byte {
	switch {
	case c == byteESC:
		s.state = stateEsc
		return dst
	case c == '\n' || c == '\t':
		return append(dst, c)
	case c == '\r':
		// Carriage returns drive in-place redraws (progress bars); for search
		// purposes the text either side of one is simply adjacent.
		return dst
	case c < bytePrintableMin || c == byteDEL:
		return dst // other C0 controls and DEL carry no searchable text
	default:
		return append(dst, c)
	}
}

// escapeNext returns the state after ESC + c.
func escapeNext(c byte) stripState {
	switch c {
	case '[': // CSI
		return stateCSI
	case ']', 'P', '^', '_', 'X': // OSC, DCS, PM, APC, SOS
		return stateString
	case '(', ')', '*', '+', '-', '.', '/', ' ', '#', '%': // charset/designators
		return stateSkipOne
	default:
		return stateGround // two-byte escapes (ESC =, ESC >, ESC M, ...)
	}
}

// stringNext returns the state after byte c inside a string sequence.
func stringNext(c byte) stripState {
	switch c {
	case byteBEL: // terminates OSC
		return stateGround
	case byteESC: // possibly the start of ST
		return stateStringEsc
	default:
		return stateString
	}
}

// PlainText reduces terminal bytes to readable text, dropping escape
// sequences and control bytes. It is the same reduction the search index
// uses, exposed for `tarp bake`, which must write plain characters into an
// Excalidraw text element rather than raw terminal output.
func PlainText(ansi []byte) string {
	var stripper ansiStripper
	return string(stripper.strip(nil, ansi))
}

// textChunk is a slice of a pane's plaintext with the elapsed-seconds window
// it covers — enough for search to point at the moment in the cast.
type textChunk struct {
	paneUUID string
	text     string
	tStart   float64
	tEnd     float64
}

// textChunker accumulates stripped plaintext and emits line-aligned chunks.
// One per cast writer, so it is single-goroutine by construction.
type textChunker struct {
	paneUUID string
	buf      []byte
	tStart   float64
	tEnd     float64
	stripper ansiStripper
	started  bool
}

// add folds one write into the buffer, returning a chunk when one is ready.
func (c *textChunker) add(elapsed float64, data []byte) (textChunk, bool) {
	assert.Always(c.paneUUID != "", "chunker requires a pane uuid")
	assert.Always(elapsed >= 0, "elapsed time must not be negative")
	before := len(c.buf)
	c.buf = c.stripper.strip(c.buf, data)
	if len(c.buf) == before {
		return textChunk{}, false // pure escape sequences: nothing searchable
	}
	if !c.started {
		c.tStart = elapsed
		c.started = true
	}
	c.tEnd = elapsed
	if len(c.buf) < ftsChunkTargetBytes {
		return textChunk{}, false
	}
	return c.cut()
}

// cut splits the buffer at the last line break at or after the target size,
// falling back to a hard cut for a single enormous line.
func (c *textChunker) cut() (textChunk, bool) {
	assert.Alwaysf(len(c.buf) >= ftsChunkTargetBytes, "cut below target: %d", len(c.buf))
	split := lastNewline(c.buf)
	if split <= 0 {
		if len(c.buf) < ftsChunkHardLimit {
			return textChunk{}, false // wait for a line break
		}
		split = len(c.buf) // one absurdly long line: cut it anyway
	}
	chunk := textChunk{
		paneUUID: c.paneUUID,
		text:     string(c.buf[:split]),
		tStart:   c.tStart,
		tEnd:     c.tEnd,
	}
	rest := append(make([]byte, 0, len(c.buf)-split), c.buf[split:]...)
	c.buf = rest
	c.tStart = c.tEnd
	c.started = len(c.buf) > 0
	assert.Always(chunk.text != "", "emitted chunk must carry text")
	return chunk, true
}

// flush emits whatever remains, for pane death and daemon shutdown.
func (c *textChunker) flush() (textChunk, bool) {
	if len(c.buf) == 0 {
		return textChunk{}, false
	}
	chunk := textChunk{
		paneUUID: c.paneUUID,
		text:     string(c.buf),
		tStart:   c.tStart,
		tEnd:     c.tEnd,
	}
	c.buf = nil
	c.started = false
	return chunk, true
}

// lastNewline returns the index just past the final '\n', or 0 if none.
// Ref: https://pkg.go.dev/bytes#LastIndexByte
func lastNewline(buf []byte) int {
	return bytes.LastIndexByte(buf, '\n') + 1
}
