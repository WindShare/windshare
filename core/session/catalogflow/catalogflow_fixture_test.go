package catalogflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
)

type DirectoryResult struct {
	Snapshot catalog.DirectorySnapshot
	Failure  *DirectoryFailure
}

func SnapshotResult(snapshot catalog.DirectorySnapshot) DirectoryResult {
	return DirectoryResult{Snapshot: snapshot}
}

func FailureResult(failure DirectoryFailure) DirectoryResult {
	return DirectoryResult{Failure: &failure}
}

type ObjectVerifierFunc func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error)

func (f ObjectVerifierFunc) Verify(
	ctx context.Context,
	instance catalog.ShareInstance,
	request ListRequest,
	object []byte,
) (VerifiedObject, error) {
	return f(ctx, instance, request, object)
}

func withFailure(failure DirectoryFailure, mutate func(*DirectoryFailure)) DirectoryFailure {
	mutate(&failure)
	return failure
}

type PageTransportFunc func(context.Context, ListRequest) ([]byte, error)

func (f PageTransportFunc) FetchPage(ctx context.Context, request ListRequest) ([]byte, error) {
	return f(ctx, request)
}

type countingVerifier struct{ calls int }

func (v *countingVerifier) Verify(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
	v.calls++
	return VerifiedObject{}, nil
}

type cancellingTransport struct {
	once      sync.Once
	started   chan struct{}
	cancelled chan struct{}
}

func (t *cancellingTransport) FetchPage(ctx context.Context, _ ListRequest) ([]byte, error) {
	t.once.Do(func() { close(t.started) })
	<-ctx.Done()
	close(t.cancelled)
	return nil, ctx.Err()
}

func assertWaiterCount(t *testing.T, client *Client, directory catalog.DirectoryID, count int) {
	t.Helper()
	synctest.Wait()
	client.mu.Lock()
	defer client.mu.Unlock()
	call := client.inflight[directory]
	if call == nil {
		t.Fatal("directory has no shared fetch")
	}
	if call.waiters != count {
		t.Fatalf("shared fetch waiters=%d, want %d", call.waiters, count)
	}
}

type recordingSource struct {
	mu      sync.Mutex
	results map[catalog.DirectoryID]DirectoryResult
	calls   map[catalog.DirectoryID]int
}

func (s *recordingSource) LoadDirectory(ctx context.Context, directory catalog.DirectoryID) (DirectoryResult, error) {
	if err := ctx.Err(); err != nil {
		return DirectoryResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = make(map[catalog.DirectoryID]int)
	}
	s.calls[directory]++
	result, ok := s.results[directory]
	if !ok {
		return DirectoryResult{}, fmt.Errorf("unexpected directory %x", directory)
	}
	return result, nil
}

func (s *recordingSource) CallCount(directory catalog.DirectoryID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[directory]
}

type memoryObjectCodec struct {
	mu      sync.Mutex
	objects map[string]VerifiedObject
}

func newMemoryObjectCodec() *memoryObjectCodec {
	return &memoryObjectCodec{objects: make(map[string]VerifiedObject)}
}

func (c *memoryObjectCodec) LoadPagePayload(_ context.Context, page catalog.CatalogPage) ([]byte, error) {
	key := append([]byte{1}, page.Commitment().Bytes()...)
	c.mu.Lock()
	c.objects[string(key)] = VerifiedPage(page)
	c.mu.Unlock()
	return key, nil
}

func (c *memoryObjectCodec) LoadFailurePayload(_ context.Context, failure DirectoryFailure) ([]byte, error) {
	key := append([]byte{2}, failure.AttemptID.Bytes()...)
	c.mu.Lock()
	c.objects[string(key)] = VerifiedFailure(failure)
	c.mu.Unlock()
	return key, nil
}

func (c *memoryObjectCodec) Verify(
	_ context.Context,
	_ catalog.ShareInstance,
	_ ListRequest,
	encoded []byte,
) (VerifiedObject, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	object, ok := c.objects[string(encoded)]
	if !ok {
		return VerifiedObject{}, errors.New("object authentication failed")
	}
	return object, nil
}

