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

	"github.com/windshare/windshare/core/serviceauthority"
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
			if got := CommandErrorCode(err); got != want {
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
		if got, ok := DescribeStorageFailure(err); !ok || got.Kind != test.want || got.Path != test.store.Path {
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
		got, ok := DescribeStorageFailure(test.err)
		if !ok || got.Kind != test.want || got.Path != "" || CommandErrorCode(test.err) != FailureStorage {
			t.Errorf("%v described as %+v, want %v", test.err, got, test.want)
		}
	}
	for _, err := range []error{serviceauthority.ErrSignature, ErrSuperseded, &url.Error{Err: &fs.PathError{Path: path, Err: fs.ErrPermission}}} {
		if got, ok := DescribeStorageFailure(err); ok {
			t.Errorf("misidentified %v as storage %+v", err, got)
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
		func(ctx context.Context) error { return service.RequestEmail(ctx, "alice@example.test") },
	} {
		err := operation(t.Context())
		if storage, ok := DescribeStorageFailure(err); !ok || storage.Kind != StorageSignature {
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
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, ConnectionRefused},
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, ConnectionTLS},
		{x509.HostnameError{}, ConnectionTLS},
		{x509.CertificateInvalidError{}, ConnectionTLS},
		{x509.UnknownAuthorityError{}, ConnectionTLS},
		{errors.New("unknown"), ""},
	} {
		err := &url.Error{Op: "Post", URL: "https://account.invalid", Err: test.err}
		if got := DescribeConnectionIssue(err); got != test.want || CommandErrorCode(err) != FailureUnreachable {
			t.Errorf("%T classified as %q, want %q", test.err, got, test.want)
		}
	}
}
