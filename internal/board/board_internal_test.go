package board

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// num reads a JSON number field, failing the test if it is missing or of
// another type — a checked stand-in for a bare type assertion.
func num(t *testing.T, element map[string]any, field string) float64 {
	t.Helper()
	v, ok := element[field].(float64)
	if !ok {
		t.Fatalf("element field %q = %v (%T), want a number", field, element[field], element[field])
	}
	return v
}

// object reads a nested JSON object field.
func object(t *testing.T, element map[string]any, field string) map[string]any {
	t.Helper()
	v, ok := element[field].(map[string]any)
	if !ok {
		t.Fatalf("element field %q = %v (%T), want an object", field, element[field], element[field])
	}
	return v
}

// sceneWith builds a minimal scene holding one tarp embeddable.
func sceneWith(paneUUID string) []byte {
	return []byte(`{"type":"excalidraw","version":2,"source":"tarp","elements":[
		{"id":"el1","type":"embeddable","x":10,"y":20,"width":100,"height":50,
		 "version":7,"link":"tarp://pane/5","groupIds":["g1"],
		 "customData":{"tarp":{"paneId":"%5","uuid":"` + paneUUID + `","status":"ghost","width":80,"height":24}}},
		{"id":"el2","type":"rectangle","x":0,"y":0,"width":5,"height":5}
	]}`)
}

func TestSaveLoadRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	if _, err := store.Load("main"); !errors.Is(err, ErrNoBoard) {
		t.Errorf("Load(missing) = %v, want ErrNoBoard", err)
	}
	scene := sceneWith("uuid-1")
	if err := store.Save("main", scene); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, loadErr := store.Load("main")
	if loadErr != nil {
		t.Fatalf("Load: %v", loadErr)
	}
	if string(got) != string(scene) {
		t.Errorf("round trip changed the scene:\n got %s\nwant %s", got, scene)
	}
	// A board is a plain file in boards/, per design §6.
	if _, statErr := os.Stat(filepath.Join(dir, "boards", "main.excalidraw")); statErr != nil {
		t.Errorf("scene is not on disk where the CLI expects it: %v", statErr)
	}
	// Saving again replaces atomically and leaves no temp files behind.
	if err := store.Save("main", sceneWith("uuid-2")); err != nil {
		t.Fatalf("Save again: %v", err)
	}
	entries, readErr := os.ReadDir(filepath.Join(dir, "boards"))
	if readErr != nil {
		t.Fatalf("ReadDir: %v", readErr)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("boards dir holds %v, want just the scene", names)
	}
}

func TestSessionNamesAreContained(t *testing.T) {
	t.Parallel()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Traversal attempts must encode, not escape.
	for _, session := range []string{"../../etc/passwd", "a/b", `x\y`, "my project", "sess:1"} {
		path, err := store.Path(session)
		if err != nil {
			continue // rejecting outright is also fine
		}
		if filepath.Dir(path) != store.dir {
			t.Errorf("Path(%q) = %q, which escapes %q", session, path, store.dir)
		}
	}
	for _, bad := range []string{"", ".", "..", strings.Repeat("x", 300)} {
		if _, err := store.Path(bad); !errors.Is(err, ErrBadSession) {
			t.Errorf("Path(%q) = %v, want ErrBadSession", bad, err)
		}
	}
	// Distinct sessions must not collide on disk.
	a, _ := store.Path("my project")
	b, _ := store.Path("my-project")
	if a == b {
		t.Errorf("distinct sessions share a path: %q", a)
	}
}

func TestSaveRejectsNonScenes(t *testing.T) {
	t.Parallel()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	bad := [][]byte{
		nil,
		[]byte("not json"),
		[]byte(`[1,2,3]`),
		[]byte(`{"version":2}`),
		[]byte(`{"elements":"nope"}`),
	}
	for _, scene := range bad {
		if err := store.Save("main", scene); !errors.Is(err, ErrBadScene) {
			t.Errorf("Save(%q) = %v, want ErrBadScene", scene, err)
		}
	}
}

func TestBakeConvertsEmbeddableToText(t *testing.T) {
	t.Parallel()
	store, openErr := Open(t.TempDir())
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	if err := store.Save("main", sceneWith("uuid-bake")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Bake("main", "uuid-bake", "final screen\nsecond line"); err != nil {
		t.Fatalf("Bake: %v", err)
	}

	raw, loadErr := store.Load("main")
	if loadErr != nil {
		t.Fatalf("Load: %v", loadErr)
	}
	var doc struct {
		Elements []map[string]any `json:"elements"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal baked scene: %v", err)
	}
	if len(doc.Elements) != 2 {
		t.Fatalf("baked scene has %d elements, want 2", len(doc.Elements))
	}
	el := doc.Elements[0]
	if el["type"] != "text" {
		t.Errorf("baked element type = %v, want text", el["type"])
	}
	if el["text"] != "final screen\nsecond line" {
		t.Errorf("baked text = %v", el["text"])
	}
	if _, hasLink := el["link"]; hasLink {
		t.Error("baked element kept its tarp:// link")
	}
	// Identity and geometry survive so anchored annotations still point here.
	if el["id"] != "el1" || num(t, el, "x") != 10 || num(t, el, "width") != 100 {
		t.Errorf("bake disturbed identity/geometry: %v", el)
	}
	if num(t, el, "version") != 8 {
		t.Errorf("baked version = %v, want 8", el["version"])
	}
	if num(t, el, "fontFamily") != bakedFontFamily {
		t.Errorf("baked fontFamily = %v, want monospace (%d)", el["fontFamily"], bakedFontFamily)
	}
	custom := object(t, object(t, el, "customData"), "tarp")
	if custom["status"] != "baked" {
		t.Errorf("baked status = %v, want baked", custom["status"])
	}
	if custom["uuid"] != "uuid-bake" {
		t.Errorf("bake lost the pane binding: %v", custom)
	}
	// The untouched element is still there, unchanged.
	if doc.Elements[1]["type"] != "rectangle" {
		t.Errorf("bake disturbed an unrelated element: %v", doc.Elements[1])
	}
}

func TestBakeErrors(t *testing.T) {
	t.Parallel()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Bake("nosuch", "uuid-1", "x"); !errors.Is(err, ErrNoBoard) {
		t.Errorf("Bake without a board = %v, want ErrNoBoard", err)
	}
	if err := store.Save("main", sceneWith("uuid-1")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Bake("main", "uuid-absent", "x"); !errors.Is(err, ErrNoElement) {
		t.Errorf("Bake unknown pane = %v, want ErrNoElement", err)
	}
}
