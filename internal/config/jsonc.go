package config

import (
	"bytes"
	"io"
)

// stripLineComments removes `//` line comments from JSON, so the config file can
// be annotated. This is the one concession needed to use stdlib JSON instead of
// pulling in a YAML dependency. Comment markers inside string literals are left
// alone; block comments are deliberately not supported, to keep the scanner
// small enough to verify by reading it.
func stripLineComments(b []byte) []byte {
	out := make([]byte, 0, len(b))
	inString := false
	escaped := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(b) && b[i+1] == '/' {
			// Skip to end of line, preserving the newline so that JSON decode
			// errors still report usable line numbers.
			for i < len(b) && b[i] != '\n' {
				i++
			}
			if i < len(b) {
				out = append(out, '\n')
			}
			continue
		}
		out = append(out, c)
	}
	return out
}

func newTrimReader(b []byte) io.Reader { return bytes.NewReader(stripLineComments(b)) }
