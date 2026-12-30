// Package relayconfig owns saved profiles, active relay selection and frontend choice.
package relayconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/engine/internal/configjson"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	ConfigFileEnvironment = "WINDSHARE_CONFIG_FILE"
	maxConfigKiB          = 64
	maxConfigBytes        = maxConfigKiB * 1024
	MaximumProfiles       = 64
	MaximumBootstrapNodes = 16
)

var (
	ErrConfig   = errors.New("invalid sharing configuration")
	ErrRelayURL = errors.New("invalid relay URL")
	// Decode wraps both ErrConfig and ErrRepeatedMember for ambiguous names.
	ErrRepeatedMember = configjson.ErrRepeatedMember
)

type Config struct {
	BootstrapNodes []string
	TURNServices   []TURNService
	FrontURL       string
	Profiles       []relayprofile.Candidate
	ActiveRelays   []string
	CommunityNodes *bool
	ConfiguredOnly bool
}

// Missing settings are an editable configuration, with the same explicit empty
// profile set that the persisted format requires. Malformed documents still fail.
func emptyConfig() Config { return Config{Profiles: []relayprofile.Candidate{}} }

type document struct {
	BootstrapNodes []string      `json:"bootstrap_nodes,omitempty"`
	TURNServices   []TURNService `json:"turn_services,omitempty"`
	FrontURL       string        `json:"front_url,omitempty"`
	Profiles       []savedRelay  `json:"profiles"`
	ActiveRelays   []string      `json:"active_relays,omitempty"`
	CommunityNodes *bool         `json:"community_nodes,omitempty"`
	ConfiguredOnly bool          `json:"configured_relays_only,omitempty"`
}
type savedRelay struct {
	Node            relayprofile.NodeIdentity   `json:"node,omitzero"`
	Role            relayprofile.CredentialRole `json:"credential_role,omitempty"`
	ManagedTurn     bool                        `json:"managed_turn,omitempty"`
	URL             string                      `json:"url"`
	ConsoleURL      string                      `json:"console_url,omitempty"`
	OfferedFrontend string                      `json:"offered_frontend,omitempty"`
	AccessKey       string                      `json:"access_key,omitempty"`
}

func configurationPath() (path string, origin PathOrigin, err error) {
	if envPath, present := os.LookupEnv(ConfigFileEnvironment); present {
		if envPath == "" {
			return "", OriginEnvironment, ErrEmptyConfigFileEnv
		}
		return envPath, OriginEnvironment, nil
	}
	directory, err := os.UserConfigDir()
	if err != nil {
		return "", OriginDefault, err
	}
	return filepath.Join(directory, "windshare", "config.json"), OriginDefault, nil
}

// Path returns the resolved configuration file path or ErrEmptyConfigFileEnv
// when WINDSHARE_CONFIG_FILE is set to an empty string.
func Path() (string, error) { path, _, err := configurationPath(); return path, err }

func Load() (Config, error) {
	path, origin, err := configurationPath()
	if err != nil {
		return Config{}, err
	}
	return loadPath(path, origin, origin != OriginEnvironment)
}

// Inspect reads the saved sharing policy without performing transaction recovery.
func Inspect() (Config, error) {
	path, origin, err := configurationPath()
	if err != nil {
		return Config{}, err
	}
	data, err := statefile.InspectSettings(path)
	return loadedConfig(path, origin, origin != OriginEnvironment, data, err)
}

func loadPath(path string, origin PathOrigin, missingAllowed bool) (Config, error) {
	data, err := statefile.ReadSettings(context.Background(), path)
	return loadedConfig(path, origin, missingAllowed, data, err)
}

func loadedConfig(path string, origin PathOrigin, missingAllowed bool, data []byte, err error) (Config, error) {
	if missingAllowed && errors.Is(err, os.ErrNotExist) {
		return emptyConfig(), nil
	}
	if err != nil {
		return Config{}, wrapConfigError(path, origin, OpLoad, mapReadError(err))
	}
	return decodeSaved(path, origin, data)
}

func decodeSaved(path string, origin PathOrigin, data []byte) (Config, error) {
	config, err := decodeDocument(data, localSettings)
	if err != nil {
		return Config{}, wrapConfigError(path, origin, OpLoad, err)
	}
	return config, nil
}

// Decode reads a portable import. Unlike local settings, an imported key has
// no known previous dial target, so require an unambiguous mount spelling.
func Decode(reader io.Reader) (Config, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxConfigBytes+1))
	if err != nil {
		// A failed read (a directory, an I/O error) says nothing about the
		// document, so keep it distinct from ErrConfig: callers report an
		// unreadable source rather than asking the user to fix valid content.
		return Config{}, fmt.Errorf("read configuration: %w", err)
	}
	return decodeDocument(data, portableImport)
}