type serviceTransport struct {
	source        *recordingSource
	codec         *memoryObjectCodec
	beforeSecond  <-chan struct{}
	secondReached chan struct{}
	once          sync.Once
	mu            sync.Mutex
	calls         int
}

func (t *serviceTransport) FetchPage(ctx context.Context, request ListRequest) ([]byte, error) {
	t.mu.Lock()
	t.calls++
	call := t.calls
	t.mu.Unlock()
	if call == 2 && t.beforeSecond != nil {
		t.once.Do(func() { close(t.secondReached) })
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.beforeSecond:
		}
	}
	result, err := t.source.LoadDirectory(ctx, request.DirectoryID())
	if err != nil {
		return nil, err
	}
	if result.Failure != nil {
		return t.codec.LoadFailurePayload(ctx, *result.Failure)
	}
	page, found := result.Snapshot.Page(request.PageIndex())
	if !found {
		return nil, ErrPageOutOfRange
	}
	return t.codec.LoadPagePayload(ctx, page)
}

func (t *serviceTransport) CallCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

func twoPageSnapshot(t *testing.T, instance catalog.ShareInstance, directory catalog.DirectoryID, generationByte byte, firstName, secondName string) catalog.DirectorySnapshot {
	t.Helper()
	generation := generationID(t, generationByte)
	firstEntry, err := catalog.NewFileEntry(fileID(t, generationByte+1), firstName, 1, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: instance, DirectoryID: directory, Generation: generation,
		PageIndex: 0, PageCount: 2, Entries: []catalog.Entry{firstEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	secondEntry, err := catalog.NewFileEntry(fileID(t, generationByte+2), secondName, 2, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: instance, DirectoryID: directory, Generation: generation,
		PageIndex: 1, PageCount: 2, Previous: first.Commitment(), Entries: []catalog.Entry{secondEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := catalog.NewDirectorySnapshot([]catalog.CatalogPage{first, second})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func onePageSnapshot(t *testing.T, instance catalog.ShareInstance, directory catalog.DirectoryID, generationByte byte, name string) catalog.DirectorySnapshot {
	t.Helper()
	generation := generationID(t, generationByte)
	entry, err := catalog.NewFileEntry(fileID(t, generationByte+1), name, 1, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: instance, DirectoryID: directory, Generation: generation,
		PageIndex: 0, PageCount: 1, Entries: []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := catalog.NewDirectorySnapshot([]catalog.CatalogPage{page})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func mustDirectoryFailure(t *testing.T, instance catalog.ShareInstance, directory catalog.DirectoryID, attemptByte byte, code uint16, retryable bool) DirectoryFailure {
	t.Helper()
	failure := DirectoryFailure{
		ShareInstance: instance, DirectoryID: directory, AttemptID: scanAttemptID(t, attemptByte), Code: code,
		Retryable: retryable,
	}
	if retryable {
		failure.RetryAfter = time.Second
	}
	checked, err := NewDirectoryFailure(failure)
	if err != nil {
		t.Fatal(err)
	}
	return checked
}

func fixedIdentity(first byte) []byte {
	result := make([]byte, catalog.IdentityBytes)
	for index := range result {
		result[index] = first + byte(index)
	}
	return result
}

func shareInstance(t *testing.T, first byte) catalog.ShareInstance {
	t.Helper()
	value, err := catalog.ShareInstanceFromBytes(fixedIdentity(first))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func directoryID(t *testing.T, first byte) catalog.DirectoryID {
	t.Helper()
	value, err := catalog.DirectoryIDFromBytes(fixedIdentity(first))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func fileID(t *testing.T, first byte) catalog.FileID {
	t.Helper()
	value, err := catalog.FileIDFromBytes(fixedIdentity(first))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func generationID(t *testing.T, first byte) catalog.DirectoryGeneration {
	t.Helper()
	value, err := catalog.DirectoryGenerationFromBytes(fixedIdentity(first))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func scanAttemptID(t *testing.T, first byte) catalog.ScanAttemptID {
	t.Helper()
	value, err := catalog.ScanAttemptIDFromBytes(fixedIdentity(first))
	if err != nil {
		t.Fatal(err)
	}
	return value
}
