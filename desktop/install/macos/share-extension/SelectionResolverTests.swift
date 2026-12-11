import Foundation

func expect(_ condition: @autoclosure () -> Bool, _ message: String) {
    if !condition() {
        fputs("FAIL: \(message)\n", stderr)
        exit(1)
    }
}

func runTests() throws {
    let tempRoot = FileManager.default.temporaryDirectory
        .appendingPathComponent("windshare-ext-test-\(UUID().uuidString)", isDirectory: true)
    try FileManager.default.createDirectory(at: tempRoot, withIntermediateDirectories: true)
    defer { try? FileManager.default.removeItem(at: tempRoot) }

    // 1. Decode local URLs from URL, Data, and String while rejecting non-local/traversal inputs.
    let sampleFile = tempRoot.appendingPathComponent("hello world.txt")
    try Data("ok".utf8).write(to: sampleFile)
    let sampleDir = tempRoot.appendingPathComponent("资料目录", isDirectory: true)
    try FileManager.default.createDirectory(at: sampleDir, withIntermediateDirectories: true)

    expect(SelectionResolver.decodeFileURL(from: sampleFile)?.path == sampleFile.path, "decode URL")
    if let fileRef = (sampleFile as NSURL).fileReferenceURL() {
        let decodedRef = SelectionResolver.decodeFileURL(from: fileRef)
        expect(
            decodedRef?.resolvingSymlinksInPath().path == sampleFile.resolvingSymlinksInPath().path,
            "decode file reference URL"
        )
    }
    expect(
        SelectionResolver.decodeFileURL(from: sampleFile.dataRepresentation)?.path == sampleFile.path,
        "decode Data"
    )
    expect(
        SelectionResolver.decodeFileURL(from: sampleDir.absoluteString)?.path == sampleDir.path,
        "decode String"
    )
    expect(SelectionResolver.decodeFileURL(from: URL(string: "https://example.com/a.txt")) == nil, "reject https URL")
    expect(SelectionResolver.decodeFileURL(from: "file://remote.local/share/a.txt") == nil, "reject remote host")
    expect(SelectionResolver.decodeFileURL(from: "file:///tmp/../etc/passwd") == nil, "reject traversal")

    // 2. Validate selection bounds and iCloud stub rejection.
    switch SelectionResolver.validateSelection([sampleFile, sampleDir]) {
    case .success(let urls):
        expect(urls.count == 2, "expected 2 valid URLs")
    case .failure(let error):
        expect(false, "unexpected validation error: \(error)")
    }

    expect(SelectionResolver.validateSelection([]) == .failure(.emptySelection), "empty rejected")
    expect(
        SelectionResolver.validateSelection([sampleFile], sawNonLocalItem: true) == .failure(.nonLocalItem),
        "mixed non-local rejected"
    )
    let tooMany = Array(repeating: sampleFile, count: SelectionResolver.maxSelectedRoots + 1)
    expect(SelectionResolver.validateSelection(tooMany) == .failure(.tooManyItems), "max count enforced")

    let icloudStub = tempRoot.appendingPathComponent(".photo.heic.icloud")
    try Data("stub".utf8).write(to: icloudStub)
    expect(SelectionResolver.isICloudPlaceholderName(".photo.heic.icloud"), "detects .icloud stub")
    expect(!SelectionResolver.isICloudPlaceholderName(".icloud"), "ignores bare .icloud")
    expect(
        SelectionResolver.validateSelection([icloudStub]) == .failure(.cloudPlaceholder),
        "rejects iCloud stub"
    )

    // 3. Resolve enclosing host .app bundle and enforce CFBundleIdentifier match.
    let appURL = tempRoot.appendingPathComponent("WindShare Dev.app", isDirectory: true)
    let contentsURL = appURL.appendingPathComponent("Contents", isDirectory: true)
    let appexURL = contentsURL
        .appendingPathComponent("PlugIns", isDirectory: true)
        .appendingPathComponent("WindShareShareExtension.appex", isDirectory: true)
    try FileManager.default.createDirectory(at: appexURL, withIntermediateDirectories: true)

    let plist: NSDictionary = ["CFBundleIdentifier": "top.ourworld.WindShare.Development"]
    expect(plist.write(to: contentsURL.appendingPathComponent("Info.plist"), atomically: true), "write plist")

    expect(
        SelectionResolver.resolveHostAppBundle(
            extensionBundleURL: appexURL,
            expectedHostBundleID: "top.ourworld.WindShare.Development"
        ) == .success(appURL),
        "resolves enclosing host bundle"
    )
    expect(
        SelectionResolver.resolveHostAppBundle(
            extensionBundleURL: appexURL,
            expectedHostBundleID: "top.ourworld.WindShare"
        ) == .failure(.hostBundleUnavailable),
        "rejects mismatched channel bundle ID"
    )
    expect(
        SelectionResolver.resolveHostAppBundle(
            extensionBundleURL: tempRoot.appendingPathComponent("detached.appex"),
            expectedHostBundleID: "top.ourworld.WindShare.Development"
        ) == .failure(.hostBundleUnavailable),
        "rejects detached appex outside Contents/PlugIns"
    )
}

@main
struct SelectionResolverTestMain {
    static func main() {
        do {
            try runTests()
            print("SelectionResolverTests: PASS")
        } catch {
            fputs("FAIL: \(error)\n", stderr)
            exit(1)
        }
    }
}
