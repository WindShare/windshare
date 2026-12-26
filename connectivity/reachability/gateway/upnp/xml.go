package upnp

import (
	"bytes"
	"encoding/xml"
	"io"

	r "github.com/windshare/windshare/connectivity/reachability"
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
