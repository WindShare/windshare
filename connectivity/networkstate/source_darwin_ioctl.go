//go:build darwin

package networkstate

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// Darwin netinet6/in6_var.h defines struct in6_ifreq as 16-byte ifr_name plus
	// a 272-byte union (largest member: struct icmp6_ifstat = 34 * uint64), giving
	// sizeof(struct in6_ifreq) == 288 (0x120) on 64-bit Darwin (amd64/arm64).
	darwinIn6IfreqSize        = 288
	darwinIn6IfreqPayloadSize = darwinIn6IfreqSize - unix.IFNAMSIZ
	darwinSockaddrIn6Size     = 28

	// _IOWR('i', 73, struct in6_ifreq) and _IOWR('i', 81, struct in6_ifreq) on
	// 64-bit Darwin; x/sys/unix does not export IPv6-specific netinet6 ioctls.
	darwinSIOCGIFAFLAGIN6     uint = 0xc1206949
	darwinSIOCGIFALIFETIMEIN6 uint = 0xc1206951

	// Darwin netinet6/in6_var.h IPv6 interface address state flags (IN6_IFF_*).
	// XNU skips both IN6_IFF_ANYCAST and IN6_IFF_CLAT46 (464XLAT synthetic
	// translation address) in source-address selection.
	darwinIn6IFFAnycast    uint32 = 0x0001
	darwinIn6IFFTentative  uint32 = 0x0002
	darwinIn6IFFDuplicated uint32 = 0x0004
	darwinIn6IFFDetached   uint32 = 0x0008
	darwinIn6IFFDeprecated uint32 = 0x0010
	darwinIn6IFFCLAT46     uint32 = 0x1000

	// Darwin netinet6/nd6.h ND6_INFINITE_LIFETIME.
	darwinIn6InfiniteLifetime uint32 = ^uint32(0)
)

// darwinIfreq matches Darwin's 32-byte struct ifreq (net/if.h) for
// SIOCGIFFUNCTIONALTYPE.
type darwinIfreq struct {
	Name           [unix.IFNAMSIZ]byte
	FunctionalType uint32
	_              [12]byte
}

// darwinIn6Ifreq matches Darwin's 288-byte struct in6_ifreq (netinet6/in6_var.h)
// on 64-bit Darwin. The zero-sized uint64 field enforces 8-byte struct alignment
// matching C's union layout without adding tail padding.
type darwinIn6Ifreq struct {
	Name [unix.IFNAMSIZ]byte
	_    [0]uint64
	Data [darwinIn6IfreqPayloadSize]byte
}

type darwinIPv6Meta struct {
	anycast        bool
	clat46         bool
	tentative      bool
	deprecated     bool
	preferredUntil time.Time
	validUntil     time.Time
}

func prepareDarwinIn6Ifreq(ifName string, ip netip.Addr) darwinIn6Ifreq {
	var req darwinIn6Ifreq
	copy(req.Name[:unix.IFNAMSIZ-1], ifName)
	// Leave sin6_scope_id and bytes [2:4] of link-local sin6_addr zero so XNU's
	// in6_control resolves the interface scope directly from ifr_name.
	req.Data[0] = darwinSockaddrIn6Size
	req.Data[1] = unix.AF_INET6
	addr16 := ip.As16()
	copy(req.Data[8:24], addr16[:])
	return req
}

func parseDarwinIn6Flags(req *darwinIn6Ifreq) uint32 {
	return binary.NativeEndian.Uint32(req.Data[0:4])
}

func parseDarwinIn6Lifetime(req *darwinIn6Ifreq) (preferredUntil, validUntil time.Time) {
	expire := int64(binary.NativeEndian.Uint64(req.Data[0:8]))
	preferred := int64(binary.NativeEndian.Uint64(req.Data[8:16]))
	vltime := binary.NativeEndian.Uint32(req.Data[16:20])
	pltime := binary.NativeEndian.Uint32(req.Data[20:24])
	return darwinLifetime(preferred, pltime), darwinLifetime(expire, vltime)
}

func darwinLifetime(expire int64, lifetime uint32) time.Time {
	if lifetime == darwinIn6InfiniteLifetime || expire <= 0 {
		return time.Time{}
	}
	return time.Unix(expire, 0)
}

type darwinSocketProber struct {
	ifFD int
	v6FD int
}

func newDarwinSocketProber() *darwinSocketProber {
	if fd, err := openDarwinSocket(unix.AF_INET6); err == nil {
		return &darwinSocketProber{ifFD: fd, v6FD: fd}
	}
	if fd, err := openDarwinSocket(unix.AF_INET); err == nil {
		return &darwinSocketProber{ifFD: fd, v6FD: -1}
	}
	return &darwinSocketProber{ifFD: -1, v6FD: -1}
}

