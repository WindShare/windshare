//go:build windows

package networkstate

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const adapterBufferSize = 32 * 1024
const adapterBufferLimit = 4 * 1024 * 1024

// IANA/NDIS IF_TYPE_PROP_VIRTUAL is absent from golang.org/x/sys/windows;
// modern Windows L3 tunnel drivers (Wintun, OpenVPN DCO) register under it
// instead of IF_TYPE_TUNNEL so Windows Connection Manager does not treat them
// as physical Ethernet.
const (
	ifTypePropVirtual   uint32 = 53
	ifMaxStringSize            = 256
	ifMaxPhysAddressLen        = 32
	ifFlagHardware      uint8  = 1 << 0
)

var (
	iphlpapiDLL     = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetIfEntry2 = iphlpapiDLL.NewProc("GetIfEntry2")
)

// mibIfRow2 mirrors Windows MIB_IF_ROW2 (netioapi.h) with explicit padding so
// field offsets match the Windows ABI across amd64, arm64, and 386.
type mibIfRow2 struct {
	InterfaceLuid               uint64
	InterfaceIndex              uint32
	InterfaceGuid               windows.GUID
	Alias                       [ifMaxStringSize + 1]uint16
	Description                 [ifMaxStringSize + 1]uint16
	PhysicalAddressLength       uint32
	PhysicalAddress             [ifMaxPhysAddressLen]byte
	PermanentPhysicalAddress    [ifMaxPhysAddressLen]byte
	Mtu                         uint32
	Type                        uint32
	TunnelType                  uint32
	MediaType                   uint32
	PhysicalMediumType          uint32
	AccessType                  uint32
	DirectionType               uint32
	InterfaceAndOperStatusFlags uint8
	_                           [3]byte
	OperStatus                  uint32
	AdminStatus                 uint32
	MediaConnectState           uint32
	NetworkGuid                 windows.GUID
	ConnectionType              uint32
	_                           uint32
	TransmitLinkSpeed           uint64
	ReceiveLinkSpeed            uint64
	InOctets                    uint64
	InUcastPkts                 uint64
	InNUcastPkts                uint64
	InDiscards                  uint64
	InErrors                    uint64
	InUnknownProtos             uint64
	InUcastOctets               uint64
	InMulticastOctets           uint64
	InBroadcastOctets           uint64
	OutOctets                   uint64
	OutUcastPkts                uint64
	OutNUcastPkts               uint64
	OutDiscards                 uint64
	OutErrors                   uint64
	OutUcastOctets              uint64
	OutMulticastOctets          uint64
	OutBroadcastOctets          uint64
	OutQLen                     uint64
}

func (SystemSource) Snapshot(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	size := uint32(adapterBufferSize)
	var buffer []byte
	var adapters *windows.IpAdapterAddresses
	for {
		buffer = make([]byte, size)
		adapters = (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, adapters, &size)
		if errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) && size <= adapterBufferLimit {
			continue
		}
		if err != nil {
			return State{}, err
		}
		break
	}
	addresses, metrics := collectWindowsAdapters(adapters, time.Now())
	main, err := windowsMainTable(metrics)
	if err != nil {
		return State{}, err
	}
	return main.windowsState(addresses, windowsWeakHostSend), ctx.Err()
}

func collectWindowsAdapters(adapters *windows.IpAdapterAddresses, now time.Time) ([]Address, map[windowsAdapterMetricKey]uint32) {
	var addresses []Address
	metrics := make(map[windowsAdapterMetricKey]uint32)
	for adapter := adapters; adapter != nil; adapter = adapter.Next {
		if adapter.OperStatus != windows.IfOperStatusUp || adapter.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		class := classifyWindowsAdapter(adapter)
		if adapter.IfIndex != 0 {
			metrics[windowsAdapterMetricKey{index: int(adapter.IfIndex), family: 4}] = adapter.Ipv4Metric
		}
		if adapter.Ipv6IfIndex != 0 {
			metrics[windowsAdapterMetricKey{index: int(adapter.Ipv6IfIndex), family: 6}] = adapter.Ipv6Metric
		}
		addresses = appendWindowsAdapterAddresses(addresses, adapter, class, now)
	}
	return addresses, metrics
}

