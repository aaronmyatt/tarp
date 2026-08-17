package control

import (
	"bytes"
	"testing"
)

func TestDecodeOctal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want []byte
	}{
		{"plain", "hello", []byte("hello")},
		{"control chars", `a\015\012b`, []byte("a\r\nb")},
		{"escape seq", `\033[1m`, []byte("\x1b[1m")},
		// tmux 3.7b emits backslash as \134 (see testdata transcript);
		// older dialects use \\ — both must decode.
		{"backslash octal", `a\134b`, []byte(`a\b`)},
		{"backslash pair", `a\\b`, []byte(`a\b`)},
		{"high byte passthrough", "caf\xc3\xa9", []byte("café")},
		{"max octal", `\377`, []byte{0xff}},
		{"nul", `\000`, []byte{0x00}},
		// Never drop bytes: malformed escapes stay literal.
		{"trailing backslash", `abc\`, []byte(`abc\`)},
		{"short escape", `a\03`, []byte(`a\03`)},
		{"non-octal digits", `a\089`, []byte(`a\089`)},
		{"empty", "", []byte{}},
	}
	for _, c := range cases {
		got := decodeOctal(c.in)
		if !bytes.Equal(got, c.want) {
			t.Errorf("%s: decodeOctal(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestHexKeyArgs(t *testing.T) {
	t.Parallel()
	got := hexKeyArgs([]byte("hi\r"))
	if got != "68 69 0d" {
		t.Errorf("hexKeyArgs(hi\\r) = %q, want %q", got, "68 69 0d")
	}
	if one := hexKeyArgs([]byte{0x00}); one != "00" {
		t.Errorf("hexKeyArgs(nul) = %q, want %q", one, "00")
	}
}
