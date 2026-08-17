package assert_test

import (
	"strings"
	"testing"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// mustPanic runs fn and returns the recovered panic message, failing the test
// if fn returns normally. Recover only works inside a deferred function.
// Ref: https://go.dev/ref/spec#Handling_panics
func mustPanic(t *testing.T, fn func()) string {
	t.Helper()
	var msg string
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected panic, got normal return")
			}
			s, ok := r.(string)
			if !ok {
				t.Fatalf("panic value is %T, want string", r)
			}
			msg = s
		}()
		fn()
	}()
	return msg
}

func TestAlwaysHoldsIsSilent(t *testing.T) {
	t.Parallel()
	assert.Always(true, "must not fire")
	assert.Alwaysf(1+1 == 2, "must not fire: %d", 2)
}

func TestAlwaysViolatedPanics(t *testing.T) {
	t.Parallel()
	msg := mustPanic(t, func() { assert.Always(false, "pane id empty") })
	if !strings.Contains(msg, "pane id empty") {
		t.Errorf("panic message %q missing assertion text", msg)
	}
}

func TestAlwaysfFormatsMessage(t *testing.T) {
	t.Parallel()
	msg := mustPanic(t, func() { assert.Alwaysf(false, "got %d, want %d", 3, 5) })
	if !strings.Contains(msg, "got 3, want 5") {
		t.Errorf("panic message %q missing formatted text", msg)
	}
}

func TestNeverAlwaysPanics(t *testing.T) {
	t.Parallel()
	msg := mustPanic(t, func() { assert.Never("unknown status") })
	if !strings.Contains(msg, "unreachable: unknown status") {
		t.Errorf("panic message %q missing unreachable text", msg)
	}
}
