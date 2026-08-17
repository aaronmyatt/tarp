//go:build integration

// Integration tests spawn a REAL tmux on an isolated socket (-L) with
// -f /dev/null, so they never touch the developer's own sessions or config
// (design §4.1 testing, §11 CI). Convention: every test needing a live tmux
// lives behind this build tag; run them with
//
//	go test -race -tags integration ./...
package control_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aaronmyatt/tarp/internal/control"
)

// maxRoundTripEvents bounds the event-consuming loop (Power of Ten rule 2):
// a shell prompt plus one echoed command is nowhere near this many writes.
const maxRoundTripEvents = 10000

func TestRealTmuxRoundTrip(t *testing.T) {
	sock := fmt.Sprintf("tarp-it-%d", os.Getpid())
	client, err := control.NewSession("tarp-it", control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// kill-server tears down the whole isolated -L server, sessions and all.
	// Ref: https://man.openbsd.org/tmux#kill-server
	defer func() { _, _ = client.Command(ctx, "kill-server") }()

	panes, err := client.Command(ctx, "list-panes -t tarp-it -F '#{pane_id}'")
	if err != nil {
		t.Fatalf("list-panes: %v", err)
	}
	if len(panes) != 1 || !strings.HasPrefix(panes[0], "%") {
		t.Fatalf("list-panes reply = %q, want one %%-prefixed pane id", panes)
	}

	const marker = "tarp-integration-marker"
	if err := client.SendKeys(ctx, panes[0], []byte("echo "+marker+"\r")); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}

	// The pty echoes typed bytes back — often one %output per byte — so the
	// marker must be searched in the accumulated stream, not per event.
	var seen bytes.Buffer
	for i := 0; i < maxRoundTripEvents; i++ {
		select {
		case ev, open := <-client.Events():
			if !open {
				t.Fatal("events closed before marker came back")
			}
			if ev.Kind == control.EventOutput && ev.PaneID == panes[0] {
				seen.Write(ev.Data)
				if bytes.Contains(seen.Bytes(), []byte(marker)) {
					return // round trip proven: keys in via mux, bytes out via %output
				}
			}
		case <-ctx.Done():
			t.Fatalf("marker never echoed; saw %d bytes: %q", seen.Len(), seen.String())
		}
	}
	t.Fatalf("marker not seen within %d events", maxRoundTripEvents)
}

func TestRealTmuxAttachFailure(t *testing.T) {
	sock := fmt.Sprintf("tarp-it-nosuch-%d", os.Getpid())
	// attach-session (unlike new-session -A) must refuse a missing session
	// and surface tmux's own message through the greeting %error block.
	client, err := control.Attach("no-such-session", control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err == nil {
		_ = client.Close()
		t.Fatal("Attach to a missing session succeeded, want error")
	}
}

func TestRealTmuxServerExitClosesClient(t *testing.T) {
	sock := fmt.Sprintf("tarp-it-exit-%d", os.Getpid())
	client, err := control.NewSession("tarp-exit", control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, _ = client.Command(ctx, "kill-server") // the reply may race the server's death
	select {
	case <-client.Done():
	case <-ctx.Done():
		t.Fatal("Done not closed after kill-server")
	}
	if _, err := client.Command(ctx, "list-panes"); err == nil {
		t.Error("Command after Done succeeded, want error")
	}
}
