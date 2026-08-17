package control

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// maxControlLineBytes bounds a single control-mode line. %output lines
	// carry a full write's worth of escaped bytes, so this is generous; with
	// pause-mode flow control tmux never legitimately exceeds it, and a
	// violation is a protocol breakdown we refuse to limp through.
	maxControlLineBytes = 16 << 20
	// maxPendingCommands bounds the FIFO of in-flight commands; the writer
	// blocks (backpressure) rather than queueing without limit.
	maxPendingCommands = 64
	// maxReplyLines bounds one reply body. capture-pane of a full scrollback
	// is the biggest legitimate reply; a million lines is far beyond it.
	maxReplyLines = 1 << 20
	// eventBufferSize decouples the reader from consumers momentarily; the
	// mirror hub must still drain promptly (design §10 rule 3).
	eventBufferSize = 1024
	// readerBufBytes is the bufio.Reader's initial buffer; ReadString grows
	// past it as needed, which is why Scanner (hard 64 KiB cap) is banned
	// here (design §4.1).
	readerBufBytes = 256 << 10
	// startTimeout bounds how long NewSession/Attach wait for tmux's initial
	// reply block before giving up.
	startTimeout = 10 * time.Second
	// closeTimeout bounds how long Close waits for tmux to detach after
	// stdin closes before killing the process.
	closeTimeout = 5 * time.Second
	// maxSessionNameLen bounds validateSessionName's scan.
	maxSessionNameLen = 200
)

// ErrClosed is returned by Command and SendKeys once the control client has
// detached (tmux exited, was killed, or Close ran).
var ErrClosed = errors.New("control: client closed")

// Options selects which tmux server to talk to. The zero value means the
// user's default server and config — right for production; tests pass an
// isolated socket and -f /dev/null so they never touch a real session.
type Options struct {
	// SocketName is tmux's -L flag (socket name in tmux's socket dir).
	SocketName string
	// ConfigFile is tmux's -f flag; "/dev/null" gives a pristine server.
	ConfigFile string
}

// cmdResult is one command's outcome, delivered on its reply channel.
type cmdResult struct {
	err   error
	lines []string
}

// cmdRequest pairs a command line with the channel its reply is owed to.
// A channel, not a callback: Power of Ten rule 9 bans function pointers, and
// channels keep the reply path visible to the race detector.
type cmdRequest struct {
	reply   chan cmdResult
	command string
}

// replyState is the reader's in-progress reply block, if any.
type replyState struct {
	dest   chan cmdResult // nil when no command is owed this block
	guard  string         // %begin's "<time> <cmdnum> <flags>", matched by %end/%error
	lines  []string
	active bool
}

// Client is one control-mode connection: a supervised `tmux -C` process, a
// writer goroutine that solely owns stdin (the command mux) and a reader
// goroutine that solely owns stdout (the parser) — concurrency rule 1. Both
// exit when tmux does; restart/backoff is the mirror slice's job (M2).
type Client struct {
	proc      *exec.Cmd
	stdin     io.WriteCloser
	stderr    *bytes.Buffer
	events    chan Event
	requests  chan cmdRequest
	pending   chan chan cmdResult
	closing   chan struct{} // closed by Close: reader may drop events
	done      chan struct{} // closed by reader on exit: everything is over
	closeErr  error
	closeOnce sync.Once
}

// NewSession spawns `tmux -C new-session -A -s name`: attach if the session
// exists, create it otherwise. Blocks until tmux confirms (or refuses) the
// attach via the initial reply block.
func NewSession(name string, opts Options) (*Client, error) {
	assert.Always(name != "", "session name must be non-empty")
	err := validateSessionName(name)
	if err != nil {
		return nil, err
	}
	// Ref: https://man.openbsd.org/tmux#new-session
	return start(append(opts.baseArgs(), "new-session", "-A", "-s", name))
}

