// WindShare's only native ABI is host lifetime and C-owned result buffers.
// Commands and observations use the authenticated loopback WebSocket.
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"errors"
	"sync"
	"unsafe"

	"github.com/windshare/windshare/engine/builtinnetwork"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/supershare"
	"github.com/windshare/windshare/host/desktop"
)

const abiVersion = 1

// Release builders may set an independent origin or disable online redemption with -X.
var superShareOrigin = "https://donate.ourworld.top"

// loadNetwork keeps built-in release wiring at the shared-library entry point
// while letting ABI lifecycle tests run without contacting live infrastructure.
var loadNetwork = defaultBuiltInNetwork

func defaultBuiltInNetwork() (*networkconfig.Config, error) {
	configPath, err := relayconfig.Path()
	// Host readiness stays independent of settings availability so the desktop UI
	// can render structured repair guidance when WINDSHARE_CONFIG_FILE is empty.
	// Binding account storage to an UnavailableStore prevents silent fallback to
	// an ephemeral MemoryStore.
	if errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
		return builtinnetwork.ConfigWithUnavailableSettings(err)
	}
	if err != nil {
		return nil, err
	}
	return builtinnetwork.Config(configPath)
}

var registry struct {
	sync.Mutex
	next   uint64
	host   *desktop.Host
	handle uint64
}

type response struct {
	ABIVersion int               `json:"abi_version"`
	Handle     uint64            `json:"handle,omitempty"`
	Endpoint   *desktop.Endpoint `json:"endpoint,omitempty"`
	Released   bool              `json:"released,omitempty"`
	Error      string            `json:"error,omitempty"`
}

func startHost() response {
	registry.Lock()
	defer registry.Unlock()
	result := response{ABIVersion: abiVersion}
	if registry.host != nil {
		result.Error = "the application host is already started"
		return result
	}
	network, err := loadNetwork()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	redemption, err := supershare.NewClient(superShareOrigin, nil)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	host, err := desktop.Start(network, redemption)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	registry.next++
	registry.host, registry.handle = host, registry.next
	result.Handle, result.Endpoint = registry.handle, &host.Endpoint
	return result
}

func stopHost(handle uint64) response {
	registry.Lock()
	defer registry.Unlock()
	result := response{ABIVersion: abiVersion}
	if registry.host == nil || registry.handle != handle {
		result.Error = "unknown host handle"
		return result
	}
	closed := registry.host.Close()
	result.Released = closed.Released
	if closed.Err != nil {
		result.Error = closed.Err.Error()
	}
	registry.host = nil
	return result
}

func nativeResult(result response) *C.char {
	data, err := json.Marshal(result)
	if err != nil {
		data = []byte(`{"abi_version":1,"error":"host response encoding failed"}`)
	}
	return C.CString(string(data))
}

//export WindShareHostStart
func WindShareHostStart() *C.char { return nativeResult(startHost()) }

//export WindShareHostStop
func WindShareHostStop(handle C.ulonglong) *C.char { return nativeResult(stopHost(uint64(handle))) }

//export WindShareHostFree
func WindShareHostFree(value *C.char) { C.free(unsafe.Pointer(value)) }

func main() {}
