package record

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"
	"unicode/utf8"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// castFlushInterval / castFlushBytes: design §4.3 — buffered writer,
	// flush on 250 ms ticker or 64 KiB, fsync on pane death and shutdown.
	castFlushInterval = 250 * time.Millisecond
	castFlushBytes    = 64 << 10
	// castQueueChunks is the writer's inbox. Sends BLOCK when full (the
	// recorder never drops bytes — design §4.3 invariant); disk appends
	// outpace tmux, so in practice this absorbs bursts.
	castQueueChunks = 4096
	// castBufBytes sizes the bufio layer above the file.
	castBufBytes = 128 << 10
	// maxUTF8TailBytes bounds the carried incomplete-rune tail.
	maxUTF8TailBytes = utf8.UTFMax - 1
	// castVersion is the asciicast format version tarp writes and reads.
	castVersion = 2
	// castFilePerm keeps recordings owner-only: casts are terminal history.
	castFilePerm = 0o600
)

// castHeader is the asciicast v2 header line.
// Ref: https://docs.asciinema.org/manual/asciicast/v2/
type castHeader struct {
	Version   int   `json:"version"`
	Width     int   `json:"width"`
	Height    int   `json:"height"`
	Timestamp int64 `json:"timestamp"`
}

// castChunk is one write destined for a cast file.
type castChunk struct {
	t    time.Time
	data []byte
}

// castWriter owns one cast file — the file's only writer, ever (design §10
// rule 4). It consumes chunks from queue in its own goroutine; closing queue
// finalizes the file (flush + fsync + close), then done closes.
type castWriter struct {
	queue chan castChunk
	done  chan struct{}
	// text feeds the search indexer. Stripping and chunking happen here
	// rather than on the mirror hub so the hub stays free to drain control
	// events (design §3 lists the indexer as its own fan-out).
	text chan<- textChunk
	// err is set (in the goroutine, read after done) on the first IO
	// failure; later chunks are consumed-and-dropped so senders never wedge.
	err    error
	path   string
	chunks textChunker
}

// newCastWriter creates path exclusively, writes the header, and starts the
// writer goroutine. start anchors the elapsed-seconds timestamps; text
// receives searchable chunks (nil disables indexing).
func newCastWriter(
	path, paneUUID string, width, height int, start time.Time, text chan<- textChunk,
) (*castWriter, error) {
	assert.Always(path != "", "cast path must be non-empty")
	assert.Always(paneUUID != "", "cast writer requires a pane uuid")
	assert.Always(width > 0 && height > 0, "cast header needs a real pane size")

	// O_EXCL: a UUID collision or double-registration must fail loudly, not
	// interleave two writers. Ref: https://pkg.go.dev/os#OpenFile
	//nolint:gosec // G304: path is <data-dir>/casts/<our-uuid>.cast, never user input
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, castFilePerm)
	if err != nil {
		return nil, fmt.Errorf("record: create cast: %w", err)
	}
	header, err := json.Marshal(castHeader{Version: castVersion, Width: width, Height: height, Timestamp: start.Unix()})
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("record: marshal header: %w", err)
	}
	if _, err := f.Write(append(header, '\n')); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("record: write header: %w", err)
	}
	w := &castWriter{
		queue:  make(chan castChunk, castQueueChunks),
		done:   make(chan struct{}),
		text:   text,
		chunks: textChunker{paneUUID: paneUUID},
		path:   path,
	}
	go w.run(f, start)
	return w, nil
}

// resumeCastWriter reopens an existing cast for appending: no header (the
// file already has one) and no O_EXCL (the file must already exist). start is
// the pane's ORIGINAL birth, so new events continue the same elapsed-seconds
// timeline rather than restarting it.
func resumeCastWriter(path, paneUUID string, start time.Time, text chan<- textChunk) (*castWriter, error) {
	assert.Always(path != "", "cast path must be non-empty")
	assert.Always(paneUUID != "", "cast writer requires a pane uuid")
	assert.Always(!start.IsZero(), "resumed cast needs its original start time")

	// O_APPEND without O_CREATE: resuming a cast that vanished (gc, or a hand
	// with rm) must fail rather than silently start a headerless file.
	//nolint:gosec // G304: path is <data-dir>/casts/<our-uuid>.cast, never user input
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, castFilePerm)
	if err != nil {
		return nil, fmt.Errorf("record: resume cast: %w", err)
	}
	w := &castWriter{
		queue:  make(chan castChunk, castQueueChunks),
		done:   make(chan struct{}),
		text:   text,
		chunks: textChunker{paneUUID: paneUUID},
		path:   path,
	}
	go w.run(f, start)
	return w, nil
}

// append hands bytes to the writer goroutine, blocking if the queue is full
// — backpressure, never loss. Must not be called after close.
func (w *castWriter) append(t time.Time, data []byte) {
	assert.Always(len(data) > 0, "empty appends are caller bugs")
	assert.Always(w.queue != nil, "append after close")
	w.queue <- castChunk{t: t, data: data}
}

// close finalizes the cast: drains the queue, flushes, fsyncs, closes the
// file. Blocks until durable; returns the first IO error the writer hit.
func (w *castWriter) close() error {
	close(w.queue)
	<-w.done
	return w.err
}