// Attach spawns `tmux -C attach-session -t name` against an existing
// session; it fails (with tmux's message) if the session does not exist.
func Attach(name string, opts Options) (*Client, error) {
	assert.Always(name != "", "session name must be non-empty")
	err := validateSessionName(name)
	if err != nil {
		return nil, err
	}
	// Ref: https://man.openbsd.org/tmux#attach-session
	return start(append(opts.baseArgs(), "attach-session", "-t", name))
}

// Close detaches the control client (EOF on stdin makes tmux drop it), waits
// for the reader to drain, and reaps the process — killing it only if it
// ignores the detach for closeTimeout. Safe to call more than once.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		close(c.closing)
		_ = c.stdin.Close() // best effort: the pipe may already be broken
		select {
		case <-c.done:
		case <-time.After(closeTimeout):
			_ = c.proc.Process.Kill() // force EOF; reader exits right after
			<-c.done
		}
		// Wait must come after the reader is done with the stdout pipe.
		// Ref: https://pkg.go.dev/os/exec#Cmd.Wait
		c.closeErr = c.proc.Wait()
	})
	return c.closeErr
}

// Command sends one tmux command down the mux and returns its reply body
// lines. Replies arrive strictly in FIFO order (tmux guarantees it), which is
// what makes matching-by-order sound.
func (c *Client) Command(ctx context.Context, command string) ([]string, error) {
	assert.Always(command != "", "empty command would desync the reply FIFO")
	assert.Always(!strings.ContainsAny(command, "\n\r"), "newline in command would desync the reply FIFO")

	req := cmdRequest{reply: make(chan cmdResult, 1), command: command}
	select {
	case c.requests <- req:
	case <-c.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case res := <-req.reply:
		return res.lines, res.err
	case <-ctx.Done():
		return nil, ctx.Err() // reply chan is buffered; late delivery just gets dropped
	case <-c.done:
		// The reader drains pending on exit, so a result may already be here.
		select {
		case res := <-req.reply:
			return res.lines, res.err
		default:
			return nil, ErrClosed
		}
	}
}

// Done is closed when the connection is over: tmux exited, was killed, or
// Close ran. After Done, Events is closed and Command returns ErrClosed.
func (c *Client) Done() <-chan struct{} { return c.done }

// Events returns the notification stream. The channel is closed after the
// final event (usually EventExit). Consumers must drain promptly: the buffer
// absorbs bursts, but the recorder-grade guarantee (never drop) belongs to
// the mirror slice's fan-out, not here.
func (c *Client) Events() <-chan Event { return c.events }

// SendKeys types raw bytes into a pane via `send-keys -H`, chunked so each
// command line stays small. The bytes land on the pty verbatim — no key-name
// or quoting interpretation anywhere (design §4.1 input path).
func (c *Client) SendKeys(ctx context.Context, paneID string, data []byte) error {
	assert.Always(len(data) > 0, "SendKeys requires at least one byte")
	err := validatePaneID(paneID)
	if err != nil {
		return err
	}
	// Bounded: off strictly increases by at least 1 each pass, up to len(data).
	for off := 0; off < len(data); off += maxSendKeysChunk {
		end := min(off+maxSendKeysChunk, len(data))
		command := "send-keys -H -t " + paneID + " " + hexKeyArgs(data[off:end])
		_, err := c.Command(ctx, command)
		if err != nil {
			return err
		}
	}
	return nil
}

// maxBaseArgs is baseArgs' capacity: -f <file> -L <socket> -C at most.
const maxBaseArgs = 5

// baseArgs renders the tmux server-selection flags plus -C (control mode).
func (o Options) baseArgs() []string {
	args := make([]string, 0, maxBaseArgs)
	if o.ConfigFile != "" {
		args = append(args, "-f", o.ConfigFile)
	}
	if o.SocketName != "" {
		args = append(args, "-L", o.SocketName)
	}
	return append(args, "-C")
}

