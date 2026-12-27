package nativepeer

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/internal/testloopback"
)

func testSocketAuthority(t *testing.T, capacity int) *socketauthority.Authority {
	t.Helper()
	authority := socketauthority.New(testSocketConfig(capacity))
	t.Cleanup(func() { _ = authority.Close() })
	return authority
}

func testSocketConfig(capacity int) socketauthority.Config {
	return socketauthority.Config{
		UDPCapacity:  capacity,
		ListenPacket: testloopback.ListenPacketAs,
		ListenTCP:    testloopback.ListenTCPAs,
	}
}

func newTestConnectivity(t *testing.T, config Config) *NativePeerConnectivity {
	t.Helper()
	if config.Admission == nil {
		config.Admission = NewAdmission(AdmissionClock{})
	}
	native, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := native.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return native
}

func TestConnectivityRequiresExplicitCapacity(t *testing.T) {
	if native, err := New(Config{}); native != nil || !errors.Is(err, ErrCapacityRequired) {
		t.Fatalf("missing capacity accepted: native=%v err=%v", native, err)
	}
}
