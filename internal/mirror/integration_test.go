//go:build integration

// Real-tmux integration for the M2 core claim: every pane auto-appears,
// every byte lands in a replayable cast, and pane death finalizes cleanly.
package mirror_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

// eventually polls cond with a bounded loop (Power of Ten rule 2).
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	const maxPolls = 400
	for range maxPolls {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestM2RecordingLifecycle(t *testing.T) {
	sock := fmt.Sprintf("tarp-m2-rec-%d", os.Getpid())
	session := "tarp-m2-rec"
	client, err := control.NewSession(session, control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer client.Close()
	dataDir := t.TempDir()
	store, err := record.Open(dataDir)
	if err != nil {
		t.Fatalf("record.Open: %v", err)
	}
	mir := mirror.New(client, store, session)
	mir.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer func() {
		_, _ = client.Command(ctx, "kill-server")
		mir.Stop()
		_ = store.Close()
	}()

	// Pane 1 auto-appears from the initial scan.
	eventually(t, "initial pane", func() bool {
		metas, err := mir.Panes(ctx)
		return err == nil && len(metas) == 1
	})

	// A split auto-appears via topology events -> rescan.
	if _, err := client.Command(ctx, "split-window -t "+session); err != nil {
		t.Fatalf("split-window: %v", err)
	}
	eventually(t, "second pane", func() bool {
		metas, err := mir.Panes(ctx)
		return err == nil && len(metas) == 2
	})
	metas, err := mir.Panes(ctx)
	if err != nil {
		t.Fatalf("Panes: %v", err)
	}

	// Type a marker into the first pane; its bytes must reach the cast.
	const marker = "tarp-m2-cast-marker"
	first := metas[0]
	if err := mir.SendKeys(ctx, first.TmuxID, []byte("echo "+marker+"\r")); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}

	// Kill the second pane; the mirror must bury it and finalize its cast.
	second := metas[1]
	if _, err := client.Command(ctx, "kill-pane -t "+second.TmuxID); err != nil {
		t.Fatalf("kill-pane: %v", err)
	}
	eventually(t, "pane death", func() bool {
		remaining, err := mir.Panes(ctx)
		return err == nil && len(remaining) == 1
	})

	// The marker reaches the first pane's cast (recorder path, not browser).
	// The 250 ms flush ticker makes the append-only file readable while the
	// pane is still live — reading mid-write is exactly the crash-safety
	// property the format promises.
	castPath := filepath.Join(dataDir, "casts", first.UUID+".cast")
	eventually(t, "marker in cast", func() bool {
		cast, err := record.ReadCast(castPath)
		if err != nil {
			return false
		}
		var replay strings.Builder
		for _, ev := range cast.Events {
			replay.WriteString(ev.Data)
		}
		return strings.Contains(replay.String(), marker)
	})

	// The dead pane's cast parses too, and the catalog agrees on the death.
	if _, err := record.ReadCast(filepath.Join(dataDir, "casts", second.UUID+".cast")); err != nil {
		t.Errorf("ReadCast(second): %v", err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "tarp.db"))
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	defer db.Close() //nolint:errcheck // test teardown
	var total, died int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(died_at) FROM panes`).Scan(&total, &died); err != nil {
		t.Fatalf("query panes: %v", err)
	}
	if total != 2 || died != 1 {
		t.Errorf("catalog = %d panes, %d died; want 2, 1", total, died)
	}
}
