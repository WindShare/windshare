package receive

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/link"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/engine/internal/task"
)

func validSessionCapability(t *testing.T) link.Link {
	t.Helper()
	pub := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	secret := make([]byte, link.ReadSecretBytes)
	secret[0] = 0x19
	capLink, err := link.NewSenderAuthenticated(secret, pub, []string{"https://relay.example"})
	if err != nil {
		t.Fatalf("new capability: %v", err)
	}
	return capLink
}

func makeTestCatalogPage(t *testing.T, dir catalog.DirectoryID, pageIndex uint32, fileName string, terminal bool) catalog.CatalogPage {
	t.Helper()
	var inst catalog.ShareInstance
	inst[0] = 0x55
	var gen catalog.DirectoryGeneration
	gen[0] = 0x01
	var fid catalog.FileID
	fid[0] = byte(pageIndex + 1)
	entry, err := catalog.NewFileEntry(fid, fileName, 1024, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("new file entry: %v", err)
	}
	pageCount := pageIndex + 1
	if !terminal {
		pageCount = pageIndex + 2
	}
	page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: inst,
		DirectoryID:   dir,
		Generation:    gen,
		PageIndex:     pageIndex,
		PageCount:     pageCount,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatalf("new catalog page: %v", err)
	}
	return page
}

