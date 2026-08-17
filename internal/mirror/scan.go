package mirror

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// scanTimeout bounds one list-panes round trip.
const scanTimeout = 10 * time.Second

// scanFieldCount: pane_id, pid, width, height, command, path.
const scanFieldCount = 6

// scanFormat is the list-panes -F template. Space-separated with the path
// LAST, parsed as the SplitN remainder so spaced paths survive. Tabs are not
// an option: tmux's format expansion replaces control characters with '_'
// (verified against tmux 3.7b), so a tab separator arrives as an underscore.
// A command name containing a space would shift the path — accepted;
// pane_current_command is a process name.
// Ref: https://man.openbsd.org/tmux#FORMATS
const scanFormat = "#{pane_id} #{pane_pid} #{pane_width} #{pane_height} " +
	"#{pane_current_command} #{pane_current_path}"

// scannedPane is one line of list-panes truth.
type scannedPane struct {
	tmuxID  string
	command string
	cwd     string
	pid     int
	width   int
	height  int
}

// scanResult reports a completed discovery scan to the hub.
type scanResult struct {
	err   error
	panes []scannedPane
}

// seedResult reports a completed scrollback capture to the hub.
type seedResult struct {
	err        error
	start      time.Time
	uuid       string
	tmuxID     string
	scrollback []byte
}

// checkpointResult reports a completed undertaker capture to the hub.
type checkpointResult struct {
	err    error
	t      time.Time
	uuid   string
	tmuxID string
	ansi   []byte
}

// startScan launches a pane discovery scan unless one is already in flight,
// in which case the request is remembered (single-flight + dirty bit): scans
// coalesce under event storms instead of piling up.
func (m *Mirror) startScan(st *hubState) {
	assert.Always(st != nil, "startScan requires hub state")
	if st.scanInFlight {
		st.scanDirty = true
		return
	}
	st.scanInFlight = true
	st.lastScan = time.Now()
	go m.scan()
}

// scan runs list-panes off the hub goroutine and reports back as a message —
// the hub must never block on the command mux (a full control event buffer
// upstream would deadlock the reply).
func (m *Mirror) scan() {
	assert.Always(m.session != "", "scan requires a session")
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	// -s: every pane in the session. Ref: https://man.openbsd.org/tmux#list-panes
	lines, err := m.client.Command(ctx, "list-panes -s -t "+m.session+" -F '"+scanFormat+"'")
	res := scanResult{err: err}
	if err == nil {
		res.panes = parseScanLines(lines)
	}
	select {
	case m.scanCh <- res:
	case <-m.stopping:
	}
}

// parseScanLines parses list-panes output; malformed lines are skipped
// (external data — Power of Ten rule 7 wants validation, not assertions).
func parseScanLines(lines []string) []scannedPane {
	assert.Alwaysf(len(lines) <= maxPanes, "list-panes returned %d lines", len(lines))
	panes := make([]scannedPane, 0, len(lines))
	for _, line := range lines { // bounded: len asserted above
		if sp, ok := parseScanLine(line); ok {
			panes = append(panes, sp)
		}
	}
	return panes
}

// parseScanLine parses one space-separated scan line; the sixth field is the
// remainder, so paths with spaces stay whole.
func parseScanLine(line string) (scannedPane, bool) {
	fields := strings.SplitN(line, " ", scanFieldCount)
	if len(fields) != scanFieldCount || !strings.HasPrefix(fields[0], "%") {
		return scannedPane{}, false
	}
	pid, pidErr := strconv.Atoi(fields[1])
	width, widthErr := strconv.Atoi(fields[2])
	height, heightErr := strconv.Atoi(fields[3])
	if pidErr != nil || widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return scannedPane{}, false
	}
	sp := scannedPane{
		tmuxID: fields[0], pid: pid, width: width, height: height,
		command: fields[4], cwd: fields[5],
	}
	assert.Always(sp.tmuxID != "", "parsed pane has an id")
	assert.Always(sp.width > 0 && sp.height > 0, "parsed pane has a size")
	return sp, true
}

// startCheckpointCapture snapshots the pane's screen + scrollback off the
// hub goroutine; the hub stores it via handleCheckpoint.
func (m *Mirror) startCheckpointCapture(tmuxID, paneUUID string) {
	assert.Always(tmuxID != "", "checkpoint capture requires a tmux id")
	assert.Always(paneUUID != "", "checkpoint capture requires a pane uuid")
	captured := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
		defer cancel()
		lines, err := m.client.Command(ctx, "capture-pane -e -p -S - -t "+tmuxID)
		res := checkpointResult{err: err, t: captured, uuid: paneUUID, tmuxID: tmuxID}
		if err == nil {
			res.ansi = joinCaptureLines(lines)
		}
		select {
		case m.cpCh <- res:
		case <-m.stopping:
		}
	}()
}

// startSeedCapture fetches the pane's full scrollback (-S -) off the hub
// goroutine; the hub splices it via handleSeed.
func (m *Mirror) startSeedCapture(tmuxID, paneUUID string) {
	assert.Always(tmuxID != "", "seed capture requires a tmux id")
	assert.Always(paneUUID != "", "seed capture requires a pane uuid")
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
		defer cancel()
		lines, err := m.client.Command(ctx, "capture-pane -e -p -S - -t "+tmuxID)
		res := seedResult{err: err, uuid: paneUUID, tmuxID: tmuxID, start: start}
		if err == nil {
			res.scrollback = joinCaptureLines(lines)
		}
		select {
		case m.seedCh <- res:
		case <-m.stopping:
		}
	}()
}
