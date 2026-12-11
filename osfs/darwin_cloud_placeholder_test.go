package osfs

import (
	"testing"

	"github.com/windshare/windshare/core/catalog"
	diag "github.com/windshare/windshare/core/diagnostics"
)

func TestDarwinCloudPlaceholderClassifiers(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{name: ".report.pdf.icloud", want: true},
		{name: "..hidden.icloud", want: true},
		{name: ".a.icloud", want: true},
		{name: ".icloud", want: false},
		{name: "notes.icloud", want: false},
		{name: "report.pdf", want: false},
		{name: ".", want: false},
		{name: "", want: false},
	} {
		if got := isDarwinICloudStubName(tc.name); got != tc.want {
			t.Errorf("isDarwinICloudStubName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		flags uint32
		want  bool
	}{
		{flags: darwinSFDataless, want: true},
		{flags: darwinSFDataless | 0x00000001, want: true},
		{flags: 0, want: false},
		{flags: 0x00000002, want: false},
	} {
		if got := isDarwinDatalessFlags(tc.flags); got != tc.want {
			t.Errorf("isDarwinDatalessFlags(%#x) = %v, want %v", tc.flags, got, tc.want)
		}
	}

	fields := diag.Fields{}
	addPolicyAuditFields(fields, catalog.SourceOmissionCloudPlaceholder, sourceEntryAudit{bsdFlags: darwinSFDataless})
	if fields["bsd_flags"].Text() != "0x40000000" || fields["decision"].Text() != "cloud_placeholder" {
		t.Fatalf("darwin audit fields = %+v, want bsd_flags=0x40000000 decision=cloud_placeholder", fields)
	}
	if _, hasWinAttr := fields["attributes"]; hasWinAttr {
		t.Fatalf("darwin audit fields must not emit Windows attributes: %+v", fields)
	}
	if _, hasWinTag := fields["reparse_tag"]; hasWinTag {
		t.Fatalf("darwin audit fields must not emit Windows reparse_tag: %+v", fields)
	}
}
