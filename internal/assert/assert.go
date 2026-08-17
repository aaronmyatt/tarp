// Package assert is tarp's only sanctioned shared utility. It implements the
// assertion discipline required by the two style guides this codebase adheres
// to, and every slice (control, mirror, record, server, board) may import it.
//
// Style contract (enforced by review + this package, since no Go linter can):
//
//   - NASA "Power of Ten" rule 5: an average of at least two assertions per
//     function, side-effect free, checking conditions that should never occur
//     in a correct program.
//     Ref: https://spinroot.com/gerard/pdf/P10.pdf
//   - TigerStyle: assert both arguments and return values; assert the
//     negative space (what must NOT happen); split compound assertions.
//     Ref: https://github.com/tigerbeetle/tigerbeetle/blob/main/docs/TIGER_STYLE.md
//
// Crash-only semantics: unlike the NASA formulation (return an error to the
// caller), tarp follows TigerBeetle and PANICS on assertion failure. tarp is a
// mirror, not the owner of process truth — tmux keeps running, cast files are
// append-only and crash-safe (design §4.3), so the correct response to a
// violated invariant is to die loudly and restart, never to limp on with
// corrupted state. Panic in Go unwinds with a stack trace and a non-zero exit.
// Ref: https://go.dev/ref/spec#Handling_panics
//
// Related style rules this package cannot enforce, listed here because every
// slice author reads this file:
//
//   - No recursion, direct or indirect (Power of Ten rule 1). The call graph
//     must stay acyclic.
//   - Every loop with a variable trip count carries an explicit upper bound;
//     use a bounded `for i := 0; i < max; i++` with assert.Always on the exit
//     condition, never `for { }` (Power of Ten rule 2). The sole exception is
//     a deliberately non-terminating loop (a goroutine's run loop), which must
//     be commented as such.
//   - No dynamic allocation growth after initialization in hot paths:
//     preallocate slices/maps with known capacity (Power of Ten rule 3,
//     adapted for a GC'd language — the spirit is bounded, predictable memory).
package assert

import "fmt"

// Always panics with msg if cond is false. Use it to state an invariant that
// must hold at this point in every correct execution: argument preconditions,
// return-value postconditions, and loop invariants.
//
// The condition expression must be side-effect free (Power of Ten rule 5) so
// that an assertion can never change program behavior when it holds.
//
//	assert.Always(paneID != "", "pane id must be non-empty")
//	assert.Always(n <= maxLineBytes, "control line exceeds bound")
func Always(cond bool, msg string) {
	if !cond {
		// panic (not os.Exit) so deferred fsyncs and the stack trace run.
		// Ref: https://go.dev/blog/defer-panic-and-recover
		panic("assertion failed: " + msg)
	}
}

// Alwaysf is Always with fmt.Sprintf formatting for the failure message. The
// format arguments are only evaluated for the message on failure, but as with
// Always the condition itself must be side-effect free.
//
//	assert.Alwaysf(got == want, "splice order: got %d bytes, want %d", got, want)
func Alwaysf(cond bool, format string, args ...any) {
	if !cond {
		// fmt.Sprintf: https://pkg.go.dev/fmt#Sprintf
		panic("assertion failed: " + fmt.Sprintf(format, args...))
	}
}

// Never marks a statically unreachable branch: the default arm of a switch
// that already covers every valid case, or code after an exhaustive dispatch.
// Reaching it is by definition a bug, so it always panics.
//
//	switch kind {
//	case "live", "ghost", "baked":
//		...
//	default:
//		assert.Never("unknown pane status: " + kind)
//	}
func Never(msg string) {
	panic("unreachable: " + msg)
}
