package upnp

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strings"

	r "github.com/windshare/windshare/connectivity/reachability"
	"golang.org/x/text/encoding/charmap"
)

const (
	utf8BOM     = "\uFEFF"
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

func (body xmlBody) decoder() xmlDecoder {
	source := xml.NewDecoder(bytes.NewReader(body.content))
	if !body.hasUTF8BOM {
		source.CharsetReader = xmlCharsetReader
	}
	return xmlDecoder{source: source}
}

func (d xmlDecoder) Token() (xml.Token, error) {
	// encoding/xml can stack conversion readers for later XML declarations.
	// Only the first token may select a charset. UTF-8 declarations bypass
	// CharsetReader entirely, so check their position explicitly too.
	first := d.source.InputOffset() == 0
	token, err := d.source.Token()
	if first {
		d.source.CharsetReader = nil
	}
	switch v := token.(type) {
	case xml.ProcInst:
		if strings.EqualFold(v.Target, "xml") && (!first || v.Target != "xml") {
			return nil, r.ErrInvalidResponse
		}
	case xml.Directive:
		return nil, r.ErrInvalidResponse
	}
	return token, err
}

func xmlCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(charset) {
	case "us-ascii", "ascii", "ansi_x3.4-1968":
		return asciiReader{r: input}, nil
	case "iso-8859-1", "iso_8859-1", "iso8859-1", "iso88591", "latin1", "latin-1", "l1", "ibm819", "cp819":
		return charmap.ISO8859_1.NewDecoder().Reader(input), nil
	case "windows-1252", "cp1252", "x-cp1252":
		return charmap.Windows1252.NewDecoder().Reader(input), nil
	default:
		return nil, fmt.Errorf("%w: unsupported XML charset %q", r.ErrInvalidResponse, charset)
	}
}

type asciiReader struct {
	r io.Reader
}

func (a asciiReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	for _, b := range p[:n] {
		if b >= 0x80 {
			return 0, fmt.Errorf("%w: non-ASCII byte in US-ASCII XML", r.ErrInvalidResponse)
		}
	}
	return n, err
}
