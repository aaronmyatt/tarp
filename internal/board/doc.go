// Package board owns the Excalidraw scene (design §4.5).
//
// Slice boundary: the only package that reads or writes .excalidraw files.
// The scene is plain JSON on disk (git-diffable, openable in vanilla
// Excalidraw); the canvas-to-tmux binding is one field, each embeddable
// element's customData = {"tarp": {"paneId", "uuid", "status"}}. Writes are
// atomic (temp + fsync + rename), so an interrupted autosave can never
// truncate an existing board.
//
// The scene is treated as opaque JSON — Excalidraw's schema stays
// Excalidraw's problem — with one exception: Bake reaches in to convert a
// ghost's embeddable into a native text element, mutating it in place so its
// id, geometry, and group memberships (and therefore any anchored
// annotations) survive.
//
// Ref: https://docs.excalidraw.com/docs/codebase/json-schema
package board