// start spawns tmux, wires the two protocol goroutines, and waits for the
// initial reply block — which is the reply to the attach/new-session command
// itself (verified in testdata/tmux-3.7b-session.txt), so its %error is the
// authoritative "could not attach" signal.
func start(args []string) (*Client, error) {
	assert.Always(len(args) > 0, "start requires tmux arguments")
	// Fixed binary name resolved via $PATH; args are constant flags plus
	// validated session names.
	//nolint:gosec // G204: binary is the constant "tmux"; args are validated above
	proc := exec.CommandContext(context.Background(), "tmux", args...)
	stdin, err := proc.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("control: stdin pipe: %w", err)
	}
	stdout, err := proc.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("control: stdout pipe: %w", err)
	}
	c := &Client{
		proc:     proc,
		stdin:    stdin,
		stderr:   &bytes.Buffer{},
		events:   make(chan Event, eventBufferSize),
		requests: make(chan cmdRequest),
		pending:  make(chan chan cmdResult, maxPendingCommands),
		closing:  make(chan struct{}),
		done:     make(chan struct{}),
	}
	proc.Stderr = c.stderr
	greeting := make(chan cmdResult, 1)
	c.pending <- greeting // owed to the implicit attach command; never blocks: queue is empty
	startErr := proc.Start()
	if startErr != nil {
		return nil, fmt.Errorf("control: spawn tmux: %w", startErr)
	}
	go c.writerLoop()
	go c.readerLoop(stdout)
	return c.awaitGreeting(greeting)
}

// awaitGreeting resolves the initial reply block into attach success/failure.
func (c *Client) awaitGreeting(greeting <-chan cmdResult) (*Client, error) {
	assert.Always(greeting != nil, "greeting channel must exist")
	select {
	case res := <-greeting:
		if res.err != nil {
			_ = c.Close() // reap the process; the attach error is the story
			return nil, fmt.Errorf("control: attach failed: %w (stderr: %q)", res.err, c.stderr.String())
		}
		return c, nil
	case <-time.After(startTimeout):
		_ = c.Close()
		return nil, fmt.Errorf("control: no reply from tmux within %v", startTimeout)
	}
}

// writerLoop is the single owner of stdin — the command mux. Deliberately
// non-terminating until done (Power of Ten rule 2's sanctioned exception for
// process-lifetime loops).
func (c *Client) writerLoop() {
	for {
		select {
		case <-c.done:
			return
		case req := <-c.requests:
			// Enqueue BEFORE writing: the reply can arrive the instant tmux
			// reads the command, and the reader must find the pending entry.
			select {
			case c.pending <- req.reply:
			case <-c.done:
				req.reply <- cmdResult{err: ErrClosed} // buffered; never blocks
				return
			}
			_, err := io.WriteString(c.stdin, req.command+"\n")
			if err != nil {
				// Broken stdin means tmux is gone; the reader hits EOF and
				// drains pending (including this entry) with ErrClosed.
				continue
			}
		}
	}
}

// readerLoop is the single owner of stdout — the parser. bufio.Reader, never
// Scanner: %output lines regularly exceed Scanner's 64 KiB cap (design §4.1).
// Deliberately non-terminating until EOF (rule 2's process-lifetime exception).
func (c *Client) readerLoop(stdout io.Reader) {
	assert.Always(stdout != nil, "readerLoop requires a stdout pipe")
	br := bufio.NewReaderSize(stdout, readerBufBytes)
	rs := replyState{}
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			assert.Alwaysf(len(line) <= maxControlLineBytes, "control line of %d bytes exceeds bound", len(line))
			c.handleLine(trimLineEnding(line), &rs)
		}
		if err != nil {
			break // io.EOF when tmux detaches or dies; anything else is equally final
		}
	}
	c.shutdown(&rs)
}

