package networkstate

import (
	"errors"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procGetBestRoute2 = iphlpapiDLL.NewProc("GetBestRoute2")
	errUnusableRoute  = errors.New("no usable Windows route for the bound source")
)

func (SystemSource) PathLookup() PathLookup { return windowsPathLookup }

func windowsPathLookup(path BoundPath) (int, netip.Addr, error) {
	if err := procGetBestRoute2.Find(); err != nil {
		return 0, netip.Addr{}, err
	}
	source, target := windowsRouteAddress(path.Source), windowsRouteAddress(path.Destination)
	var best windows.RawSockaddrInet
	var row windows.MibIpForwardRow2
	// ICE binds a source address, not an outgoing interface. Forcing the
	// source's adapter here would hide redirects through a weak-host egress.
	status, _, _ := procGetBestRoute2.Call(0, 0, uintptr(unsafe.Pointer(&source)),
		uintptr(unsafe.Pointer(&target)), 0, uintptr(unsafe.Pointer(&row)), uintptr(unsafe.Pointer(&best)))
	if status != 0 {
		return 0, netip.Addr{}, windows.Errno(status)
	}
	return windowsPathHop(path, &best, &row)
}

func windowsRouteAddress(ip netip.Addr) windows.RawSockaddrInet {
	var raw windows.RawSockaddrInet
	if ip.Is4() {
		raw.Family = windows.AF_INET
		(*windows.RawSockaddrInet4)(unsafe.Pointer(&raw)).Addr = ip.As4()
	} else {
		raw.Family = windows.AF_INET6
		(*windows.RawSockaddrInet6)(unsafe.Pointer(&raw)).Addr = ip.As16()
	}
	return raw
}

func windowsPathHop(path BoundPath, best *windows.RawSockaddrInet, row *windows.MibIpForwardRow2) (int, netip.Addr, error) {
	entry := decodeWindowsForwardRow(row)
	prefix := netip.PrefixFrom(entry.Destination, int(entry.PrefixLength))
	if routeAddress(best) != path.Source || row.InterfaceIndex == 0 || row.ValidLifetime == 0 ||
		row.Loopback != 0 || !prefix.Contains(path.Destination) ||
		(row.NextHop.Family != windows.AF_UNSPEC && !entry.NextHop.IsValid()) {
		return 0, netip.Addr{}, errUnusableRoute
	}
	gateway, ok := entry.gateway()
	if !ok {
		return 0, netip.Addr{}, errUnusableRoute
	}
	return int(row.InterfaceIndex), gateway, nil
}
