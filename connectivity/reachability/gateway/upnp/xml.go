package upnp

import (
	"encoding/xml"
	"io"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	maxXMLBytes = 64 * 1024
	maxXMLDepth = 16
)

// Some IGDs omit namespaces. An explicit vendor namespace must still
// distinguish an extension from a protocol element with the same name.
func matchesNamespace(name xml.Name, want string) bool {
	return name.Space == "" || name.Space == want
}

func readXMLBody(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxXMLBytes {
		return nil, r.ErrInvalidResponse
	}
	return data, nil
}
