package board

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// bakedFontFamily is Excalidraw's monospace family id (3 = code), the
	// only sane choice for terminal text.
	// Ref: https://docs.excalidraw.com/docs/codebase/json-schema
	bakedFontFamily = 3
	// bakedFontSize keeps a baked screen legible without dwarfing the board.
	bakedFontSize = 12
	// bakedLineHeight is Excalidraw's unitless line height for text.
	bakedLineHeight = 1.25
	// maxSceneElements bounds the element walk (Power of Ten rule 2).
	maxSceneElements = 100000
)

// ErrNoElement means the scene has no tarp element bound to that pane.
var ErrNoElement = errors.New("board: no element for pane")

// Bake converts a ghost's embeddable into a native Excalidraw text element
// holding its final screen (design §5): the drawing becomes permanent and
// portable — openable in vanilla Excalidraw, with no tarp in the loop — while
// the cast stays on disk, so nothing is actually lost.
//
// The element is mutated in place rather than replaced: its id, geometry, and
// group memberships survive, so arrows and notes anchored to it keep pointing
// at the right thing.
func (s *Store) Bake(session, paneUUID, text string) error {
	assert.Always(paneUUID != "", "bake requires a pane uuid")
	assert.Always(s.dir != "", "store knows its boards dir")
	scene, err := s.Load(session)
	if err != nil {
		return err
	}
	baked, err := bakeScene(scene, paneUUID, text)
	if err != nil {
		return err
	}
	return s.Save(session, baked)
}

// bakeScene rewrites one element of a scene document. It round-trips the
// scene as generic JSON so unknown Excalidraw fields (present and future)
// survive untouched.
func bakeScene(scene []byte, paneUUID, text string) ([]byte, error) {
	assert.Always(len(scene) > 0, "bake requires a scene")
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(scene, &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadScene, err)
	}
	var elements []map[string]any
	if err := json.Unmarshal(doc["elements"], &elements); err != nil {
		return nil, fmt.Errorf("%w: elements: %w", ErrBadScene, err)
	}
	assert.Alwaysf(len(elements) <= maxSceneElements, "scene has %d elements", len(elements))

	baked := false
	for _, element := range elements { // bounded by maxSceneElements (asserted)
		if !boundToPane(element, paneUUID) {
			continue
		}
		bakeElement(element, text)
		baked = true
	}
	if !baked {
		return nil, fmt.Errorf("%w: %s", ErrNoElement, paneUUID)
	}
	rewritten, err := json.Marshal(elements)
	if err != nil {
		return nil, fmt.Errorf("board: marshal elements: %w", err)
	}
	doc["elements"] = rewritten
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("board: marshal scene: %w", err)
	}
	return out, nil
}

// boundToPane reports whether an element carries tarp's binding for paneUUID.
// customData is user-editable scene state, so every step is checked.
func boundToPane(element map[string]any, paneUUID string) bool {
	assert.Always(paneUUID != "", "binding check requires a uuid")
	custom, ok := element["customData"].(map[string]any)
	if !ok {
		return false
	}
	tarp, ok := custom["tarp"].(map[string]any)
	if !ok {
		return false
	}
	uuid, ok := tarp["uuid"].(string)
	return ok && uuid == paneUUID
}

// bakeElement turns one embeddable into a monospace text element.
func bakeElement(element map[string]any, text string) {
	assert.Always(element != nil, "bake requires an element")
	element["type"] = "text"
	element["text"] = text
	element["originalText"] = text
	element["fontSize"] = bakedFontSize
	element["fontFamily"] = bakedFontFamily
	element["textAlign"] = "left"
	element["verticalAlign"] = "top"
	element["lineHeight"] = bakedLineHeight
	element["containerId"] = nil
	// The tarp:// link only means anything to tarp's own renderEmbeddable;
	// a baked element must stand on its own in vanilla Excalidraw.
	delete(element, "link")
	// version participates in Excalidraw's reconciliation: bumping it marks
	// this as the newer copy of the element.
	if version, ok := element["version"].(float64); ok {
		element["version"] = version + 1
	}
	if custom, ok := element["customData"].(map[string]any); ok {
		if tarp, ok := custom["tarp"].(map[string]any); ok {
			tarp["status"] = "baked"
		}
	}
}
