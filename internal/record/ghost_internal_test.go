package record

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestGhostLifecycle(t *testing.T) {
	t.Parallel()
	store, openErr := Open(t.TempDir())
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	defer store.Close() //nolint:errcheck // test teardown

	pane := testPane("uuid-ghost")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	base := pane.Born

	// Output before the checkpoint (should NOT be in the tail) and after it
	// (should be). The checkpoint blob itself stands in for the early bytes.
	store.Output(pane.UUID, base.Add(500*time.Millisecond), []byte("early "))
	if err := store.Checkpoint(pane.UUID, base.Add(time.Second), []byte("SNAPSHOT-SCREEN ")); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	// A second checkpoint replaces the first (latest-only pruning).
	if err := store.Checkpoint(pane.UUID, base.Add(2*time.Second), []byte("FRESH-SCREEN ")); err != nil {
		t.Fatalf("Checkpoint 2: %v", err)
	}
	store.Output(pane.UUID, base.Add(5*time.Second), []byte("tail-bytes"))
	if err := store.PaneDied(pane.UUID, base.Add(6*time.Second)); err != nil {
		t.Fatalf("PaneDied: %v", err)
	}

	ghosts, err := store.Ghosts(t.Context())
	if err != nil {
		t.Fatalf("Ghosts: %v", err)
	}
	if len(ghosts) != 1 || ghosts[0].UUID != pane.UUID || ghosts[0].DiedAt == 0 {
		t.Fatalf("ghosts = %+v, want the one dead pane", ghosts)
	}
	if ghosts[0].Command != "zsh" || ghosts[0].TmuxID != "%0" {
		t.Errorf("ghost meta = %+v, want command/tmux id preserved", ghosts[0])
	}

	snap, err := store.DeathSnapshot(t.Context(), pane.UUID)
	if err != nil {
		t.Fatalf("DeathSnapshot: %v", err)
	}
	got := string(snap)
	if !strings.HasPrefix(got, "FRESH-SCREEN ") {
		t.Errorf("snapshot = %q, want it to start with the freshest checkpoint", got)
	}
	if strings.Contains(got, "SNAPSHOT-SCREEN") {
		t.Errorf("snapshot = %q contains the pruned older checkpoint", got)
	}
	if !strings.Contains(got, "tail-bytes") {
		t.Errorf("snapshot = %q missing the cast tail after the checkpoint", got)
	}
	if strings.Contains(got, "early") {
		t.Errorf("snapshot = %q contains pre-checkpoint output (the blob covers it)", got)
	}
}

func TestDeathSnapshotWithoutCheckpointReplaysCast(t *testing.T) {
	t.Parallel()
	store, openErr := Open(t.TempDir())
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	defer store.Close() //nolint:errcheck // test teardown

	pane := testPane("uuid-quickdeath")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	store.Output(pane.UUID, pane.Born.Add(10*time.Millisecond), []byte("short-lived output"))
	if err := store.PaneDied(pane.UUID, pane.Born.Add(time.Second)); err != nil {
		t.Fatalf("PaneDied: %v", err)
	}

	snap, err := store.DeathSnapshot(t.Context(), pane.UUID)
	if err != nil {
		t.Fatalf("DeathSnapshot: %v", err)
	}
	if !bytes.Contains(snap, []byte("short-lived output")) {
		t.Errorf("snapshot = %q, want whole-cast fallback", snap)
	}
}

func TestDeathSnapshotUnknownAndLiveGhosts(t *testing.T) {
	t.Parallel()
	store, openErr := Open(t.TempDir())
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	defer store.Close() //nolint:errcheck // test teardown

	if _, err := store.DeathSnapshot(t.Context(), "no-such-uuid"); !errors.Is(err, ErrNoGhost) {
		t.Errorf("DeathSnapshot(unknown) = %v, want ErrNoGhost", err)
	}

	// A living pane is not a ghost: no listing, no snapshot.
	pane := testPane("uuid-still-alive")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	if _, err := store.DeathSnapshot(t.Context(), pane.UUID); !errors.Is(err, ErrNoGhost) {
		t.Errorf("DeathSnapshot(alive) = %v, want ErrNoGhost", err)
	}
	ghosts, err := store.Ghosts(t.Context())
	if err != nil || len(ghosts) != 0 {
		t.Errorf("Ghosts with only living panes = (%v, %v), want empty", ghosts, err)
	}
}
