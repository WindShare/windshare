package account

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
)

func TestDenialRecoveryUsesKnownAccountReasons(t *testing.T) {
	for reason, want := range map[string]FailureCode{
		"credentials":        FailureInvalidDeviceCredential,
		"account_blocked":    FailureAccountBlocked,
		"credential_revoked": FailureCredentialRevoked,
		"credential_owner":   FailureCredentialOwner,
		"unknown_account":    FailureUnknownAccount,
		"username_taken":     FailureUsernameTaken,
		"other":              FailureDenied,
		"":                   FailureDenied,
	} {
		refusal := &fault{Kind: "denied", Reason: reason}
		for _, err := range []error{refusal, errors.Join(refusal, errWriteDenied)} {
			if got := DescribeFailure(err).Code; got != want {
				t.Errorf("denial %q = %q, want %q", reason, got, want)
			}
		}
	}
}

func TestStorageFailurePreservesSourceAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	corrupt := FileStore{Path: path}
	dir := FileStore{Path: t.TempDir()}
	for _, test := range []struct {
		store FileStore
		want  StorageKind
	}{
		{corrupt, StorageInvalid}, {dir, StorageWrongType},
	} {
		_, err := test.store.Load(t.Context())
		if got := DescribeFailure(err).Storage; got.Kind != test.want || got.Path != test.store.Path {
			t.Fatalf("load %v: %v (%v)", test.store, got, err)
		}
	}
	for _, test := range []struct {
		err  error
		want StorageKind
	}{
		{fmt.Errorf("%w: %w", ErrInvalidState, serviceauthority.ErrSignature), StorageSignature},
		{errIssuerMismatch, StorageIssuerMismatch},
		{fmt.Errorf("%w: %w", ErrUnreadableState, fs.ErrPermission), StorageReadDenied},
		{fmt.Errorf("%w: %w", errWriteDenied, fs.ErrPermission), StorageWriteDenied},
		{storeFailure(errSaveState, syscall.ENOSPC), StorageFull},
		{storeFailure(errReadState, errors.New("temporary")), StorageReadFailed},
		{storeFailure(errSaveState, errors.New("temporary")), StorageWriteFailed},
	} {
		got := DescribeFailure(test.err).Storage
		if got.Kind != test.want || got.Path != "" || DescribeFailure(test.err).Code != FailureStorage {
			t.Errorf("%v described as %+v, want %v", test.err, got, test.want)
		}
	}
	for _, err := range []error{serviceauthority.ErrSignature, ErrSuperseded, &url.Error{Err: &fs.PathError{Path: path, Err: fs.ErrPermission}}} {
		if got := DescribeFailure(err).Storage; got.Kind != "" {
			t.Errorf("misidentified %v as storage %+v", err, got)
		}
	}
}

func TestAccountWriteFailureKeepsTargetAndCause(t *testing.T) {
	const target = "private.account.json"
	for _, test := range []struct {
		cause error
		want  StorageKind
	}{
		{fs.ErrPermission, StorageWriteDenied},
		{syscall.ENOSPC, StorageFull},
		{errors.New("sync failed"), StorageWriteFailed},
	} {
		staging := &fs.PathError{Op: "write", Path: ".state-random", Err: test.cause}
		err := &accountWriteError{target: target, cause: staging}
		got := DescribeFailure(err)
		if got.Code != FailureStorage || got.Storage != (StorageFailure{Kind: test.want, Path: target}) {
			t.Errorf("write failure = %+v, want %s at %s", got, test.want, target)
		}
		if original, ok := errors.AsType[*fs.PathError](err); !ok || original != staging || !errors.Is(err, test.cause) {
			t.Errorf("lost staging error: %v", err)
		}
	}
}

func TestSetupRejectsUnverifiedStoredCertificatesBeforeUpdating(t *testing.T) {
	config, issued := accountFixture(t)
	certificate, err := base64.RawURLEncoding.DecodeString(issued.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	certificate[len(certificate)-1] ^= 1
	record := Record{Certificate: base64.RawURLEncoding.EncodeToString(certificate)}
	store := &MemoryStore{record: record}
	config.Store = store
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unverified record reached the network")
		return nil, nil
	})
	service := testService(t, config)
	for _, operation := range []func(context.Context) error{
		service.Register,
		func(ctx context.Context) error { _, err := service.RequestEmail(ctx, "alice@example.test"); return err },
	} {
		err := operation(t.Context())
		if storage := DescribeFailure(err).Storage; storage.Kind != StorageSignature {
			t.Fatalf("setup accepted invalid local signature: %v", err)
		}
		got, err := store.Load(t.Context())
		if err != nil || got != record {
			t.Fatalf("setup mutated unverified record: %v", err)
		}
	}
}

