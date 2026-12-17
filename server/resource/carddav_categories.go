package resource

import (
	"bufio"
	"io"
	"net/http"
	"strings"

	"github.com/emersion/go-vcard"
)

type cardDAVCategoryReader struct {
	input  *bufio.Reader
	output strings.Reader
	err    error
}

type cardDAVCategoryBody struct {
	io.Reader
	io.Closer
}

// NormalizeCardDAVPut preserves category boundaries before the DAV handler
// decodes the vCard. The body still closes the original request stream.
func NormalizeCardDAVPut(r *http.Request) {
	if r.Body != nil {
		r.Body = cardDAVCategoryBody{Reader: normalizeCardDAVCategories(r.Body), Closer: r.Body}
		r.ContentLength = -1
	}
}

func normalizeCardDAVCategories(source io.Reader) io.Reader {
	return &cardDAVCategoryReader{input: bufio.NewReader(source)}
}

func (r *cardDAVCategoryReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.output.Len() == 0 && r.err == nil {
		r.readContentLine()
	}
	if r.output.Len() == 0 {
		return 0, r.err
	}
	return r.output.Read(p)
}

func (r *cardDAVCategoryReader) readContentLine() {
	first, err := r.input.ReadString('\n')
	raw := first
	line := strings.TrimRight(first, "\r\n")
	var unfolded, original strings.Builder
	for err == nil {
		next, peekErr := r.input.Peek(1)
		if peekErr != nil {
			err = peekErr
			break
		}
		if next[0] != ' ' && next[0] != '\t' {
			break
		}
		if original.Len() == 0 {
			original.WriteString(raw)
			unfolded.WriteString(line)
		}
		var folded string
		folded, err = r.input.ReadString('\n')
		original.WriteString(folded)
		unfolded.WriteString(strings.TrimRight(folded[1:], "\r\n"))
	}
	if original.Len() != 0 {
		raw, line = original.String(), unfolded.String()
	}
	r.err = err
	if split := splitCardDAVCategoryLine(line); split != "" {
		raw = split
	}
	r.output.Reset(raw)
}

// go-vcard decodes both sorts of commas into the same string. Emit a
// property per list item before decoding, preserving each item's escapes.
func splitCardDAVCategoryLine(line string) string {
	end := strings.IndexAny(line, ";:")
	if end < 0 {
		return ""
	}
	property := line[:end]
	if _, name, grouped := strings.Cut(property, "."); grouped {
		property = name
	}
	if !strings.EqualFold(property, vcard.FieldCategories) {
		return ""
	}
	quoted := false
	for i := end; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case ':':
			if !quoted {
				return expandCardDAVCategoryValues(line[:i+1], line[i+1:])
			}
		}
	}
	return ""
}

func expandCardDAVCategoryValues(prefix, values string) string {
	var result strings.Builder
	start := 0
	for i := 0; i < len(values); i++ {
		switch values[i] {
		case '\\':
			i++
		case ',':
			result.WriteString(prefix)
			result.WriteString(values[start:i])
			result.WriteString("\r\n")
			start = i + 1
		}
	}
	if start == 0 {
		return ""
	}
	result.WriteString(prefix)
	result.WriteString(values[start:])
	result.WriteString("\r\n")
	return result.String()
}
