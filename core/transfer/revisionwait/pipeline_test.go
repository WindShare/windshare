package revisionwait

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestPipelineBoundsRecoveryProbesByGeneration(t *testing.T) {
	var pipeline Pipeline[error]
	session := waitTestID[protocolsession.ProtocolSessionID](1)
	next := waitTestID[protocolsession.ProtocolSessionID](2)
	record := func(err error) { t.Errorf("release failed: %v", err) }
	deny := func(owner protocolsession.ProtocolSessionID, delay time.Duration) {
		t.Helper()
		pipeline.Start(owner, func() *error { return nil }, record)
		if !pipeline.Constrain(owner, owner, waitTestSignal(t, owner, delay)) {
			t.Fatal("overlapping denial did not throttle releases")
		}
		pipeline.AwaitSession(owner, record)
	}
	expectSerial := func(owner protocolsession.ProtocolSessionID, files int) {
		t.Helper()
		for i := range files {
			if mode := pipeline.NextRelease(owner); mode != Inline {
				t.Fatalf("file %d unexpectedly resumed overlap", i)
			}
		}
	}

	deny(session, MinimumRetryHint)
	expectSerial(session, serialFilesBeforeProbe)
	if pipeline.NextRelease(session) != ResumeBackground || pipeline.NextRelease(session) != Background {
		t.Fatal("temporary pressure disabled overlap for the rest of the transfer")
	}
	deny(session, MinimumRetryHint)
	expectSerial(session, 3*serialFilesBeforeProbe)
	if pipeline.NextRelease(next) != ResumeBackground {
		t.Fatal("replacement generation inherited the old limit")
	}
	deny(next, MaximumRetryHint)
	expectSerial(next, 3*serialFilesBeforeProbe)
}

func TestMaxBackoffRespectsCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := waitTestID[protocolsession.ProtocolSessionID](1)
		waiter, err := NewWaiter(Config{WatchSession: WatchLifetime(session, t.Context())})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), MaximumRetryHint+DefaultAdditiveJitterLimit+time.Millisecond)
		defer cancel()
		if !waiter.CanAffordMaxBackoff(ctx) {
			t.Fatal("ample time should permit overlap")
		}
		time.Sleep(time.Millisecond)
		if waiter.CanAffordMaxBackoff(ctx) {
			t.Fatal("an exact fit leaves no time to retry")
		}
	})
}
