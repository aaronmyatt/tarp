// Package board owns the Excalidraw scene (design §4.5).
//
// Slice boundary: the only package that reads or writes .excalidraw files.
// The scene is plain JSON on disk (git-diffable, openable in vanilla
// Excalidraw); the canvas-to-tmux binding is one field, each embeddable
// element's customData = {"tarp": {"paneId", "castId", "status"}}. New panes
// get an element auto-placed; tarp never moves an element the user has
// touched. Writes are atomic (temp file + rename).
//
// Ref: https://docs.excalidraw.com/docs/codebase/json-schema
package board
