package upnp

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	r "github.com/windshare/windshare/connectivity/reachability"
	"golang.org/x/text/encoding/charmap"
)

const (
	utf8BOM     = "\uFEFF"
	xmlSpace    = " \t\r\n"
	maxXMLBytes = 64 * 1024
	maxXMLDepth = 16
)

// Some IGDs omit namespaces. An explicit vendor namespace must still
// distinguish an extension from a protocol element with the same name.
func matchesNamespace(name xml.Name, want string) bool {
	return name.Space == "" || name.Space == want
}

type xmlBody struct {
	content    []byte
	hasUTF8BOM bool
}

func readXMLBody(reader io.Reader, operation string) (xmlBody, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return xmlBody{}, &requestError{operation, err}
	}
	if len(data) > maxXMLBytes {
		return xmlBody{}, r.ErrInvalidResponse
	}
	// The signature counts towards the wire limit and commits the document
	// to UTF-8 even though encoding/xml treats it as character data.
	content, hasBOM := bytes.CutPrefix(data, []byte(utf8BOM))
	if hasBOM && bytes.HasPrefix(content, []byte(utf8BOM)) {
		return xmlBody{}, r.ErrInvalidResponse
	}
	return xmlBody{content: content, hasUTF8BOM: hasBOM}, nil
}

type xmlDecoder struct {
	source *xml.Decoder
}

func (body xmlBody) decoder() (xmlDecoder, error) {
	content, err := body.utf8Content()
	if err != nil {
		return xmlDecoder{}, err
	}
	// The declaration has already been consumed. Leaving CharsetReader nil
	// keeps later processing instructions from stacking conversion readers.
	return xmlDecoder{source: xml.NewDecoder(bytes.NewReader(content))}, nil
}

func (d xmlDecoder) Token() (xml.Token, error) {
	token, err := d.source.Token()
	switch v := token.(type) {
	case xml.ProcInst:
		if strings.EqualFold(v.Target, "xml") {
			return nil, r.ErrInvalidResponse
		}
	case xml.Directive:
		return nil, r.ErrInvalidResponse
	}
	return token, err
}

func (body xmlBody) utf8Content() ([]byte, error) {
	payload, charset, err := splitXMLDeclaration(body.content)
	if err != nil {
		return nil, err
	}
	if len(charset) == 0 || bytes.EqualFold(charset, []byte("UTF-8")) {
		return payload, nil
	}
	if body.hasUTF8BOM {
		return nil, fmt.Errorf("%w: XML encoding conflicts with UTF-8 BOM", r.ErrInvalidResponse)
	}

	var table *charmap.Charmap
	switch strings.ToLower(string(charset)) {
	case "us-ascii", "ascii", "ansi_x3.4-1968":
		// An ASCII declaration covers leading comments as well as the payload.
		if !isASCII(body.content) {
			return nil, fmt.Errorf("%w: non-ASCII byte in US-ASCII XML", r.ErrInvalidResponse)
		}
		return payload, nil
	case "iso-8859-1", "iso_8859-1", "iso8859-1", "iso88591", "latin1", "latin-1", "l1", "ibm819", "cp819":
		table = charmap.ISO8859_1
	case "windows-1252", "cp1252", "x-cp1252":
		table = charmap.Windows1252
	default:
		return nil, fmt.Errorf("%w: unsupported XML encoding", r.ErrInvalidResponse)
	}
	// Most SOAP replies contain only ASCII even on legacy firmware.
	if isASCII(payload) {
		return payload, nil
	}
	decoded, err := table.NewDecoder().Bytes(payload)
	if err != nil {
		return nil, r.ErrInvalidResponse
	}
	return decoded, nil
}

func isASCII(data []byte) bool {
	for _, b := range data {
		if b >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

var errXMLDeclaration = fmt.Errorf("%w: malformed XML declaration", r.ErrInvalidResponse)

// Some IGDs prepend whitespace or comments. Only that padding may precede
// the declaration, so text inside an extension cannot select an encoding.
func splitXMLDeclaration(data []byte) (payload, encoding []byte, err error) {
	start := bytes.TrimLeft(data, xmlSpace)
	for {
		comment, ok := bytes.CutPrefix(start, []byte("<!--"))
		if !ok {
			break
		}
		_, tail, ok := bytes.Cut(comment, []byte("--"))
		if !ok || len(tail) == 0 || tail[0] != '>' {
			return nil, nil, fmt.Errorf("%w: malformed XML comment", r.ErrInvalidResponse)
		}
		start = bytes.TrimLeft(tail[1:], xmlSpace)
	}
	attrs, ok := bytes.CutPrefix(start, []byte("<?xml"))
	if !ok || len(attrs) == 0 || strings.IndexByte(xmlSpace, attrs[0]) < 0 {
		return data, nil, nil
	}
	attrs, payload, ok = bytes.Cut(attrs, []byte("?>"))
	if !ok || !isASCII(attrs) {
		return nil, nil, errXMLDeclaration
	}
	version, rest := cutXMLAttribute(attrs, "version")
	encoding, rest = cutXMLAttribute(rest, "encoding")
	// We reject DTDs, so a nonstandard standalone value cannot affect
	// the fields we read. Its position and quoting still matter.
	_, rest = cutXMLAttribute(rest, "standalone")
	// Preserve encoding-only declarations from older gateways.
	if (len(version) == 0 && len(encoding) == 0) || (len(version) != 0 && string(version) != "1.0") {
		return nil, nil, errXMLDeclaration
	}
	if len(bytes.Trim(rest, xmlSpace)) != 0 {
		return nil, nil, errXMLDeclaration
	}
	return payload, encoding, nil
}

// encoding/xml looks for a literal encoding= and misses XML's optional
// whitespace around '='. Leave unmatched input intact so the caller can
// reject duplicate, out-of-order, or malformed pseudo-attributes.
func cutXMLAttribute(s []byte, name string) (value, rest []byte) {
	key, tail, ok := bytes.Cut(s, []byte("="))
	if !ok || len(key) == 0 || strings.IndexByte(xmlSpace, key[0]) < 0 || string(bytes.Trim(key, xmlSpace)) != name {
		return nil, s
	}
	tail = bytes.TrimLeft(tail, xmlSpace)
	if len(tail) < 2 || (tail[0] != '"' && tail[0] != '\'') {
		return nil, s
	}
	value, rest, ok = bytes.Cut(tail[1:], tail[:1])
	if !ok || len(value) == 0 {
		return nil, s
	}
	return value, rest
}