func TestAccountConnectionIssue(t *testing.T) {
	for _, test := range []struct {
		err  error
		want ConnectionIssue
	}{
		{context.DeadlineExceeded, ConnectionTimeout},
		{&net.DNSError{IsTimeout: true}, ConnectionDNS},
		{&net.OpError{Op: "proxyconnect", Err: syscall.ECONNREFUSED}, ConnectionProxy},
		{&net.OpError{Op: "proxyconnect", Err: x509.HostnameError{}}, ConnectionProxyCertificate},
		{proxyroute.Rejection(http.StatusProxyAuthRequired), ConnectionProxyAuth},
		{&proxyroute.Failure{Problem: proxyroute.Configuration}, ConnectionProxyConfig},
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, ConnectionRefused},
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, ConnectionTLS},
		{x509.HostnameError{}, ConnectionTLS},
		{x509.CertificateInvalidError{}, ConnectionTLS},
		{x509.UnknownAuthorityError{}, ConnectionTLS},
		{errors.New("unknown"), ""},
	} {
		err := &url.Error{Op: "Post", URL: "https://account.invalid", Err: test.err}
		if got := DescribeFailure(err).ConnectionIssue; got != test.want || DescribeFailure(err).Code != FailureUnreachable {
			t.Errorf("%T classified as %q, want %q", test.err, got, test.want)
		}
	}
}

func TestStoreTimeoutPreservesTheFailingStage(t *testing.T) {
	store := FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
	config, _ := accountFixture(t)
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	config.Store, config.Diagnostics = store, stream.Sink()
	service := testService(t, config)
	err = statefile.WithLock(t.Context(), store.Path, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, err := service.RefreshOnce(ctx)
		return err
	})
	service.Close()
	var attempts int
	for _, event := range drainDiagnostics(stream) {
		if event.Name() == "account_refresh_attempt_completed" {
			attempts++
			if got := event.Payload().Get("storage_kind").Text(); got != string(StorageLockTimeout) {
				t.Fatalf("unexpected lock diagnostic: %s", event.Payload().Text())
			}
		}
	}
	if attempts != 1 {
		t.Fatalf("got %d completion events for one refresh", attempts)
	}
	if !errors.Is(err, context.DeadlineExceeded) || isLocalStoreError(err) {
		t.Fatalf("lock contention should remain a transient timeout: %v", err)
	}
	if got := DescribeFailure(err); got.Storage.Kind != StorageLockTimeout || got.Storage.Path != "" {
		t.Fatalf("waiting for the lock reported a file problem: %+v", got)
	}
	for _, phase := range []error{errReadState, errSaveState} {
		if got := DescribeFailure(storeFailure(phase, context.DeadlineExceeded)); got.Storage.Kind != StorageTimeout {
			t.Fatalf("%v timeout misattributed: %+v", phase, got)
		}
	}
	if got := DescribeFailure(context.DeadlineExceeded); got.Code != FailureTimeout || got.Storage.Kind != "" {
		t.Fatalf("operation deadline misattributed: %+v", got)
	}
}

func TestRegistrationRetryUsesExistingIdentity(t *testing.T) {
	config, issued := accountFixture(t)
	initial := cachedRecord(issued)
	initial.Ticket = ""
	config.Store = &MemoryStore{record: initial}
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an existing account does not need another registration")
		return nil, nil
	})
	service := testService(t, config)
	for _, retry := range []func(context.Context) error{
		service.Register,
		func(ctx context.Context) error { return service.VerifyLatestEmailCode(ctx, "123456") },
	} {
		if got := DescribeFailure(retry(t.Context())); got.Code != FailureAlreadyRegistered {
			t.Fatalf("existing identity: %+v", got)
		}
	}
}