// handleLine routes one line: reply-block framing first (guard-matched, so
// body text that merely resembles a frame cannot fake a block edge), then
// body accumulation, then notification parsing.
func (c *Client) handleLine(line string, rs *replyState) {
	assert.Always(rs != nil, "handleLine requires reply state")
	marker, guard := classifyReply(line)
	if rs.active {
		if (marker == markerEnd || marker == markerError) && guard == rs.guard {
			c.deliverReply(rs, marker == markerError)
			return
		}
		assert.Alwaysf(len(rs.lines) < maxReplyLines, "reply exceeded %d lines", maxReplyLines)
		rs.lines = append(rs.lines, line)
		return
	}
	switch marker {
	case markerBegin:
		rs.active = true
		rs.guard = guard
		rs.lines = nil
		select {
		case rs.dest = <-c.pending:
		default:
			rs.dest = nil // unsolicited block; tmux 3.x doesn't do this, but never crash on it
		}
	case markerEnd, markerError:
		assert.Never("reply frame outside a %begin block: " + line)
	case markerNone:
		if line == "" {
			return
		}
		select {
		case c.events <- parseNotification(line):
		case <-c.closing:
			// Close is in progress; the consumer may be gone. Dropping tail
			// events here is fine — recorder-grade delivery is M2's fan-out.
		}
	default:
		assert.Never("unhandled reply marker")
	}
}

// deliverReply completes the active block, routing it to the waiting command
// (if any) as success or as an error carrying tmux's message body.
func (c *Client) deliverReply(rs *replyState, failed bool) {
	assert.Always(rs.active, "deliverReply requires an active block")
	if rs.dest != nil {
		res := cmdResult{lines: rs.lines}
		if failed {
			res = cmdResult{err: fmt.Errorf("control: tmux: %s", strings.Join(rs.lines, "; "))}
		}
		rs.dest <- res // buffered chan of 1; the single delivery never blocks
	}
	rs.active = false
	rs.guard = ""
	rs.lines = nil
	rs.dest = nil
}

// shutdown settles every outstanding promise once the stream is over: fail
// the in-flight and queued commands, close events, then signal done.
func (c *Client) shutdown(rs *replyState) {
	assert.Always(rs != nil, "shutdown requires reply state")
	if rs.active && rs.dest != nil {
		rs.dest <- cmdResult{err: ErrClosed}
	}
	// Bounded drain: pending holds at most maxPendingCommands entries and
	// the writer stops enqueueing once done closes (below) — and blocks
	// waiting on done before that, so the queue only shrinks here.
	for i := 0; i < maxPendingCommands; i++ {
		select {
		case ch := <-c.pending:
			ch <- cmdResult{err: ErrClosed}
		default:
			i = maxPendingCommands // queue empty; terminate the drain
		}
	}
	close(c.events)
	close(c.done)
}

// validatePaneID accepts tmux pane ids: '%' followed by 1+ ASCII digits.
// External input (it will eventually arrive from browsers) gets an error
// return, not an assertion (Power of Ten rule 7).
func validatePaneID(paneID string) error {
	if len(paneID) < 2 || paneID[0] != '%' || len(paneID) > maxSessionNameLen {
		return fmt.Errorf("control: invalid pane id %q", paneID)
	}
	// Bounded by len(paneID) <= maxSessionNameLen (checked above).
	for i := 1; i < len(paneID); i++ {
		if paneID[i] < '0' || paneID[i] > '9' {
			return fmt.Errorf("control: invalid pane id %q", paneID)
		}
	}
	return nil
}

// validateSessionName rejects names that could smuggle flags or line breaks
// into the tmux command line we exec or the commands we later write.
func validateSessionName(name string) error {
	if name == "" || len(name) > maxSessionNameLen {
		return fmt.Errorf("control: invalid session name %q", name)
	}
	if name[0] == '-' {
		return fmt.Errorf("control: session name %q must not start with '-'", name)
	}
	// Bounded by len(name) <= maxSessionNameLen (checked above).
	// Range-over-int: https://go.dev/ref/spec#For_range
	for i := range len(name) {
		c := name[i]
		if c <= ' ' || c == 0x7f || c == ':' || c == '.' {
			// ':' and '.' are tmux target syntax; control chars and spaces
			// are trouble in command lines. Ref: https://man.openbsd.org/tmux#COMMANDS
			return fmt.Errorf("control: session name %q contains invalid byte %q", name, c)
		}
	}
	return nil
}
