//go:build integration

// Real-tmux integration for M3's core claim: a pane that dies leaves a ghost
// whose death snapshot still shows what was on its screen.
package mirror_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

// checkpointWait is comfortably longer than the mirror's debounced
// checkpointSilence plus one sweep tick, so a quiet pane is certain to have
// been captured before we kill it.
const checkpointWait = 5 * time.Second

func TestM3GhostSnapshot(t *testing.T) {
	sock := fmt.Sprintf("tarp-m3-%d", os.Getpid())
	session := "tarp-m3"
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	defer func() {
		_, _ = client.Command(ctx, "kill-server")
		mir.Stop()
		_ = store.Close()
	}()

	eventually(t, "initial pane", func() bool {
		metas, err := mir.Panes(ctx)
		return err == nil && len(metas) == 1
	})
	original, err := mir.Panes(ctx)
	if err != nil {
		t.Fatalf("Panes: %v", err)
	}

	// Split off a second pane: the victim.
	if _, err := client.Command(ctx, "split-window -t "+session); err != nil {
		t.Fatalf("split-window: %v", err)
	}
	var victim mirror.PaneMeta
	eventually(t, "victim pane registered", func() bool {
		metas, err := mir.Panes(ctx)
		if err != nil || len(metas) != 2 {
			return false
		}
		for _, m := range metas {
			if m.TmuxID != original[0].TmuxID {
				victim = m
			}
		}
		return victim.UUID != ""
	})

	// Put a distinctive marker on the victim's screen and confirm tmux
	// echoed it into the cast...
	const marker = "tarp-M3-ghost-marker"
	if err := mir.SendKeys(ctx, victim.TmuxID, []byte("echo "+marker+"\r")); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	castPath := filepath.Join(dataDir, "casts", victim.UUID+".cast")
	eventually(t, "marker echoed into the cast", func() bool {
		return castContains(castPath, marker)
	})
	// ...then let it fall silent so undertaker mode checkpoints the screen.
	time.Sleep(checkpointWait)

	if _, err := client.Command(ctx, "kill-pane -t "+victim.TmuxID); err != nil {
		t.Fatalf("kill-pane: %v", err)
	}
	eventually(t, "pane buried", func() bool {
		metas, err := mir.Panes(ctx)
		return err == nil && len(metas) == 1
	})

	// The ghost is listed with its metadata intact...
	ghosts, err := store.Ghosts(ctx)
	if err != nil {
		t.Fatalf("Ghosts: %v", err)
	}
	if len(ghosts) != 1 || ghosts[0].UUID != victim.UUID {
		t.Fatalf("ghosts = %+v, want just the killed pane %s", ghosts, victim.UUID)
	}
	if ghosts[0].DiedAt < ghosts[0].FirstSeen {
		t.Errorf("ghost died_at %d precedes first_seen %d", ghosts[0].DiedAt, ghosts[0].FirstSeen)
	}
	// ...and its death snapshot still shows what was on screen.
	snapshot, err := store.DeathSnapshot(ctx, victim.UUID)
	if err != nil {
		t.Fatalf("DeathSnapshot: %v", err)
	}
	if !strings.Contains(string(snapshot), marker) {
		t.Errorf("death snapshot (%d bytes) lacks the marker that was on screen", len(snapshot))
	}
	// The surviving pane is not a ghost.
	if _, err := store.DeathSnapshot(ctx, original[0].UUID); err == nil {
		t.Error("DeathSnapshot succeeded for a living pane")
	}
}

// castContains reports whether a cast's replayed output holds want.
func castContains(castPath, want string) bool {
	cast, err := record.ReadCast(castPath)
	if err != nil {
		return false
	}
	var replay strings.Builder
	for _, ev := range cast.Events {
		replay.WriteString(ev.Data)
	}
	return strings.Contains(replay.String(), want)
}