func decodeDocument(data []byte, source documentSource) (Config, error) {
	if len(data) > maxConfigBytes {
		return Config{}, configDiagnosticError{detail: maxConfigSizeDetail, reasonArg: strconv.Itoa(maxConfigKiB)}
	}
	var disk document
	if err := configjson.Decode(data, &disk); err != nil {
		if errors.Is(err, ErrRepeatedMember) {
			return Config{}, configDiagnosticError{detail: err.Error(), separator: "; ", cause: err}
		}
		return Config{}, ErrConfig
	}
	result := Config{BootstrapNodes: disk.BootstrapNodes, TURNServices: disk.TURNServices, FrontURL: disk.FrontURL, ActiveRelays: disk.ActiveRelays, CommunityNodes: disk.CommunityNodes, ConfiguredOnly: disk.ConfiguredOnly}
	if disk.Profiles != nil {
		result.Profiles = make([]relayprofile.Candidate, 0, len(disk.Profiles))
	}
	for i, profile := range disk.Profiles {
		address := RestoreRelayBase(profile.URL)
		if address != profile.URL && source == portableImport {
			return Config{}, ambiguousImportError(fmt.Sprintf("profiles[%d].url", i))
		}
		result.Profiles = append(result.Profiles, relayprofile.Candidate{
			Role: profile.Role, Node: profile.Node, ManagedTurn: profile.ManagedTurn,
			PublicURL: address, AccessKey: profile.AccessKey,
			ConsoleURL: profile.ConsoleURL, OfferedFrontend: profile.OfferedFrontend,
		})
	}
	for i, raw := range result.ActiveRelays {
		address := RestoreRelayBase(raw)
		if address != raw && source == portableImport {
			return Config{}, ambiguousImportError(fmt.Sprintf("active_relays[%d]", i))
		}
		result.ActiveRelays[i] = address
	}
	if err := result.Validate(); err != nil {
		return Config{}, err
	}
	return result, nil
}

func (config Config) Validate() error {
	_, err := encode(config)
	return err
}

// ValidateBootstrapNodes enforces the shared count ceiling and strict public
// HTTPS origin rules for both user configuration and embedded release manifests.
func ValidateBootstrapNodes(nodes []string) error {
	if len(nodes) > MaximumBootstrapNodes {
		return configDiagnosticError{
			detail: "too many bootstrap nodes",
			reason: ReasonTooManyBootstrapNodes,
		}
	}
	for _, seed := range nodes {
		if _, err := (publicdial.Policy{}).Origin(seed); err != nil {
			return configDiagnosticError{
				detail: "invalid bootstrap node",
				reason: ReasonInvalidBootstrapNode,
			}
		}
	}
	return nil
}

func (config Config) validateFields() error {
	if err := ValidateBootstrapNodes(config.BootstrapNodes); err != nil {
		return err
	}
	if err := ValidateTURNServices(config.TURNServices); err != nil {
		return err
	}
	if config.FrontURL != "" {
		if err := ValidateFrontURL(config.FrontURL); err != nil {
			return configDiagnosticError{detail: err.Error(), cause: err}
		}
	}
	if config.Profiles == nil || len(config.Profiles) > MaximumProfiles {
		return ErrConfig
	}
	if len(config.ActiveRelays) > relayset.MaximumEndpoints {
		return tooManyActiveRelaysError()
	}
	saved := map[string]bool{}
	identities := map[string]int{}
	for index, profile := range config.Profiles {
		endpoint, err := validateRelayAddress(profile.PublicURL)
		if err != nil {
			return invalidRelayFieldError(fmt.Sprintf("profiles[%d].url", index), err)
		}
		if err := validateRelayMetadata(index, profile); err != nil {
			return err
		}
		if err := profile.Validate(); err != nil {
			return ErrConfig
		}
		if previous, duplicate := identities[endpoint.IdentityURL]; duplicate {
			return duplicateProfileError(previous, index)
		}
		identities[endpoint.IdentityURL] = index
		saved[endpoint.DialURL] = true
	}
	seen := map[string]bool{}
	for index, address := range config.ActiveRelays {
		endpoint, err := validateRelayAddress(address)
		if err != nil {
			return invalidRelayFieldError(fmt.Sprintf("active_relays[%d]", index), err)
		}
		if !saved[endpoint.DialURL] || seen[endpoint.DialURL] {
			return activeRelayError(index)
		}
		seen[endpoint.DialURL] = true
	}
	return nil
}

func validateRelayMetadata(index int, profile relayprofile.Candidate) error {
	for _, page := range []string{profile.ConsoleURL, profile.OfferedFrontend} {
		if page != "" && ValidateFrontURL(page) != nil {
			return configDiagnosticError{
				detail: "invalid relay management or frontend address",
				field:  fmt.Sprintf("profiles[%d]", index),
				reason: ReasonInvalidRelayMetadataURL,
			}
		}
	}
	return nil
}

func invalidRelayFieldError(field string, err error) error {
	addrErr, ok := errors.AsType[relayAddressError](err)
	if !ok {
		addrErr = relayAddressError{cause: err}
	}
	reason, reasonArg := addrErr.structuredReason()
	return configDiagnosticError{
		detail:    fmt.Sprintf("%s: %s", field, addrErr.Error()),
		field:     field,
		reason:    reason,
		reasonArg: reasonArg,
		cause:     addrErr,
	}
}

// FileStore is injectable so applications never read another caller's configuration implicitly.
type FileStore struct{ Path string }

func (store FileStore) Load() (Config, error) {
	path, origin, err := store.locationWithOrigin()
	if err != nil {
		return Config{}, err
	}
	return loadPath(path, origin, true)
}

// Replace atomically replaces the entire configuration document and invalidates
// any in-flight relay pairings so a prior setup cannot introduce relays outside
// the newly imported policy. Use Update for incremental edits.
func (store FileStore) Replace(config Config) error {
	data, err := encode(config)
	if err != nil {
		if isOversizedError(err) {
			if path, origin, locErr := store.locationWithOrigin(); locErr == nil {
				return wrapConfigError(path, origin, OpSave, err)
			}
		}
		return err
	}
	return store.replaceEncoded(config, data)
}

func (store FileStore) locationWithOrigin() (path string, origin PathOrigin, err error) {
	if store.Path != "" {
		return store.Path, OriginExplicit, nil
	}
	return configurationPath()
}

// Location identifies the namespace shared by settings and durable setup commits.
func (store FileStore) Location() (string, error) {
	path, _, err := store.locationWithOrigin()
	return path, err
}
