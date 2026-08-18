//go:build integration

// Real-tmux integration for M4's sleeper feature: something typed into a pane
// becomes findable with `tarp grep`, and the hit points at the right moment
// in the right cast.
package record_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

func TestM4SearchFindsRealOutput(t *testing.T) {
	sock := fmt.Sprintf("tarp-m4-%d", os.Getpid())
	session := "tarp-m4"
	client, err := control.NewSession(session, control.Options{SocketName: sock, ConfigFile: "/dev/null"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer client.Close()
	dir := t.TempDir()
	store, err := record.Open(dir)
	if err != nil {
		t.Fatalf("record.Open: %v", err)
	}
	mir := mirror.New(client, store, session)
	mir.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	defer func() { _, _ = client.Command(ctx, "kill-server") }()

	var pane mirror.PaneMeta
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && pane.UUID == "" { // bounded poll
		metas, err := mir.Panes(ctx)
		if err == nil && len(metas) == 1 {
			pane = metas[0]
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pane.UUID == "" {
		t.Fatal("mirror never discovered the pane")
	}

	// Print a needle, then enough lines to push a chunk past the FTS target.
	const needle = "tarp-M4-needle-ECONNRESET"
	script := "echo " + needle + "; for i in $(seq 1 200); do echo filler line number $i; done\r"
	if err := mir.SendKeys(ctx, pane.TmuxID, []byte(script)); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	time.Sleep(3 * time.Second) // let the output land and the chunker cut

	// Stopping in rule-5 order flushes casts and drains the indexer.
	mir.Stop()
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	reopened, err := record.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close() //nolint:errcheck // test teardown

	hits, err := reopened.Search(ctx, needle, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("the needle was typed into a real pane but never indexed")
	}
	hit := hits[0]
	if hit.PaneUUID != pane.UUID {
		t.Errorf("hit pane = %s, want %s", hit.PaneUUID, pane.UUID)
	}
	if !strings.Contains(hit.Snippet, "tarp-M4-needle") {
		t.Errorf("snippet %q lacks the needle", hit.Snippet)
	}
	if strings.Contains(hit.Snippet, "\x1b") {
		t.Errorf("snippet %q still holds escape sequences", hit.Snippet)
	}
	if hit.TStart < 0 || hit.TEnd < hit.TStart {
		t.Errorf("hit window %v..%v is not a sane interval", hit.TStart, hit.TEnd)
	}

	// The hit's cast offset must land inside the recorded cast.
	detail, err := reopened.Lookup(ctx, hit.PaneUUID)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	cast, err := record.ReadCast(reopened.CastPath(detail))
	if err != nil {
		t.Fatalf("ReadCast: %v", err)
	}
	if len(cast.Events) == 0 {
		t.Fatal("cast has no events")
	}
	last := cast.Events[len(cast.Events)-1].Elapsed
	if hit.TStart > last+1 {
		t.Errorf("hit at +%.1fs is past the end of a %.1fs cast", hit.TStart, last)
	}
}