func appendWindowsAdapterAddresses(addresses []Address, adapter *windows.IpAdapterAddresses, class string, now time.Time) []Address {
	friendlyName := windows.UTF16PtrToString(adapter.FriendlyName)
	adapterID := windows.BytePtrToString(adapter.AdapterName)
	for unicast := adapter.FirstUnicastAddress; unicast != nil; unicast = unicast.Next {
		ip, ok := netip.AddrFromSlice(unicast.Address.IP())
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if ip.IsLoopback() {
			continue
		}
		index := int(adapter.IfIndex)
		if ip.Is6() {
			index = int(adapter.Ipv6IfIndex)
		}
		if ip.IsLinkLocalUnicast() && ip.Is6() {
			ip = ip.WithZone(strconv.Itoa(index))
		}
		addresses = append(addresses, Address{
			IP:             ip,
			OnLinkPrefix:   onLinkPrefix(ip, unicast.OnLinkPrefixLength),
			InterfaceIndex: index,
			InterfaceName:  friendlyName,
			AdapterID:      adapterID,
			Class:          class,
			Tentative:      unicast.DadState < windows.IpDadStateDeprecated,
			Deprecated:     unicast.DadState == windows.IpDadStateDeprecated,
			PreferredUntil: lifetimeUntil(now, unicast.PreferredLifetime),
			ValidUntil:     lifetimeUntil(now, unicast.ValidLifetime),
		})
	}
	return addresses
}
func routeAddress(raw *windows.RawSockaddrInet) netip.Addr {
	if raw.Family == windows.AF_INET {
		return netip.AddrFrom4((*windows.RawSockaddrInet4)(unsafe.Pointer(raw)).Addr)
	}
	if raw.Family == windows.AF_INET6 {
		return netip.AddrFrom16((*windows.RawSockaddrInet6)(unsafe.Pointer(raw)).Addr)
	}
	return netip.Addr{}
}
func lifetimeUntil(now time.Time, seconds uint32) time.Time {
	if seconds == ^uint32(0) {
		return time.Time{}
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

func classifyWindowsAdapter(adapter *windows.IpAdapterAddresses) string {
	hardware := true
	if adapterNeedsHardwareProbe(adapter.IfType) {
		ifIndex := adapter.IfIndex
		if ifIndex == 0 {
			ifIndex = adapter.Ipv6IfIndex
		}
		hardware = adapterIsHardware(adapter.Luid, ifIndex)
	}
	return adapterClass(adapter.IfType, hardware)
}

func adapterNeedsHardwareProbe(kind uint32) bool {
	switch kind {
	case windows.IF_TYPE_TUNNEL, windows.IF_TYPE_PPP, ifTypePropVirtual, windows.IF_TYPE_IEEE80211:
		return false
	default:
		return true
	}
}

// adapterIsHardware queries NDIS HardwareInterface via GetIfEntry2 so Hyper-V,
// WSL, Docker, and VMware virtual switches are separated from physical NICs.
// Probe errors fail open (true) to avoid demoting a physical adapter.
func adapterIsHardware(luid uint64, ifIndex uint32) bool {
	if luid == 0 && ifIndex == 0 {
		return true
	}
	if err := procGetIfEntry2.Find(); err != nil {
		return true
	}
	var row mibIfRow2
	if luid != 0 {
		row.InterfaceLuid = luid
	} else {
		row.InterfaceIndex = ifIndex
	}
	ret, _, _ := procGetIfEntry2.Call(uintptr(unsafe.Pointer(&row)))
	if ret != 0 {
		return true
	}
	return row.InterfaceAndOperStatusFlags&ifFlagHardware != 0
}

func adapterClass(kind uint32, hardware bool) string {
	switch kind {
	case windows.IF_TYPE_TUNNEL, windows.IF_TYPE_PPP, ifTypePropVirtual:
		return ClassVPN
	case windows.IF_TYPE_IEEE80211:
		return ClassWiFi
	case windows.IF_TYPE_ETHERNET_CSMACD:
		if !hardware {
			return ClassVirtual
		}
		return ClassEthernet
	default:
		if !hardware {
			return ClassVirtual
		}
		return ClassUnknown
	}
}

func windowsWeakHostSend(link routeLink) bool {
	row := windows.MibIpInterfaceRow{Family: windows.AF_INET6, InterfaceIndex: uint32(link.index)}
	if link.v4 {
		row.Family = windows.AF_INET
	}
	if err := windows.GetIpInterfaceEntry(&row); err != nil {
		// An adapter can disappear between table reads. Use the Windows
		// strong-host default until the next poll confirms an exception.
		slog.Debug("windows_send_policy_unavailable", "interface_index", link.index, "ipv4", link.v4, "error", err)
		return false
	}
	return row.WeakHostSend != 0
}

func windowsMainTable(metrics map[windowsAdapterMetricKey]uint32) (mainTable, error) {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_UNSPEC, &table); err != nil {
		return mainTable{}, err
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	return decodeWindowsRoutes(table.Rows(), metrics), nil
}

func decodeWindowsRoutes(rawRows []windows.MibIpForwardRow2, metrics map[windowsAdapterMetricKey]uint32) mainTable {
	var main mainTable
	for i := range rawRows {
		row := &rawRows[i]
		// Pre-filter before decoding raw sockaddrs so large VPN/split-tunnel
		// routing tables do not decode every non-default prefix.
		if row.DestinationPrefix.PrefixLength > 1 || row.ValidLifetime == 0 || row.Loopback != 0 {
			continue
		}
		main.addWindowsRoute(decodeWindowsForwardRow(row), metrics)
	}
	return main
}

func decodeWindowsForwardRow(row *windows.MibIpForwardRow2) windowsForwardRow {
	return windowsForwardRow{
		InterfaceIndex: row.InterfaceIndex,
		Destination:    routeAddress(&row.DestinationPrefix.Prefix),
		PrefixLength:   row.DestinationPrefix.PrefixLength,
		NextHop:        routeAddress(&row.NextHop),
		ValidLifetime:  row.ValidLifetime,
		Metric:         row.Metric,
		Loopback:       row.Loopback,
	}
}
