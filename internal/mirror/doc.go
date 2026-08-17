// Package mirror is the state hub (design §4.2).
//
// Slice boundary: the single owner of pane state (concurrency rule 2). A hub
// goroutine owns map[PaneID]*Pane; all mutation flows through its channel and
// there is no shared-memory locking anywhere else. It performs gap-free
// seeding (subscribe first, capture-pane second, splice), death detection by
// diffing list-panes against the registry, and periodic checkpoints
// ("undertaker mode"). It emits pane lifecycle events consumed by both the
// record and server slices.
package mirror
