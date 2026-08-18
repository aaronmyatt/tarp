//go:build integration

// Real-tmux integration: the full M2 stack — control client, mirror,
// recorder, daemon, WS — on an isolated tmux server (-L, -f /dev/null).
package server_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/board"
	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
	"github.com/aaronmyatt/tarp/internal/server"
)

// maxWSFrames bounds the frame-consuming loop (Power of Ten rule 2).
const maxWSFrames = 10000

// stack is the assembled daemon minus main().
type stack struct {
	client *control.Client
	store  *record.Store
	mir    *mirror.Mirror
	srv    *server.Server
}

func startStack(t *testing.T, name string) *stack {
	t.Helper()
	sock := fmt.Sprintf("%s-%d", name, os.Getpid())
	client, err := control.NewSession(name, control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	store, err := record.Open(t.TempDir())
	if err != nil {
		t.Fatalf("record.Open: %v", err)
	}
	mir := mirror.New(client, store, name)
	mir.Start()
	boards, err := board.Open(t.TempDir())
	if err != nil {
		t.Fatalf("board.Open: %v", err)
	}
	srv := server.New(server.Deps{
		Panes: mir, Ghosts: store, Search: store, Board: boards, UI: os.DirFS(t.TempDir()),
	})
	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = client.Command(ctx, "kill-server")
		mir.Stop()
		_ = store.Close()
		_ = client.Close()
	})
	return &stack{client: client, store: store, mir: mir, srv: srv}
}

func TestM2EndToEnd(t *testing.T) {
	st := startStack(t, "tarp-m2")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	serveCtx, stopServe := context.WithCancel(ctx)
	defer stopServe()
	serveDone := make(chan error, 1)
	go func() { serveDone <- st.srv.Serve(serveCtx) }()

	// The mirror discovers the initial pane on its own scan.
	var paneID string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && paneID == "" { // bounded poll
		metas, err := st.mir.Panes(ctx)
		if err == nil && len(metas) == 1 {
			paneID = metas[0].TmuxID
		}
		time.Sleep(50 * time.Millisecond)
	}
	if paneID == "" {
		t.Fatal("mirror never discovered the initial pane")
	}

	conn, handshake, err := websocket.Dial(ctx, "ws://"+st.srv.Addr()+"/ws/pane/"+paneID[1:], nil)
	if handshake != nil && handshake.Body != nil {
		_ = handshake.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // test teardown

	const marker = "tarp-m2-e2e-marker"
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("echo "+marker+"\r")); err != nil {
		t.Fatalf("write keystrokes: %v", err)
	}
	var seen bytes.Buffer
	found := false
	for i := 0; i < maxWSFrames && !found; i++ {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read after %d bytes (%q): %v", seen.Len(), seen.String(), err)
		}
		seen.Write(data)
		found = bytes.Contains(seen.Bytes(), []byte(marker))
	}
	if !found {
		t.Fatalf("marker never arrived; saw %q", seen.String())
	}

	stopServe()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Errorf("Serve returned %v, want nil after graceful shutdown", err)
		}
	case <-ctx.Done():
		t.Error("Serve did not return after shutdown")
	}
}

func TestListenRefusesNonLoopback(t *testing.T) {
	st := startStack(t, "tarp-m2-bind")
	if err := st.srv.Listen("0.0.0.0:0"); err == nil {
		t.Fatal("Listen(0.0.0.0) succeeded — this socket types into shells")
	}
}
