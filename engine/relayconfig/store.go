package relayconfig

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/windshare/windshare/core/networkendpoint"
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

func (config Config) document() document {
	disk := document{BootstrapNodes: config.BootstrapNodes, TURNServices: config.TURNServices, FrontURL: config.FrontURL, Profiles: make([]savedRelay, 0, len(config.Profiles)), CommunityNodes: config.CommunityNodes, ConfiguredOnly: config.ConfiguredOnly}
	for _, address := range config.ActiveRelays {
		disk.ActiveRelays = append(disk.ActiveRelays, networkendpoint.RelayBasePaths(address).Stored)
	}
	for _, candidate := range config.Profiles {
		disk.Profiles = append(disk.Profiles, savedRelay{
			Role: candidate.Role, Node: candidate.Node, ManagedTurn: candidate.ManagedTurn,
			URL: networkendpoint.RelayBasePaths(candidate.PublicURL).Stored, AccessKey: candidate.AccessKey,
			ConsoleURL: candidate.ConsoleURL, OfferedFrontend: candidate.OfferedFrontend,
		})
	}
	config.restorePending(&disk)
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
