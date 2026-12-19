package relayconfig

import (
	"bytes"
	"encoding/json"
	"strconv"
)

const (
	privateFileMode = 0o600
)

// Save replaces the entire allowed set. Merging would silently retain providers
// that a newly imported private-only configuration deliberately excludes.
func Save(config Config) error {
	return (FileStore{}).Save(config)
}

func (config Config) document() document {
	disk := document{BootstrapNodes: config.BootstrapNodes, TURNServices: config.TURNServices, FrontURL: config.FrontURL, Profiles: make([]savedRelay, 0, len(config.Profiles)), ActiveRelays: config.ActiveRelays, CommunityNodes: config.CommunityNodes, ConfiguredOnly: config.ConfiguredOnly}
	for _, candidate := range config.Profiles {
		disk.Profiles = append(disk.Profiles, savedRelay{
			Role: candidate.Role, Node: candidate.Node, ManagedTurn: candidate.ManagedTurn, URL: candidate.PublicURL, AccessKey: candidate.AccessKey, ConsoleURL: candidate.ConsoleURL, ApprovedConsoleOrigin: candidate.ApprovedConsoleOrigin, OfferedFrontend: candidate.OfferedFrontend,
		})
	}
	return disk
}

func encode(config Config) ([]byte, error) {
	if err := config.validateFields(); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	// Tokens are opaque ASCII, not HTML. Escaping them could expand a valid
	// imported document beyond the same reader's bounded configuration budget.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(config.document()); err != nil {
		return nil, err
	}
	// Keep a document accepted at the input limit readable after serialization.
	buffer.Truncate(buffer.Len() - 1)
	if buffer.Len() > maxConfigBytes {
		return nil, configDiagnosticError{detail: maxConfigSizeDetail, reasonArg: strconv.Itoa(maxConfigKiB)}
	}
	return buffer.Bytes(), nil
}

// Encode serializes only portable user settings.
func Encode(config Config) ([]byte, error) { return encode(config) }
