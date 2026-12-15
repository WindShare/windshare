package catalog

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestValidChunkSizePreservesProtocolBoundaries(t *testing.T) {
	for _, size := range []uint32{MinChunkSize, DefaultChunkSize, MaxChunkSize} {
		if !ValidChunkSize(size) {
			t.Errorf("rejected supported block size %d", size)
		}
	}
	for _, size := range []uint32{0, 1, MinChunkSize - 1, MinChunkSize + 1, MaxChunkSize - 1, MaxChunkSize + 1, ^uint32(0)} {
		if ValidChunkSize(size) {
			t.Errorf("accepted unsupported block size %d", size)
		}
	}
}

func idValue[T ~[IdentityBytes]byte](value byte) T {
	var id T
	id[0] = value
	return id
}

func committedRootForTest(t *testing.T, share ShareInstance, root DirectoryID) CommittedRoot {
	t.Helper()
	store, err := NewCatalogStore(StoreConfig{
		ShareInstance: share,
		ProcessBudget: generousBudget(t, "descriptor-process"), ShareBudget: generousBudget(t, "descriptor-share"),
		FailureEncoder: testFailureEncoder{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	childID := idValue[DirectoryID](0xfe)
	if childID == root {
		childID[1] = 1
	}
	locator, _ := NewSourceReference([]byte("object:" + ""))
	identity, _ := NewSourceIdentity([]byte("descriptor-selected-root"))
	child, err := NewDirectoryNodeRecord(childID, root, "selected", locator, identity, ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	commit, err := NewSyntheticRootCommit(SyntheticRootCommitSpec{
		ShareInstance: share, SyntheticRoot: root, Generation: idValue[DirectoryGeneration](0xfd),
		SelectedRoots: []NodeRecord{child},
	})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := store.CommitSyntheticRoot(context.Background(), commit, generousBudget(t, "descriptor-startup"))
	if err != nil {
		t.Fatal(err)
	}
	return committed
}

func TestIdentityParsingAndKindProjection(t *testing.T) {
	raw := bytes.Repeat([]byte{0x42}, IdentityBytes)
	directory, err := DirectoryIDFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	file, err := FileIDFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if directory.NodeID() != file.NodeID() {
		t.Fatal("kind-safe identities with the same opaque value must share the same NodeID projection")
	}
	raw[0] = 0
	if directory.Bytes()[0] != 0x42 {
		t.Fatal("identity retained caller-owned bytes")
	}
	if _, err := ShareInstanceFromBytes(make([]byte, IdentityBytes-1)); !errors.Is(err, ErrIdentityLength) {
		t.Fatalf("short identity error = %v", err)
	}
	if !(DirectoryID{}).IsZero() || (directory).IsZero() {
		t.Fatal("zero identity reporting is inconsistent")
	}
}

func TestShareDescriptorOwnsInputsAndRejectsInvalidDomainValues(t *testing.T) {
	publicKey := bytes.Repeat([]byte{0x5a}, SenderPublicKeySize)
	wantPublicKey := append([]byte(nil), publicKey...)
	share := idValue[ShareInstance](1)
	root := idValue[DirectoryID](2)
	committed := committedRootForTest(t, share, root)
	descriptor, err := NewShareDescriptor(DescriptorSpec{
		WireVersion:      2,
		Suite:            2,
		ShareInstance:    share,
		SyntheticRoot:    root,
		RootCommit:       committed,
		ChunkSize:        DefaultChunkSize,
		Capabilities:     CapabilityCatalog | CapabilityRanges,
		SenderPublicKey:  publicKey,
		CreatedAtSeconds: 123,
		PathPolicy:       PathPolicy,
	})
	if err != nil {
		t.Fatal(err)
	}
	publicKey[0] = 'X'
	returned := descriptor.SenderPublicKey()
	returned[0] = 'Y'
	if !bytes.Equal(descriptor.SenderPublicKey(), wantPublicKey) {
		t.Fatal("descriptor did not own public-key bytes")
	}
	if descriptor.BlockCountFieldPresent() {
		t.Fatal("descriptor must not expose a redundant block count")
	}

	invalid := []DescriptorSpec{
		{},
		{WireVersion: 2, Suite: 2, ShareInstance: share, SyntheticRoot: root, RootCommit: committed, ChunkSize: 1000, SenderPublicKey: bytes.Repeat([]byte{1}, SenderPublicKeySize), PathPolicy: PathPolicy},
		{WireVersion: 2, Suite: 2, ShareInstance: share, SyntheticRoot: root, RootCommit: committed, ChunkSize: DefaultChunkSize, PathPolicy: PathPolicy},
	}
	for index, spec := range invalid {
		if _, err := NewShareDescriptor(spec); err == nil {
			t.Fatalf("invalid descriptor %d was accepted", index)
		}
	}
}

func TestEntryAndNodeRecordKeepPublicAndPrivateMetadataSeparate(t *testing.T) {
	modified, err := NewModifiedTime(0, 123_000_000, TimePrecisionMilliseconds)
	if err != nil {
		t.Fatal(err)
	}
	fileID := idValue[FileID](9)
	parentID := idValue[DirectoryID](8)
	entry, err := NewFileEntry(fileID, "report.txt", 42, modified)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := entry.FileID(); !ok || got != fileID {
		t.Fatalf("file identity = %v, %v", got, ok)
	}
	if _, ok := entry.DirectoryID(); ok {
		t.Fatal("file entry projected as a directory")
	}

	locator, _ := NewSourceReference([]byte("object:" + "root-relative locator"))
	identity, _ := NewSourceIdentity([]byte("source identity"))
	candidate, _ := NewVersionCandidate([]byte("version candidate"))
	record, err := NewFileNodeRecord(fileID, parentID, "report.txt", locator, identity, candidate, 42, modified)
	if err != nil {
		t.Fatal(err)
	}
	if !record.MatchesEntry(entry) {
		t.Fatal("node record did not match its public catalog entry")
	}
	if got := record.VersionCandidate().Bytes(); string(got) != "version candidate" {
		t.Fatalf("candidate = %q", got)
	}
}

func TestSourcePathExtentMatchesReceiver(t *testing.T) {
	const root = "Cafe\u0301"
	for _, relative := range []string{"", "photos/e\u0301", "\u1100\u1161\u11A8/\u0958", strings.Repeat("d/", MaxPathDepth-2) + "d"} {
		parent, err := MeasureSourcePath(root, relative)
		if err != nil {
			t.Fatal(err)
		}
		path := root
		if relative != "" {
			path += "/" + relative
		}
		for _, name := range []string{"e\u0301", "\u0958", "file.txt"} {
			child, childErr := parent.Child(name)
			canonical, receiverErr := CanonicalPath(path + "/" + name)
			if receiverErr != nil {
				if !errors.Is(childErr, ErrPathTooDeep) || !errors.Is(receiverErr, ErrPathTooDeep) {
					t.Fatalf("child error=%v, receiver error=%v", childErr, receiverErr)
				}
				continue
			}
			if childErr != nil || child.bytes != len(canonical) || child.depth != strings.Count(canonical, "/")+1 {
				t.Fatalf("extent=%+v err=%v for %q", child, childErr, canonical)
			}
		}
	}
}

func TestCanonicalNameAndPathPolicy(t *testing.T) {
	canonical, err := CanonicalName("Cafe\u0301")
	if err != nil {
		t.Fatal(err)
	}
	if canonical != "Café" {
		t.Fatalf("canonical name = %q", canonical)
	}
	for _, tc := range []struct {
		name         string
		want         InvalidNameReason
		character    rune
		hasCharacter bool
	}{
		{"", InvalidNameEmptyOrRelative, 0, false},
		{".", InvalidNameEmptyOrRelative, 0, false},
		{"..", InvalidNameEmptyOrRelative, 0, false},
		{"a/b", InvalidNamePathSeparator, 0, false},
		{"a\\b", InvalidNamePathSeparator, 0, false},
		{"a\x00b", InvalidNameControlOrFormat, '\x00', true},
		{"a\u202e", InvalidNameControlOrFormat, '\u202e', true},
		{"a\u200b", InvalidNameControlOrFormat, '\u200b', true},
		{"\ufeffnote", InvalidNameControlOrFormat, '\ufeff', true},
		{string([]byte{0xff}), InvalidNameInvalidUTF8, 0, false},
		{strings.Repeat("a", MaxNameBytes+1), InvalidNameTooLong, 0, false},
	} {
		_, err := CanonicalName(tc.name)
		invalid, ok := errors.AsType[*InvalidNameError](err)
		if !errors.Is(err, ErrInvalidName) || !ok || invalid.Reason != tc.want ||
			invalid.Character != tc.character || invalid.HasCharacter != tc.hasCharacter {
			t.Fatalf("CanonicalName(%q) = %v (%+v), want reason %v char %U (%v)",
				tc.name, err, invalid, tc.want, tc.character, tc.hasCharacter)
		}
	}
	if msg := (&InvalidNameError{Reason: InvalidNameControlOrFormat}).Error(); strings.Contains(msg, "U+0000") {
		t.Fatalf("unset control/format error fabricated U+0000: %q", msg)
	}
	for _, allowed := range []rune{'\u00ad', '\u200c', '\u200d', 'a'} {
		if IsRejectedControlOrFormat(allowed) {
			t.Fatalf("IsRejectedControlOrFormat(%U) = true, want false", allowed)
		}
	}
	for _, rejected := range []rune{'\x00', '\n', '\u0080', '\u200b', '\u200e', '\u202e', '\ufeff', '\U000e0001'} {
		if !IsRejectedControlOrFormat(rejected) {
			t.Fatalf("IsRejectedControlOrFormat(%U) = false, want true", rejected)
		}
	}
	tooDeep := "a" + strings.Repeat("/a", MaxPathDepth)
	if _, err := CanonicalPath(tooDeep); !errors.Is(err, ErrPathTooDeep) || !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("deep path error = %v", err)
	}
	assertCanonicalPathClassifications(t)

	decomposed := "Cafe\u0301/report.txt"
	locator, err := NewSourceReference([]byte("object:" + decomposed))
	if err != nil {
		t.Fatal(err)
	}
	if string(locator.Bytes()) != "object:"+decomposed {
		t.Fatalf("private locator spelling was rewritten to %q", string(locator.Bytes()))
	}
	if canonical, err := CanonicalPath(decomposed); err != nil || canonical != "Café/report.txt" {
		t.Fatalf("public canonical path = %q, %v", canonical, err)
	}
	if key := siblingCollisionKey("ǰ"); key != "ǰ" {
		t.Fatalf("case-fold collision key was not recomposed to NFC: %q", key)
	}
	if got, err := CanonicalPath(".WSRESUME-state/file"); err != nil || got != ".WSRESUME-state/file" {
		t.Fatalf("output-marker-shaped logical path = %q, %v", got, err)
	}
	if nested, err := CanonicalPath("folder/.WSRESUME-state"); err != nil || nested != "folder/.WSRESUME-state" {
		t.Fatalf("nested output-prefix path = %q, %v", nested, err)
	}
}

func assertCanonicalPathClassifications(t *testing.T) {
	t.Helper()
	tooLong := strings.Repeat("a", MaxPathBytes+1)
	exactMaxDepth := "a" + strings.Repeat("/a", MaxPathDepth-1)
	tooDeep := "a" + strings.Repeat("/a", MaxPathDepth)
	tooLongName := "tree/" + strings.Repeat("n", MaxNameBytes+1)
	for _, tc := range []struct {
		path              string
		want              InvalidPathReason
		componentIndex    int
		hasComponentIndex bool
		byteLength        int
		depth             int
		nameReason        InvalidNameReason
	}{
		{string([]byte{0xff}), InvalidPathInvalidUTF8, 0, false, 0, 0, 0},
		{"", InvalidPathEmpty, 0, false, 0, 0, 0},
		{tooLong, InvalidPathTooLong, 0, false, MaxPathBytes + 1, 0, 0},
		{`a\b`, InvalidPathBackslash, 0, false, 0, 0, 0},
		{"/", InvalidPathLeadingSlash, 0, false, 0, 0, 0},
		{"/a/b", InvalidPathLeadingSlash, 0, false, 0, 0, 0},
		{"a/b/", InvalidPathTrailingSlash, 0, false, 0, 0, 0},
		{tooDeep, InvalidPathTooDeep, 0, false, 0, MaxPathDepth + 1, 0},
		{tooDeep + "/", InvalidPathTooDeep, 0, false, 0, MaxPathDepth + 1, 0},
		{tooDeep + "//", InvalidPathTooDeep, 0, false, 0, MaxPathDepth + 1, 0},
		{"./" + tooDeep, InvalidPathTooDeep, 0, false, 0, MaxPathDepth + 1, 0},
		{"./" + exactMaxDepth, InvalidPathCurrentDir, 0, true, 0, 0, 0},
		{"../" + exactMaxDepth, InvalidPathParentDir, 0, true, 0, 0, 0},
		{exactMaxDepth + "//", InvalidPathEmptyComponent, MaxPathDepth, true, 0, 0, 0},
		{"a" + strings.Repeat("/", MaxPathDepth+1), InvalidPathEmptyComponent, 1, true, 0, 0, 0},
		{"./" + strings.Repeat("a/", MaxPathDepth-1) + "a\tb", InvalidPathInvalidName, MaxPathDepth, true, 0, 0, InvalidNameControlOrFormat},
		{"a//b", InvalidPathEmptyComponent, 1, true, 0, 0, 0},
		{"./a", InvalidPathCurrentDir, 0, true, 0, 0, 0},
		{"a/../b", InvalidPathParentDir, 1, true, 0, 0, 0},
		{"a/./b\tc", InvalidPathInvalidName, 2, true, 0, 0, InvalidNameControlOrFormat},
		{"a/../" + strings.Repeat("n", MaxNameBytes+1), InvalidPathInvalidName, 2, true, 0, 0, InvalidNameTooLong},
		{tooLongName, InvalidPathInvalidName, 1, true, 0, 0, InvalidNameTooLong},
	} {
		_, err := CanonicalPath(tc.path)
		invalid, ok := errors.AsType[*InvalidPathError](err)
		if !errors.Is(err, ErrInvalidPath) || !ok || invalid.Reason != tc.want ||
			invalid.ComponentIndex != tc.componentIndex || invalid.HasComponentIndex != tc.hasComponentIndex ||
			invalid.ByteLength != tc.byteLength || invalid.Depth != tc.depth {
			t.Fatalf("CanonicalPath(%.40q) = %v (%+v), want reason=%v idx=%d(%v) bytes=%d depth=%d",
				tc.path, err, invalid, tc.want, tc.componentIndex, tc.hasComponentIndex, tc.byteLength, tc.depth)
		}
		if !invalid.Reason.Valid() || invalid.Reason.String() == "" || err.Error() == "" {
			t.Fatalf("InvalidPathReason(%d) invalid or empty diagnostics: %q", invalid.Reason, err.Error())
		}
		if tc.want == InvalidPathTooDeep && !errors.Is(err, ErrPathTooDeep) {
			t.Fatalf("CanonicalPath(tooDeep) lost ErrPathTooDeep: %v", err)
		}
		if tc.nameReason != 0 {
			if invalid.NameError == nil || invalid.NameError.Reason != tc.nameReason || !errors.Is(err, ErrInvalidName) {
				t.Fatalf("CanonicalPath(%.40q) nameError = %+v, want %v", tc.path, invalid.NameError, tc.nameReason)
			}
		}
	}
	if InvalidPathReason(0).Valid() || InvalidPathReason(0).String() != "" {
		t.Fatal("zero InvalidPathReason reported valid")
	}
	if msg := (&InvalidPathError{Reason: InvalidPathTooLong}).Error(); strings.Contains(msg, "is 0 UTF-8 bytes") {
		t.Fatalf("unset too-long path error fabricated 0 bytes: %q", msg)
	}
	if msg := (&InvalidPathError{Reason: InvalidPathTooDeep}).Error(); strings.Contains(msg, "got 0") {
		t.Fatalf("unset too-deep path error fabricated 0 components: %q", msg)
	}
	for _, reason := range []InvalidPathReason{
		InvalidPathEmptyComponent,
		InvalidPathCurrentDir,
		InvalidPathParentDir,
		InvalidPathInvalidName,
	} {
		if msg := (&InvalidPathError{Reason: reason}).Error(); strings.Contains(msg, "component 0") {
			t.Fatalf("unset component-indexed error %v fabricated component 0: %q", reason, msg)
		}
	}
}

func TestDomainAccessorsPreserveTypedSemantics(t *testing.T) {
	raw := bytes.Repeat([]byte{0x31}, IdentityBytes)
	node, _ := NodeIDFromBytes(raw)
	generation, _ := DirectoryGenerationFromBytes(raw)
	attempt, _ := ScanAttemptIDFromBytes(raw)
	share, _ := ShareInstanceFromBytes(raw)
	file, _ := FileIDFromBytes(raw)
	directory, _ := DirectoryIDFromBytes(raw)
	if !node.Equal(NodeID(file)) || !generation.Equal(DirectoryGeneration(attempt)) || !attempt.Equal(ScanAttemptID(share)) ||
		!share.Equal(ShareInstance(directory)) || !file.Equal(FileID(directory)) || !directory.Equal(DirectoryID(file)) {
		t.Fatal("constant-time identity equality changed an opaque identity")
	}
	if len(generation.Bytes()) != IdentityBytes || len(attempt.Bytes()) != IdentityBytes {
		t.Fatal("identity accessors changed the fixed width")
	}

	modified, _ := NewModifiedTime(2, 0, TimePrecisionSeconds)
	if !modified.Present() || modified.Seconds() != 2 || modified.Nanoseconds() != 0 || modified.Precision() != TimePrecisionSeconds {
		t.Fatalf("modified time = %+v", modified)
	}
	descriptor, err := NewShareDescriptor(DescriptorSpec{
		WireVersion: WireVersionV2, Suite: SuiteV2, ShareInstance: share, SyntheticRoot: directory,
		RootCommit: committedRootForTest(t, share, directory),
		ChunkSize:  DefaultChunkSize, Capabilities: CapabilityCatalog,
		SenderPublicKey: bytes.Repeat([]byte{7}, SenderPublicKeySize), CreatedAtSeconds: 9, PathPolicy: PathPolicy,
	})
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.WireVersion() != WireVersionV2 || descriptor.Suite() != SuiteV2 || descriptor.ShareInstance() != share ||
		descriptor.SyntheticRoot() != directory || descriptor.ChunkSize() != DefaultChunkSize ||
		descriptor.Capabilities() != CapabilityCatalog || descriptor.CreatedAtSeconds() != 9 || descriptor.PathPolicy() != PathPolicy {
		t.Fatalf("descriptor accessors = %+v", descriptor)
	}

	locator, _ := NewSourceReference([]byte("object:" + "folder/file"))
	identity, _ := NewSourceIdentity([]byte("source"))
	candidate, _ := NewVersionCandidate([]byte("candidate"))
	parent := idValue[DirectoryID](8)
	record, err := NewFileNodeRecord(file, parent, "file", locator, identity, candidate, 12, modified)
	if err != nil {
		t.Fatal(err)
	}
	entry := record.Entry()
	if string(locator.Bytes()) != "object:folder/file" || string(identity.Bytes()) != "source" ||
		record.Kind() != NodeKindFile || record.NodeID() != file.NodeID() || record.Parent() != parent || record.SourceReference() != locator ||
		record.SourceIdentity() != identity || record.IsSyntheticRoot() || entry.Kind() != NodeKindFile || entry.ExpectedSize() != 12 || entry.ModifiedTime() != modified {
		t.Fatalf("record accessors = %+v / %+v", record, entry)
	}
	if got, ok := record.FileID(); !ok || got != file {
		t.Fatalf("record file projection = %v, %v", got, ok)
	}
}
