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

func readXMLBody(reader io.Reader, operation string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return nil, &requestError{operation, err}
	}
	if len(data) > maxXMLBytes {
		return nil, r.ErrInvalidResponse
	}
	// encoding/xml exposes the optional encoding signature as root-level
	// character data. Only a single signature at byte zero is valid.
	return bytes.TrimPrefix(data, []byte(utf8BOM)), nil
}

// Many consumer IGDs declare ISO-8859-1, US-ASCII, or Windows-1252 in their
// XML prolog. Configure CharsetReader so conforming single-byte declarations
// decode cleanly while unknown encodings still fail closed.
func newXMLDecoder(data []byte) *xml.Decoder {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.CharsetReader = xmlCharsetReader
	return decoder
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
