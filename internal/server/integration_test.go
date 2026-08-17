//go:build integration

// Real-tmux integration: the full M1 path — daemon, WS, command mux, pty and
// back — on an isolated tmux server (-L, -f /dev/null). Same convention as
// internal/control: everything needing live tmux sits behind this build tag.
package server_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/server"
)

// maxWSFrames bounds the frame-consuming loop (Power of Ten rule 2).
const maxWSFrames = 10000

func TestM1EndToEnd(t *testing.T) {
	sock := fmt.Sprintf("tarp-m1-%d", os.Getpid())
	client, err := control.NewSession("tarp-m1", control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	defer func() { _, _ = client.Command(ctx, "kill-server") }()

	srv := server.New(client, "tarp-m1", os.DirFS(t.TempDir()))
	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveCtx, stopServe := context.WithCancel(ctx)
	defer stopServe()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(serveCtx) }()

	conn, _, err := websocket.Dial(ctx, "ws://"+srv.Addr()+"/ws/pane/0", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // test teardown

	const marker = "tarp-m1-e2e-marker"
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("echo "+marker+"\r")); err != nil {
		t.Fatalf("write keystrokes: %v", err)
	}

	// The pty echoes per-byte; accumulate frames until the marker appears.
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
	sock := fmt.Sprintf("tarp-m1-bind-%d", os.Getpid())
	client, err := control.NewSession("tarp-m1-bind", control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer func() { _, _ = client.Command(ctx, "kill-server") }()

	srv := server.New(client, "tarp-m1-bind", os.DirFS(t.TempDir()))
	if err := srv.Listen("0.0.0.0:0"); err == nil {
		t.Fatal("Listen(0.0.0.0) succeeded — this socket types into shells")
	}
}