// run is the file-owning goroutine: a pane-lifetime loop (Power of Ten rule
// 2's sanctioned exception), ending when queue closes.
func (w *castWriter) run(f *os.File, start time.Time) {
	assert.Always(f != nil, "cast writer needs an open file")
	bw := bufio.NewWriterSize(f, castBufBytes)
	ticker := time.NewTicker(castFlushInterval)
	defer ticker.Stop()
	var tail []byte // carried bytes of a rune split across chunks
	unflushed := 0
	for {
		select {
		case chunk, open := <-w.queue:
			if !open {
				w.finalize(bw, f, start, tail)
				return
			}
			tail, unflushed = w.consume(bw, start, tail, chunk, unflushed)
		case <-ticker.C:
			if w.err == nil && bw.Buffered() > 0 {
				w.setErr(bw.Flush())
				unflushed = 0
			}
		}
	}
}

// consume handles one queued chunk: write it, flush if the threshold is hit,
// or — after a disk failure — swallow it so senders never wedge.
func (w *castWriter) consume(
	bw *bufio.Writer, start time.Time, tail []byte, chunk castChunk, unflushed int,
) ([]byte, int) {
	assert.Always(bw != nil, "consume requires the buffered writer")
	if w.err != nil {
		return tail, unflushed
	}
	tail, unflushed = w.writeChunk(bw, start, tail, chunk, unflushed)
	if unflushed >= castFlushBytes {
		w.setErr(bw.Flush())
		unflushed = 0
	}
	return tail, unflushed
}

// writeChunk emits one asciicast event, holding back a trailing incomplete
// UTF-8 rune so multibyte characters split across pty writes are not mangled
// by JSON's replacement-character coercion.
func (w *castWriter) writeChunk(
	bw *bufio.Writer, start time.Time, tail []byte, chunk castChunk, unflushed int,
) ([]byte, int) {
	assert.Always(bw != nil, "writeChunk requires the buffered writer")
	assert.Alwaysf(len(tail) <= maxUTF8TailBytes, "carried tail of %d bytes", len(tail))
	data := chunk.data
	if len(tail) > 0 {
		data = append(append(make([]byte, 0, len(tail)+len(data)), tail...), data...)
	}
	data, tail = splitIncompleteRune(data)
	if len(data) == 0 {
		return tail, unflushed
	}
	elapsed := chunk.t.Sub(start).Seconds()
	if elapsed < 0 {
		elapsed = 0 // clock skew must not produce a backwards cast
	}
	// Event: [elapsed_seconds, "o", data]. json.Marshal guarantees one line.
	line, err := json.Marshal([]any{elapsed, "o", string(data)})
	if err != nil {
		w.setErr(err)
		return tail, unflushed
	}
	if _, err := bw.Write(append(line, '\n')); err != nil {
		w.setErr(err)
		return tail, unflushed
	}
	if chunk, ready := w.chunks.add(elapsed, data); ready {
		w.emitText(chunk)
	}
	return tail, unflushed + len(line) + 1
}

// emitText hands a chunk to the indexer without ever blocking: the search
// index is derived data, rebuildable from the casts, so under an extreme
// flood it is the index that degrades — never the recording.
func (w *castWriter) emitText(chunk textChunk) {
	assert.Always(chunk.text != "", "emitted chunk must carry text")
	if w.text == nil {
		return
	}
	select {
	case w.text <- chunk:
	default:
	}
}

// finalize makes the cast durable: flush any carried tail as-is (a rune cut
// off by pane death is data too), then flush, fsync, close.
func (w *castWriter) finalize(bw *bufio.Writer, f *os.File, start time.Time, tail []byte) {
	assert.Always(bw != nil && f != nil, "finalize requires writer and file")
	if w.err == nil && len(tail) > 0 {
		w.writeChunk(bw, start, nil, castChunk{t: time.Now(), data: tail}, 0)
	}
	if chunk, ready := w.chunks.flush(); ready {
		w.emitText(chunk)
	}
	if w.err == nil {
		w.setErr(bw.Flush())
	}
	if w.err == nil {
		// fsync on death/shutdown (design §4.3): the cast must survive
		// power loss from here on. Ref: https://pkg.go.dev/os#File.Sync
		w.setErr(f.Sync())
	}
	if err := f.Close(); err != nil && w.err == nil {
		w.err = err
	}
	close(w.done)
}

// setErr records the first IO failure; later ones are noise.
func (w *castWriter) setErr(err error) {
	if err != nil && w.err == nil {
		w.err = fmt.Errorf("record: cast %s: %w", w.path, err)
	}
}

// splitIncompleteRune returns (complete, tail): data minus any trailing
// incomplete UTF-8 sequence, and that carried tail (at most 3 bytes). Bytes
// that are invalid UTF-8 without being a rune prefix pass through untouched
// — never dropped.
func splitIncompleteRune(data []byte) ([]byte, []byte) {
	n := len(data)
	// A rune is at most UTFMax bytes, so only the last UTFMax-1 bytes can be
	// an incomplete prefix. Bounded scan (Power of Ten rule 2).
	// Ref: https://pkg.go.dev/unicode/utf8#FullRune
	for back := 1; back <= maxUTF8TailBytes && back <= n; back++ {
		b := data[n-back]
		if b < utf8.RuneSelf {
			return data, nil // ASCII can't be mid-rune
		}
		if !utf8.RuneStart(b) {
			continue // continuation byte; keep scanning back for the start
		}
		if utf8.FullRune(data[n-back:]) {
			return data, nil // decodes as-is (garbage decodes as U+FFFD; not a split)
		}
		return data[:n-back], data[n-back:]
	}
	return data, nil
}