func TestSessionValidationStateAndOutcomeClassification(t *testing.T) {
	if _, err := NewSession(SessionRequest{}, Dependencies{}); err == nil {
		t.Fatalf("expected invalid request error for empty capability")
	}
	capLink := validSessionCapability(t)
	if _, err := NewSession(SessionRequest{Capability: capLink, WaitTimeout: -time.Second}, Dependencies{}); err == nil {
		t.Fatalf("expected invalid request error for negative timeout")
	}

	s, err := NewSession(SessionRequest{
		Capability:   capLink,
		Connectivity: ConnectivityAuto,
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.cancel()

	var notifications int
	s.mu.Lock()
	s.notify = func() { notifications++ }
	s.mu.Unlock()

	if snap := s.Snapshot(); snap.State != SessionConnecting {
		t.Fatalf("initial state = %v, want connecting", snap.State)
	}
	s.setState(SessionConnected)
	s.setState(SessionConnected) // duplicate ignored
	s.setContentPath(ContentPathDirect)
	s.setContentPath(ContentPathDirect) // duplicate ignored
	if notifications != 2 {
		t.Fatalf("expected 2 notifications, got %d", notifications)
	}
	if snap := s.Snapshot(); snap.State != SessionConnected || snap.ContentPath != ContentPathDirect {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Scan progress ignores directories outside an active browse (e.g. background
	// TransferJob subdirectory walks) and clears when the browse ends.
	var dirA, bgDir catalog.DirectoryID
	dirA[0] = 0x0A
	bgDir[0] = 0x0B
	_ = s.observeCatalogScanProgress(context.Background(), receiversession.CatalogScanProgress{
		DirectoryID:       bgDir,
		DiscoveredEntries: 1,
	})
	if snap := s.Snapshot(); snap.ScanProgress != nil {
		t.Fatalf("expected non-browsed scan progress to be ignored, got %+v", snap.ScanProgress)
	}
	finishBrowse := s.beginBrowseScan(dirA)
	_ = s.observeCatalogScanProgress(context.Background(), receiversession.CatalogScanProgress{
		DirectoryID:       bgDir,
		DiscoveredEntries: 1,
	})
	if snap := s.Snapshot(); snap.ScanProgress != nil {
		t.Fatalf("expected unrelated directory scan progress during browse to be ignored, got %+v", snap.ScanProgress)
	}
	_ = s.observeCatalogScanProgress(context.Background(), receiversession.CatalogScanProgress{
		DirectoryID:       dirA,
		DiscoveredEntries: 50,
	})
	if snap := s.Snapshot(); snap.ScanProgress == nil || snap.ScanProgress.DiscoveredEntries != 50 {
		t.Fatalf("expected scan progress 50, got %+v", snap.ScanProgress)
	}
	finishBrowse()
	if snap := s.Snapshot(); snap.ScanProgress != nil {
		t.Fatalf("expected cleared scan progress, got %+v", snap.ScanProgress)
	}

	// Outcome classification branches.
	if out, cls := s.classifySessionOutcome(nil, nil, false, errors.New("cleanup")); out != task.OutcomeFailed || cls != task.FailureLocal {
		t.Fatalf("cleanup failure classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(context.Canceled, nil, false, nil); out != task.OutcomeCancelled || cls != task.FailureNone {
		t.Fatalf("canceled classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, nil, true, nil); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("stopped classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, errors.New("boom"), false, nil); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("error classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, nil, false, nil); out != task.OutcomeStopped || cls != task.FailureNone {
		t.Fatalf("clean stop classification = (%v, %v)", out, cls)
	}

	s.finishState(nil, relayset.ErrReceiverShareStopped, true)
	if err := s.unavailableError(); !errors.Is(err, relayset.ErrReceiverShareStopped) {
		t.Fatalf("expected share stopped error, got %v", err)
	}
	comp := s.sessionCompletion(nil, task.OutcomeFailed, task.FailureNetwork, nil, nil, downloadmetrics.Snapshot{Final: true})
	if !comp.Value.ShareStopped || !errors.Is(comp.Err, ErrSessionUnavailable) {
		t.Fatalf("unexpected sessionCompletion: %+v", comp)
	}
	if snap := s.MetricsSnapshot(true); !snap.Final {
		t.Fatalf("expected final metrics snapshot")
	}
}

func TestSessionBrowseCacheLRUAndActivePathDetection(t *testing.T) {
	capLink := validSessionCapability(t)
	s, err := NewSession(SessionRequest{
		Capability:   capLink,
		Connectivity: ConnectivityRelayOnly,
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.cancel()

	// Fill past maxBrowseCacheDirs to exercise LRU eviction.
	for i := range maxBrowseCacheDirs + 3 {
		var dir catalog.DirectoryID
		dir[0] = byte(i + 1)
		page := makeTestCatalogPage(t, dir, 0, "file.bin", true)
		s.storeBrowsePages(dir, []catalog.CatalogPage{page}, page.EstimatedMemoryBytes())
	}
	if len(s.browseCache) > maxBrowseCacheDirs {
		t.Fatalf("browseCache exceeded limit: %d > %d", len(s.browseCache), maxBrowseCacheDirs)
	}

	var newestDir catalog.DirectoryID
	newestDir[0] = byte(maxBrowseCacheDirs + 3)
	cached, ok := s.cachedBrowsePage(newestDir, 0)
	if !ok || cached.PageCount != 1 || cached.HasMore() || len(cached.Entries) != 1 {
		t.Fatalf("expected cached hit for newest dir, got ok=%v page=%+v", ok, cached)
	}
	if _, miss := s.cachedBrowsePage(newestDir, 5); miss {
		t.Fatalf("expected cache miss for out-of-range page")
	}

	// Verify activePathFromActivity across Direct, Relay, Direct+Relay, and stale entries.
	now := time.Now()
	if p := activePathFromActivity(nil, now); p != 0 {
		t.Fatalf("expected 0 path for empty activity, got %v", p)
	}
	stale := []transferlanes.ContentActivity{{
		Route:         transferlanes.RouteDirect,
		AdmittedLanes: 1,
		UsefulBytes:   1024,
		LastUsefulAt:  now.Add(-time.Minute),
	}}
	if p := activePathFromActivity(stale, now); p != 0 {
		t.Fatalf("expected 0 path for stale activity, got %v", p)
	}
	directOnly := []transferlanes.ContentActivity{{
		Route:         transferlanes.RouteDirect,
		AdmittedLanes: 1,
		UsefulBytes:   1024,
		LastUsefulAt:  now,
	}}
	if p := activePathFromActivity(directOnly, now); p != ContentPathDirect {
		t.Fatalf("expected direct path, got %v", p)
	}
	both := append(directOnly, transferlanes.ContentActivity{
		Route:         transferlanes.RouteRelay,
		AdmittedLanes: 1,
		UsefulBytes:   512,
		LastUsefulAt:  now,
	})
	if p := activePathFromActivity(both, now); p != ContentPathDirectAndRelay {
		t.Fatalf("expected direct+relay path, got %v", p)
	}
}