func openDarwinSocket(family int) (int, error) {
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(family, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	return fd, err
}

func (p *darwinSocketProber) Close() {
	if p == nil {
		return
	}
	if p.ifFD >= 0 {
		_ = unix.Close(p.ifFD)
	}
	if p.v6FD >= 0 && p.v6FD != p.ifFD {
		_ = unix.Close(p.v6FD)
	}
	p.ifFD = -1
	p.v6FD = -1
}

func (p *darwinSocketProber) queryFunctionalType(ifName string) (uint32, error) {
	if p == nil || p.ifFD < 0 || ifName == "" {
		return darwinFunctionalTypeUnknown, unix.EBADF
	}
	var req darwinIfreq
	copy(req.Name[:unix.IFNAMSIZ-1], ifName)
	if err := darwinIoctl(p.ifFD, unix.SIOCGIFFUNCTIONALTYPE, unsafe.Pointer(&req)); err != nil {
		return darwinFunctionalTypeUnknown, err
	}
	return req.FunctionalType, nil
}

func (p *darwinSocketProber) functionalType(ifName string) (uint32, bool) {
	functionalType, err := p.queryFunctionalType(ifName)
	if err != nil {
		return darwinFunctionalTypeUnknown, false
	}
	return functionalType, true
}

func (p *darwinSocketProber) queryIPv6Flags(ifName string, ip netip.Addr) (uint32, error) {
	if p == nil || p.v6FD < 0 || ifName == "" || !ip.Is6() {
		return 0, unix.EBADF
	}
	flagsReq := prepareDarwinIn6Ifreq(ifName, ip)
	if err := darwinIoctl(p.v6FD, darwinSIOCGIFAFLAGIN6, unsafe.Pointer(&flagsReq)); err != nil {
		return 0, err
	}
	return parseDarwinIn6Flags(&flagsReq), nil
}

func (p *darwinSocketProber) queryIPv6Lifetime(ifName string, ip netip.Addr) (preferredUntil, validUntil time.Time, err error) {
	if p == nil || p.v6FD < 0 || ifName == "" || !ip.Is6() {
		return time.Time{}, time.Time{}, unix.EBADF
	}
	lifetimeReq := prepareDarwinIn6Ifreq(ifName, ip)
	if err := darwinIoctl(p.v6FD, darwinSIOCGIFALIFETIMEIN6, unsafe.Pointer(&lifetimeReq)); err != nil {
		return time.Time{}, time.Time{}, err
	}
	preferredUntil, validUntil = parseDarwinIn6Lifetime(&lifetimeReq)
	return preferredUntil, validUntil, nil
}

func darwinIPv6MetaFromFlags(flags uint32) darwinIPv6Meta {
	return darwinIPv6Meta{
		anycast:    flags&darwinIn6IFFAnycast != 0,
		clat46:     flags&darwinIn6IFFCLAT46 != 0,
		tentative:  flags&(darwinIn6IFFTentative|darwinIn6IFFDuplicated) != 0,
		deprecated: flags&(darwinIn6IFFDeprecated|darwinIn6IFFDetached) != 0,
	}
}

func (p *darwinSocketProber) ipv6Meta(ifName string, ip netip.Addr) (darwinIPv6Meta, bool) {
	if p == nil || p.v6FD < 0 || ifName == "" || !ip.Is6() {
		return darwinIPv6Meta{}, true
	}
	var meta darwinIPv6Meta
	flags, err := p.queryIPv6Flags(ifName, ip)
	if err != nil {
		if isDarwinVanishedAddrErr(err) {
			return darwinIPv6Meta{}, false
		}
	} else {
		meta = darwinIPv6MetaFromFlags(flags)
		if meta.anycast || meta.clat46 {
			return meta, true
		}
	}

	preferredUntil, validUntil, err := p.queryIPv6Lifetime(ifName, ip)
	if err != nil {
		if isDarwinVanishedAddrErr(err) {
			return darwinIPv6Meta{}, false
		}
		return meta, true
	}
	meta.preferredUntil = preferredUntil
	meta.validUntil = validUntil
	return meta, true
}

func isDarwinVanishedAddrErr(err error) bool {
	return errors.Is(err, unix.EADDRNOTAVAIL) || errors.Is(err, unix.ENXIO)
}

func darwinIoctl(fd int, req uint, arg unsafe.Pointer) error {
	_, _, errno := darwinLibSystemCall(ioctlAddress, uintptr(fd), uintptr(req), uintptr(arg))
	runtime.KeepAlive(arg)
	if errno != 0 {
		return errno
	}
	return nil
}

// x/sys/unix does not expose a generic pointer ioctl on Darwin (needed for
// SIOCGIFFUNCTIONALTYPE, SIOCGIFAFLAG_IN6, and SIOCGIFALIFETIME_IN6). Calling
// libSystem's ioctl through syscall.syscall preserves Darwin arm64 vararg ABI
// handling without requiring CGO.
//
//go:linkname darwinLibSystemCall syscall.syscall
//go:uintptrescapes
func darwinLibSystemCall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, errno syscall.Errno)

var ioctlAddress uintptr

//go:cgo_import_dynamic windshare_networkstate_ioctl ioctl "/usr/lib/libSystem.B.dylib"
