package control

import (
	"fmt"
	"strings"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// maxSendKeysChunk is the most bytes SendKeys packs into one `send-keys -H`
// command; longer writes are split. Keeps every command line short and every
// encode loop trivially bounded (Power of Ten rule 2).
const maxSendKeysChunk = 128

// byteMask bounds a decoded octal escape to one byte (\000..\377).
const byteMask = 0xff

// decodeOctal reverses tmux's control-mode escaping of %output data: control
// bytes and backslash arrive as three-digit octal escapes (\015, \033, \134).
// High (UTF-8) bytes pass through raw — both facts verified against tmux
// 3.7b in testdata/tmux-3.7b-session.txt. `\\` is also accepted for older
// dialects. Malformed escapes are kept literally: this decoder never drops a
// byte, because the recorder downstream must never lose bytes (design §4.3).
// Ref: https://man.openbsd.org/tmux#CONTROL_MODE
func decodeOctal(s string) []byte {
	out := make([]byte, 0, len(s))
	n := len(s)
	// Bounded: i strictly advances by 1, 2, or 4 each pass, up to n.
	for i := 0; i < n; {
		c := s[i]
		if c != '\\' {
			out = append(out, c)
			i++
			continue
		}
		if i+1 < n && s[i+1] == '\\' {
			out = append(out, '\\')
			i += 2
			continue
		}
		if i+3 < n && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			v := int(s[i+1]-'0')<<6 | int(s[i+2]-'0')<<3 | int(s[i+3]-'0')
			assert.Alwaysf(v >= 0 && v <= byteMask, "octal escape out of byte range: %d", v)
			out = append(out, byte(v&byteMask)) // mask proves to gosec what the assert states
			i += 4
			continue
		}
		// Trailing or malformed escape: keep the backslash literally.
		out = append(out, c)
		i++
	}
	assert.Always(len(out) <= len(s), "decoding never expands the payload")
	return out
}

// isOctal reports whether c is an ASCII octal digit.
func isOctal(c byte) bool {
	return c >= '0' && c <= '7'
}

// hexKeyArgs renders data as the space-separated hex byte arguments of
// `send-keys -H`. Hex mode sidesteps every tmux quoting and key-name hazard:
// the bytes land on the pane's pty verbatim (design §4.1).
// Ref: https://man.openbsd.org/tmux#send-keys
func hexKeyArgs(data []byte) string {
	assert.Always(len(data) > 0, "hexKeyArgs requires at least one byte")
	assert.Alwaysf(len(data) <= maxSendKeysChunk, "chunk too large: %d", len(data))
	var b strings.Builder
	b.Grow(len(data) * len("xx "))
	// Bounded by len(data) <= maxSendKeysChunk (asserted above).
	for i := range data {
		if i > 0 {
			b.WriteByte(' ')
		}
		// %02x: https://pkg.go.dev/fmt#hdr-Printing
		_, _ = fmt.Fprintf(&b, "%02x", data[i]) // Builder writes cannot fail
	}
	return b.String()
}
