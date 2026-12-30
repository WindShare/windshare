package relayconfig

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	privateFileMode = 0o600
)

// Replace replaces the entire allowed set and invalidates any pending relay
// pairings. Merging would silently retain providers that a newly imported
// private-only configuration deliberately excludes.
func Replace(config Config) error {
	return (FileStore{}).Replace(config)
}

func (p savedRelay) candidate() relayprofile.Candidate {
	return relayprofile.Candidate{
		Role: p.Role, Node: p.Node, ManagedTurn: p.ManagedTurn, PublicURL: p.URL,
		AccessKey: p.AccessKey, ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend,
	}
}

func savedProfile(p relayprofile.Candidate) savedRelay {
	return savedRelay{
		Role: p.Role, Node: p.Node, ManagedTurn: p.ManagedTurn, URL: p.PublicURL,
		AccessKey: p.AccessKey, ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend,
	}
}

func (config Config) document() document {
	disk := document{BootstrapNodes: config.BootstrapNodes, TURNServices: config.TURNServices, FrontURL: config.FrontURL,
		Profiles: make([]savedRelay, len(config.Profiles)), SelectionOrder: config.SelectionOrder,
		CommunityNodes: config.CommunityNodes, ConfiguredOnly: config.ConfiguredOnly}
	for i, p := range config.Profiles {
		disk.Profiles[i] = savedProfile(p)
	}
	return disk
}

func encode(config Config) ([]byte, error) {
	if _, err := config.mounts(); err != nil {
		return nil, err
	}
	return config.encodeFields()
}

func (config Config) encodeFields() ([]byte, error) {
	if err := config.validateFields(); err != nil {
		return nil, err
	}
	data, err := encodeSetting(config.document())
	if err != nil {
		return nil, err
	}
	if err := checkConfigSize(len(data)); err != nil {
		return nil, err
	}
	return data, nil
}

func checkConfigSize(size int) error {
	if size > maxConfigBytes {
		return configDiagnosticError{detail: maxConfigSizeDetail, reasonArg: strconv.Itoa(maxConfigKiB)}
	}
	return nil
}

func encodeSetting(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	// Tokens are opaque ASCII, not HTML. The same escaping policy applies
	// to the whole document and the strings replaced by a confirmation.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	buffer.Truncate(buffer.Len() - 1)
	return buffer.Bytes(), nil
}

// Encode serializes only portable user settings.
func Encode(config Config) ([]byte, error) { return encode(config) }
