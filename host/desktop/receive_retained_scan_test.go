package desktop

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/recovery"
)

func TestRetainedScanNoticeTracksOnlyCurrentScan(t *testing.T) {
	var scanErr error
	app := newApplication("scan-session", dependencies{
		close: func(context.Context) error { return nil },
		log:   func(string, any) {},
		listRetainedReceives: func(context.Context, string) (recovery.Snapshot, error) {
			return recovery.Snapshot{}, scanErr
		},
	})
	t.Cleanup(func() { _ = app.close() })
	root := t.TempDir()
	refresh := func(err error) (Snapshot, Snapshot) {
		t.Helper()
		scanErr = err
		reply := app.execute(Request{ID: "refresh", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: root}})
		if reply.Error != nil || reply.Snapshot == nil {
			t.Fatalf("refresh: %+v", reply.Error)
		}
		app.work.Wait()
		return *reply.Snapshot, app.snapshot()
	}

	denied := errors.New("permission denied: private path")
	started, failed := refresh(denied)
	if started.RetainedScanError != nil || failed.RetainedScanError == nil || failed.RetainedScanError.Code != "retained_scan_failed" || failed.Revision <= started.Revision {
		t.Fatalf("missing scan failure on otherwise unchanged inventory: %+v", failed)
	}
	if _, duplicate := refresh(denied); duplicate.Revision != failed.Revision {
		t.Fatalf("same failure published a new revision: %d", duplicate.Revision)
	}
	retrying, recovered := refresh(nil)
	if retrying.RetainedScanError == nil || recovered.RetainedScanError != nil || recovered.Revision <= retrying.Revision {
		t.Fatal("only a completed retry should clear the previous failure")
	}
	refresh(denied)
	missingRootCause, ok := output.SealFailure(fs.ErrNotExist, output.FailureDiagnostic{
		Stage:              output.FailureDestinationBinding,
		DestinationBinding: output.DestinationBindingNotFound,
	})
	if !ok {
		t.Fatal("seal missing root diagnostic")
	}
	if _, empty := refresh(recovery.DestinationFailure(missingRootCause)); empty.RetainedScanError != nil {
		t.Fatal("a missing directory represents an empty inventory")
	}
	refresh(denied)
	root = t.TempDir()
	if changed, _ := refresh(nil); changed.RetainedScanError != nil {
		t.Fatal("old directory failure followed the new destination")
	}
}
