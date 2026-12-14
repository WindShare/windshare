package catalogflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/catalog"
)

func TestPageCursorStreamsOneGenerationToItsTerminalPage(t *testing.T) {
	instance := shareInstance(t, 70)
	directory := directoryID(t, 71)
	want := twoPageSnapshot(t, instance, directory, 72, "first", "second")
	pages := want.Pages()
	codec := newMemoryObjectCodec()
	objects := make([][]byte, len(pages))
	for index, page := range pages {
		object, err := codec.LoadPagePayload(context.Background(), page)
		if err != nil {
			t.Fatal(err)
		}
		objects[index] = object
	}
	var requests []ListRequest
	client, err := NewClient(ClientConfig{
		ShareInstance:        instance,
		MaxPagesPerDirectory: 2,
		Transport: PageTransportFunc(func(_ context.Context, request ListRequest) ([]byte, error) {
			requests = append(requests, request)
			return append([]byte(nil), objects[request.PageIndex()]...), nil
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	for index, wantPage := range pages {
		got, present, nextErr := cursor.Next(context.Background())
		if nextErr != nil || !present || got.Commitment() != wantPage.Commitment() {
			t.Fatalf("page %d = present %v commitment %x, err %v", index, present, got.Commitment(), nextErr)
		}
	}
	if _, present, err := cursor.Next(context.Background()); err != nil || present {
		t.Fatalf("post-terminal next = present %v, err %v", present, err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %d", len(requests))
	}
	if _, present := requests[0].Generation(); present || requests[0].PageIndex() != 0 {
		t.Fatalf("first request = %#v", requests[0])
	}
	secondGeneration, present := requests[1].Generation()
	if !present || secondGeneration != want.Generation() || requests[1].PageIndex() != 1 {
		t.Fatalf("second request = %#v", requests[1])
	}
	if err := cursor.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cursor.Close(); err != nil {
		t.Fatalf("idempotent close: %v", err)
	}
}

func TestPageCursorRejectsOmittedCountChangeAcrossPages(t *testing.T) {
	instance := shareInstance(t, 70)
	directory := directoryID(t, 71)
	want := twoPageSnapshot(t, instance, directory, 72, "first", "second")
	pages := want.Pages()
	mismatchedSecond, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: instance, DirectoryID: directory, Generation: want.Generation(),
		PageIndex: 1, PageCount: 2, Previous: pages[0].Commitment(), Entries: pages[1].Entries(), OmittedCount: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	codec := newMemoryObjectCodec()
	firstObj, err := codec.LoadPagePayload(context.Background(), pages[0])
	if err != nil {
		t.Fatal(err)
	}
	secondObj, err := codec.LoadPagePayload(context.Background(), mismatchedSecond)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(ClientConfig{
		ShareInstance: instance,
		Transport: PageTransportFunc(func(_ context.Context, request ListRequest) ([]byte, error) {
			if request.PageIndex() == 0 {
				return append([]byte(nil), firstObj...), nil
			}
			return append([]byte(nil), secondObj...), nil
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if _, present, err := cursor.Next(context.Background()); err != nil || !present {
		t.Fatalf("first page = present %v, err %v", present, err)
	}
	if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrPageConflict) {
		t.Fatalf("mismatched omitted count = %v, want ErrPageConflict", err)
	}
}

func TestPageCursorEnforcesOmittedLimitAndCrossPageOrderOnDemand(t *testing.T) {
	instance := shareInstance(t, 76)
	directory := directoryID(t, 77)
	generation := generationID(t, 78)

	t.Run("wire page with omittedCount exceeding directory limit is rejected on page 0", func(t *testing.T) {
		hostile := mustCBOR(t, catalogWireEnc, map[uint64]any{
			0: catalog.PagePayloadSchema, 1: instance.Bytes(), 2: directory.Bytes(), 3: generation.Bytes(),
			4: uint64(0), 5: uint64(1), 6: make([]byte, catalog.PageCommitmentBytes),
			7: [][]any{}, 8: uint64(catalog.MaxDirectoryEntries) + 1,
		})
		client, err := NewClient(ClientConfig{
			ShareInstance: instance,
			Transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
				return append([]byte(nil), hostile...), nil
			}),
			Verifier: CatalogPayloadDecoder{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrWireObject) {
			t.Fatalf("hostile omitted count error = %v, want ErrWireObject", err)
		}
	})

	t.Run("cumulative entries plus omittedCount exceeding directory limit is rejected", func(t *testing.T) {
		entryA, err := catalog.NewFileEntry(fileID(t, 79), "alpha", 1, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		entryB, err := catalog.NewFileEntry(fileID(t, 80), "beta", 1, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		page0, payload0, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: instance, DirectoryID: directory, Generation: generation,
			PageIndex: 0, PageCount: 2, Entries: []catalog.Entry{entryA},
			OmittedCount: catalog.MaxDirectoryEntries - 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, payload1, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: instance, DirectoryID: directory, Generation: generation,
			PageIndex: 1, PageCount: 2, Previous: page0.Commitment(), Entries: []catalog.Entry{entryB},
			OmittedCount: catalog.MaxDirectoryEntries - 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		client, err := NewClient(ClientConfig{
			ShareInstance: instance,
			Transport: PageTransportFunc(func(_ context.Context, request ListRequest) ([]byte, error) {
				if request.PageIndex() == 0 {
					return payload0.Bytes(), nil
				}
				return payload1.Bytes(), nil
			}),
			Verifier: CatalogPayloadDecoder{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
		if err != nil {
			t.Fatal(err)
		}
		if _, present, err := cursor.Next(context.Background()); err != nil || !present {
			t.Fatalf("page 0 = present %v, err %v", present, err)
		}
		if _, _, err := cursor.Next(context.Background()); !errors.Is(err, catalog.ErrPageLimit) {
			t.Fatalf("cumulative entries+omitted overflow = %v, want catalog.ErrPageLimit", err)
		}
	})

	t.Run("cross-page out-of-order entries are rejected", func(t *testing.T) {
		entryZ, err := catalog.NewFileEntry(fileID(t, 81), "zeta", 1, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		entryA, err := catalog.NewFileEntry(fileID(t, 82), "alpha", 1, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		page0, payload0, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: instance, DirectoryID: directory, Generation: generation,
			PageIndex: 0, PageCount: 2, Entries: []catalog.Entry{entryZ},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, payload1, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: instance, DirectoryID: directory, Generation: generation,
			PageIndex: 1, PageCount: 2, Previous: page0.Commitment(), Entries: []catalog.Entry{entryA},
		})
		if err != nil {
			t.Fatal(err)
		}
		client, err := NewClient(ClientConfig{
			ShareInstance: instance,
			Transport: PageTransportFunc(func(_ context.Context, request ListRequest) ([]byte, error) {
				if request.PageIndex() == 0 {
					return payload0.Bytes(), nil
				}
				return payload1.Bytes(), nil
			}),
			Verifier: CatalogPayloadDecoder{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
		if err != nil {
			t.Fatal(err)
		}
		if _, present, err := cursor.Next(context.Background()); err != nil || !present {
			t.Fatalf("page 0 = present %v, err %v", present, err)
		}
		if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrPageConflict) || !errors.Is(err, catalog.ErrPageSequence) {
			t.Fatalf("cross-page order error = %v, want ErrPageConflict + catalog.ErrPageSequence", err)
		}
	})
}

func TestPageCursorRejectsInvalidAdmissionAndState(t *testing.T) {
	instance := shareInstance(t, 73)
	directory := directoryID(t, 74)
	client, err := NewClient(ClientConfig{
		ShareInstance: instance,
		Transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
			return []byte{1}, nil
		}),
		Verifier: ObjectVerifierFunc(func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
			return VerifiedObject{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.OpenDirectoryPages(cancelled, directory, catalog.PageReadOnDemand); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled open = %v", err)
	}
	if _, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadMode(99)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid-mode open = %v", err)
	}
	if _, err := client.OpenDirectoryPages(context.Background(), catalog.DirectoryID{}, catalog.PageReadOnDemand); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero-directory open = %v", err)
	}
	cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cursor.Next(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled next = %v", err)
	}
	client.Stop()
	if _, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("open after stop = %v", err)
	}
	if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("next after stop = %v", err)
	}
	client.Stop()
	client.Close()
}

func TestPageCursorCloseCancelsItsFetchAndRejectsConcurrentNext(t *testing.T) {
	instance := shareInstance(t, 75)
	directory := directoryID(t, 76)
	started := make(chan struct{})
	var once sync.Once
	client, err := NewClient(ClientConfig{
		ShareInstance: instance,
		Transport: PageTransportFunc(func(ctx context.Context, _ ListRequest) ([]byte, error) {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return nil, ctx.Err()
		}),
		Verifier: &countingVerifier{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, nextErr := cursor.Next(context.Background())
		done <- nextErr
	}()
	<-started
	if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrPageCursorState) {
		t.Fatalf("concurrent next = %v", err)
	}
	if err := cursor.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled fetch = %v", err)
	}
	if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("next after close = %v", err)
	}
}

func TestPageCursorRejectsMutatedIdentityAndSuccessfulFetchAfterClose(t *testing.T) {
	instance := shareInstance(t, 92)
	directory := directoryID(t, 93)
	page := onePageSnapshot(t, instance, directory, 94, "file").Pages()[0]
	started := make(chan struct{})
	release := make(chan struct{})
	client, err := NewClient(ClientConfig{
		ShareInstance: instance,
		Transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
			close(started)
			<-release
			return []byte{1}, nil
		}),
		Verifier: ObjectVerifierFunc(func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
			return VerifiedPage(page), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	mutated := &pageCursor{client: client}
	if _, _, err := mutated.Next(context.Background()); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("mutated cursor identity = %v", err)
	}
	opened, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, nextErr := opened.Next(context.Background())
		done <- nextErr
	}()
	<-started
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrClientClosed) {
		t.Fatalf("successful fetch completed after cursor close: %v", err)
	}
}

func TestPageCursorSharesTheClientConcurrencyBudget(t *testing.T) {
	synctest.Test(t, testPageCursorSharesTheClientConcurrencyBudget)
}

func testPageCursorSharesTheClientConcurrencyBudget(t *testing.T) {
	instance := shareInstance(t, 77)
	firstDirectory := directoryID(t, 78)
	secondDirectory := directoryID(t, 79)
	started := make(chan struct{})
	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: 1,
		Transport: PageTransportFunc(func(ctx context.Context, _ ListRequest) ([]byte, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}),
		Verifier: &countingVerifier{},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := client.OpenDirectoryPages(context.Background(), firstDirectory, catalog.PageReadOnDemand)
	second, _ := client.OpenDirectoryPages(context.Background(), secondDirectory, catalog.PageReadOnDemand)
	done := make(chan error, 1)
	go func() {
		_, _, nextErr := first.Next(context.Background())
		done <- nextErr
	}()
	<-started
	waitNext := func(ctx context.Context) <-chan error {
		result := make(chan error, 1)
		go func() { _, _, err := second.Next(ctx); result <- err }()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("second cursor did not wait: %v", err)
		default:
		}
		return result
	}
	ctx, cancel := context.WithCancel(context.Background())
	waiting := waitNext(ctx)
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: %v", err)
	}
	waiting = waitNext(context.Background())
	client.Stop()
	if err := <-waiting; !errors.Is(err, ErrClientClosed) {
		t.Fatalf("stopped wait: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrClientClosed) || errors.Is(err, context.Canceled) {
		t.Fatalf("stopped fetch = %v, want ErrClientClosed without context.Canceled", err)
	}
	client.Close()
}

func TestPageCursorEnforcesPageAndObjectBoundaries(t *testing.T) {
	instance := shareInstance(t, 80)
	directory := directoryID(t, 81)
	twoPages := twoPageSnapshot(t, instance, directory, 82, "first", "second").Pages()
	codec := newMemoryObjectCodec()
	firstObject, err := codec.LoadPagePayload(context.Background(), twoPages[0])
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(ClientConfig{
		ShareInstance: instance, MaxPagesPerDirectory: 1,
		Transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
			return append([]byte(nil), firstObject...), nil
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	cursor, _ := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if _, present, err := cursor.Next(context.Background()); err != nil || !present {
		t.Fatalf("first page = present %v, err %v", present, err)
	}
	if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrClientBudget) {
		t.Fatalf("page budget = %v", err)
	}
	client.Close()

	for name, object := range map[string][]byte{
		"empty":     nil,
		"oversized": make([]byte, 3),
	} {
		t.Run(name, func(t *testing.T) {
			limited, err := NewClient(ClientConfig{
				ShareInstance: instance, MaxObjectBytes: 2,
				Transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
					return object, nil
				}),
				Verifier: &countingVerifier{},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(limited.Close)
			pageCursor, _ := limited.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
			if _, _, err := pageCursor.Next(context.Background()); !errors.Is(err, ErrClientBudget) {
				t.Fatalf("object budget = %v", err)
			}
		})
	}
}

func TestPageCursorPropagatesTransportVerificationIdentityAndDirectoryFailures(t *testing.T) {
	instance := shareInstance(t, 83)
	directory := directoryID(t, 84)
	transportFailure := errors.New("transport unavailable")
	verificationFailure := errors.New("authentication failed")
	validPage := onePageSnapshot(t, instance, directory, 85, "file").Pages()[0]
	wrongPage := onePageSnapshot(t, instance, directoryID(t, 86), 87, "wrong").Pages()[0]
	directoryFailure := mustDirectoryFailure(t, instance, directory, 88, DirectoryCodePermanentIO, false)

	tests := []struct {
		name      string
		transport PageTransport
		verifier  ObjectVerifier
		want      error
	}{
		{
			name: "transport", want: transportFailure,
			transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
				return nil, transportFailure
			}),
			verifier: &countingVerifier{},
		},
		{
			name: "verification", want: verificationFailure,
			transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
				return []byte{1}, nil
			}),
			verifier: ObjectVerifierFunc(func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
				return VerifiedObject{}, verificationFailure
			}),
		},
		{
			name: "identity", want: ErrResponseIdentity,
			transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
				return []byte{1}, nil
			}),
			verifier: ObjectVerifierFunc(func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
				return VerifiedPage(wrongPage), nil
			}),
		},
		{
			name: "directory failure", want: directoryFailure,
			transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
				return []byte{1}, nil
			}),
			verifier: ObjectVerifierFunc(func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
				return VerifiedFailure(directoryFailure), nil
			}),
		},
		{
			name: "valid", want: nil,
			transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
				return []byte{1}, nil
			}),
			verifier: ObjectVerifierFunc(func(context.Context, catalog.ShareInstance, ListRequest, []byte) (VerifiedObject, error) {
				return VerifiedPage(validPage), nil
			}),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, err := NewClient(ClientConfig{
				ShareInstance: instance, Transport: test.transport, Verifier: test.verifier,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
			if err != nil {
				t.Fatal(err)
			}
			_, present, err := cursor.Next(context.Background())
			if test.want == nil {
				if err != nil || !present {
					t.Fatalf("valid next = present %v, err %v", present, err)
				}
				return
			}
			if !errors.Is(err, test.want) {
				t.Fatalf("next error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestPageCursorRejectsBrokenPageChainsWithoutAdvancing(t *testing.T) {
	instance := shareInstance(t, 89)
	directory := directoryID(t, 90)
	valid := twoPageSnapshot(t, instance, directory, 91, "first", "second").Pages()
	wrongPreviousSnapshot := twoPageSnapshot(t, instance, directory, 92, "other", "tail")
	wrongPrevious := wrongPreviousSnapshot.Pages()[1]

	responses := []catalog.CatalogPage{valid[0], wrongPrevious}
	client, err := NewClient(ClientConfig{
		ShareInstance: instance,
		Transport: PageTransportFunc(func(context.Context, ListRequest) ([]byte, error) {
			return []byte{1}, nil
		}),
		Verifier: ObjectVerifierFunc(func(_ context.Context, _ catalog.ShareInstance, request ListRequest, _ []byte) (VerifiedObject, error) {
			page := responses[request.PageIndex()]
			if request.PageIndex() == 1 {
				// Keep the authenticated generation and request identity valid so the
				// cursor itself must reject the broken commitment chain.
				page = catalogPageWithChain(t, page, valid[0].Generation(), valid[0].PageIndex()+1, wrongPrevious.Previous())
			}
			return VerifiedPage(page), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	cursor, _ := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
	if _, _, err := cursor.Next(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cursor.Next(context.Background()); !errors.Is(err, ErrPageConflict) {
		t.Fatalf("broken chain = %v", err)
	}
}

func TestPageCursorClientStopReturnsErrClientClosedDeterministically(t *testing.T) {
	t.Run("pipelined take interrupted by Client.Stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			instance := shareInstance(t, 210)
			directory := directoryID(t, 211)
			pages := multiPageSnapshot(t, instance, directory, 212, 6).Pages()
			codec := newMemoryObjectCodec()

			page1Blocked := make(chan struct{})
			var page1Once sync.Once
			client, err := NewClient(ClientConfig{
				ShareInstance:      instance,
				MaxConcurrentLoads: 4,
				Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
					if request.PageIndex() == 0 {
						return codec.LoadPagePayload(ctx, pages[0])
					}
					if request.PageIndex() == 1 {
						page1Once.Do(func() { close(page1Blocked) })
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}),
				Verifier: codec,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadContinuous)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cursor.Close() }()

			if _, ok, err := cursor.Next(context.Background()); err != nil || !ok {
				t.Fatalf("page 0 = (%v, %v)", ok, err)
			}
			<-page1Blocked

			nextDone := make(chan error, 1)
			go func() {
				_, _, nextErr := cursor.Next(context.Background())
				nextDone <- nextErr
			}()
			synctest.Wait()

			client.Stop()
			synctest.Wait()
			if err := <-nextDone; !errors.Is(err, ErrClientClosed) || errors.Is(err, context.Canceled) {
				t.Fatalf("pipelined Next after Client.Stop = %v, want ErrClientClosed without context.Canceled", err)
			}
		})
	})

	t.Run("verifier calling Client.Stop does not commit page", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			mode      catalog.PageReadMode
			stopIndex uint32
		}{
			{name: "direct page 0", mode: catalog.PageReadOnDemand, stopIndex: 0},
			{name: "pipelined page 1", mode: catalog.PageReadContinuous, stopIndex: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				instance := shareInstance(t, 213)
				directory := directoryID(t, 214)
				pages := multiPageSnapshot(t, instance, directory, 215, 4).Pages()
				codec := newMemoryObjectCodec()

				var client *Client
				var err error
				client, err = NewClient(ClientConfig{
					ShareInstance:      instance,
					MaxConcurrentLoads: 4,
					Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
						return codec.LoadPagePayload(ctx, pages[request.PageIndex()])
					}),
					Verifier: ObjectVerifierFunc(func(
						ctx context.Context,
						share catalog.ShareInstance,
						request ListRequest,
						object []byte,
					) (VerifiedObject, error) {
						if request.PageIndex() == tc.stopIndex {
							client.Stop()
						}
						return codec.Verify(ctx, share, request, object)
					}),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()

				cursor, err := client.OpenDirectoryPages(context.Background(), directory, tc.mode)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = cursor.Close() }()

				for index := uint32(0); index < tc.stopIndex; index++ {
					if _, ok, nextErr := cursor.Next(context.Background()); nextErr != nil || !ok {
						t.Fatalf("page %d = (%v, %v)", index, ok, nextErr)
					}
				}
				if _, ok, nextErr := cursor.Next(context.Background()); ok ||
					!errors.Is(nextErr, ErrClientClosed) || errors.Is(nextErr, context.Canceled) {
					t.Fatalf("Next after verifier Client.Stop = (ok=%v, err=%v), want ErrClientClosed", ok, nextErr)
				}
			})
		}
	})

	t.Run("caller context cancellation retains precedence over Client.Stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			instance := shareInstance(t, 216)
			directory := directoryID(t, 217)
			pages := multiPageSnapshot(t, instance, directory, 218, 4).Pages()
			codec := newMemoryObjectCodec()

			page1Blocked := make(chan struct{})
			var page1Once sync.Once
			client, err := NewClient(ClientConfig{
				ShareInstance:      instance,
				MaxConcurrentLoads: 4,
				Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
					if request.PageIndex() == 0 {
						return codec.LoadPagePayload(ctx, pages[0])
					}
					if request.PageIndex() == 1 {
						page1Once.Do(func() { close(page1Blocked) })
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}),
				Verifier: codec,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadContinuous)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cursor.Close() }()

			if _, ok, err := cursor.Next(context.Background()); err != nil || !ok {
				t.Fatalf("page 0 = (%v, %v)", ok, err)
			}
			<-page1Blocked

			callerCtx, callerCancel := context.WithCancel(context.Background())
			nextDone := make(chan error, 1)
			go func() {
				_, _, nextErr := cursor.Next(callerCtx)
				nextDone <- nextErr
			}()
			synctest.Wait()

			callerCancel()
			client.Stop()
			synctest.Wait()
			if err := <-nextDone; !errors.Is(err, context.Canceled) || errors.Is(err, ErrClientClosed) {
				t.Fatalf("caller-canceled Next with Client.Stop = %v, want context.Canceled", err)
			}
		})
	})
}

func catalogPageWithChain(
	t *testing.T,
	page catalog.CatalogPage,
	generation catalog.DirectoryGeneration,
	index uint32,
	previous catalog.PageCommitment,
) catalog.CatalogPage {
	t.Helper()
	changed, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: page.ShareInstance(),
		DirectoryID:   page.DirectoryID(),
		Generation:    generation,
		PageIndex:     index,
		PageCount:     page.PageCount(),
		Previous:      previous,
		Entries:       page.Entries(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return changed
}
