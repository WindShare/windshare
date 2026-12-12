#!/usr/bin/env swift

import AppKit
import CoreServices
import Foundation

// Verifies both the structured Info.plist contract and live macOS Launch Services
// behavior for a registered WindShare .app bundle:
//   1. CFBundleDocumentTypes declares Viewer + LSHandlerRank=None for public.item and public.folder.
//   2. NSServices restricts shareSelection and binds its NSPortName to CFBundleName.
//   3. Launch Services actually indexes the registered bundle (prevents vacuous negative checks).
//   4. Dock drops / `open -a` accept files, unknown extensions, and folders (`LSCanURLAcceptURL`).
//   5. WindShare is never selected as a default opener or listed in "Open With" candidates.

private let expectedDocumentRole = "Viewer"
private let expectedHandlerRank = "None"
private let expectedDocumentContentTypes = ["public.item", "public.folder"]
private let expectedServiceSelector = "shareSelection"
private let expectedServiceSendFileTypes = ["public.item"]
private let expectedServiceSendTypes = ["public.file-url"]
private let lsStatusOK: OSStatus = 0
private let registrationMaxAttempts = 10
private let registrationRetryInterval: TimeInterval = 0.2
private let unclaimedProbeExtension = "windshare-unclaimed-probe"

// Valid 1x1 transparent PNG so both UTI extension lookup and content sniffing classify `public.png`.
private let minimalPNGBytes: [UInt8] = [
    0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
    0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
    0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
    0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
    0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
    0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
    0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
    0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
    0x42, 0x60, 0x82,
]

private struct BundleContract {
    let bundleID: String
    let bundleName: String
    let canonicalURL: URL
}

private struct ProbeFixture {
    let label: String
    let url: URL
}

private struct VerificationError: Error, CustomStringConvertible {
    let description: String
}

private func writeStderr(_ message: String) {
    try? FileHandle.standardError.write(contentsOf: Data((message + "\n").utf8))
}

private func canonicalPath(_ url: URL) -> String {
    url.resolvingSymlinksInPath().standardizedFileURL.path
}

private func validateInfoPlist(bundleURL: URL) throws -> BundleContract {
    let plistURL = bundleURL.appendingPathComponent("Contents/Info.plist", isDirectory: false)
    let data = try Data(contentsOf: plistURL)
    guard let plist = try PropertyListSerialization.propertyList(from: data, options: [], format: nil) as? [String: Any] else {
        throw VerificationError(description: "Info.plist root is not a dictionary: \(plistURL.path)")
    }

    guard let bundleID = plist["CFBundleIdentifier"] as? String, !bundleID.isEmpty else {
        throw VerificationError(description: "Info.plist missing non-empty CFBundleIdentifier")
    }
    guard let bundleName = plist["CFBundleName"] as? String, !bundleName.isEmpty else {
        throw VerificationError(description: "Info.plist missing non-empty CFBundleName")
    }
    guard let displayName = plist["CFBundleDisplayName"] as? String, displayName == bundleName else {
        throw VerificationError(
            description: "Info.plist CFBundleDisplayName (\(String(describing: plist["CFBundleDisplayName"]))) does not match CFBundleName (\(bundleName))"
        )
    }
    if plist["CFBundleURLTypes"] != nil {
        throw VerificationError(description: "Info.plist must omit CFBundleURLTypes")
    }

    guard let documentTypes = plist["CFBundleDocumentTypes"] as? [[String: Any]], !documentTypes.isEmpty else {
        throw VerificationError(description: "Info.plist missing non-empty CFBundleDocumentTypes")
    }
    var hasExpectedDocumentEntry = false
    for (index, entry) in documentTypes.enumerated() {
        guard let rank = entry["LSHandlerRank"] as? String, rank == expectedHandlerRank else {
            throw VerificationError(
                description: "CFBundleDocumentTypes[\(index)].LSHandlerRank must be \(expectedHandlerRank), got \(String(describing: entry["LSHandlerRank"]))"
            )
        }
        let role = entry["CFBundleTypeRole"] as? String
        let contentTypes = Set(entry["LSItemContentTypes"] as? [String] ?? [])
        if role == expectedDocumentRole && expectedDocumentContentTypes.allSatisfy({ contentTypes.contains($0) }) {
            hasExpectedDocumentEntry = true
        }
    }
    guard hasExpectedDocumentEntry else {
        throw VerificationError(
            description: "CFBundleDocumentTypes missing \(expectedDocumentRole) entry covering \(expectedDocumentContentTypes.joined(separator: ", "))"
        )
    }

    guard let services = plist["NSServices"] as? [[String: Any]], !services.isEmpty else {
        throw VerificationError(description: "Info.plist missing non-empty NSServices")
    }
    let shareServices = services.filter { ($0["NSMessage"] as? String) == expectedServiceSelector }
    guard shareServices.allSatisfy({ ($0["NSRestricted"] as? Bool) == true }) else {
        throw VerificationError(description: "Every \(expectedServiceSelector) service must set NSRestricted to true")
    }
    let hasExpectedService = shareServices.contains { entry in
        let portName = entry["NSPortName"] as? String
        let sendFileTypes = Set(entry["NSSendFileTypes"] as? [String] ?? [])
        let sendTypes = Set(entry["NSSendTypes"] as? [String] ?? [])
        let menuItem = entry["NSMenuItem"] as? [String: Any]
        let defaultLabel = menuItem?["default"] as? String
        return portName == bundleName
            && expectedServiceSendFileTypes.allSatisfy { sendFileTypes.contains($0) }
            && expectedServiceSendTypes.allSatisfy { sendTypes.contains($0) }
            && !(defaultLabel ?? "").isEmpty
    }
    guard hasExpectedService else {
        throw VerificationError(
            description: "NSServices missing \(expectedServiceSelector) entry bound to NSPortName=\(bundleName)"
        )
    }

    guard let bundle = Bundle(url: bundleURL) else {
        throw VerificationError(description: "Bundle(url:) could not open app bundle: \(bundleURL.path)")
    }
    if let effectiveBundleName = bundle.object(forInfoDictionaryKey: "CFBundleName") as? String,
       effectiveBundleName != bundleName
    {
        throw VerificationError(
            description: "Effective CFBundleName (\(effectiveBundleName)) diverges from Info.plist CFBundleName (\(bundleName))"
        )
    }
    try validateLocalizedBundleNames(bundleURL: bundleURL, expectedBundleName: bundleName)

    return BundleContract(
        bundleID: bundleID,
        bundleName: bundleName,
        canonicalURL: bundleURL.resolvingSymlinksInPath().standardizedFileURL
    )
}

private func validateLocalizedBundleNames(bundleURL: URL, expectedBundleName: String) throws {
    let resourcesURL = bundleURL.appendingPathComponent("Contents/Resources", isDirectory: true)
    let fm = FileManager.default
    guard let entries = try? fm.contentsOfDirectory(
        at: resourcesURL,
        includingPropertiesForKeys: nil,
        options: [.skipsHiddenFiles]
    ) else {
        return
    }
    for entry in entries where entry.pathExtension == "lproj" {
        let stringsURL = entry.appendingPathComponent("InfoPlist.strings", isDirectory: false)
        guard fm.fileExists(atPath: stringsURL.path) else {
            continue
        }
        let data = try Data(contentsOf: stringsURL)
        guard let localized = try PropertyListSerialization.propertyList(
            from: data,
            options: [],
            format: nil
        ) as? [String: Any] else {
            throw VerificationError(description: "Malformed InfoPlist.strings at \(stringsURL.path)")
        }
        for key in ["CFBundleName", "CFBundleDisplayName"] {
            if let value = localized[key] as? String, value != expectedBundleName {
                throw VerificationError(
                    description: "\(stringsURL.path) overrides \(key) to \(value) (expected \(expectedBundleName) to match NSPortName)"
                )
            }
        }
    }
}

private func awaitBundleRegistration(contract: BundleContract, workspace: NSWorkspace) throws {
    let expectedPath = canonicalPath(contract.canonicalURL)
    for attempt in 1...registrationMaxAttempts {
        let registered = workspace.urlsForApplications(withBundleIdentifier: contract.bundleID)
        if registered.contains(where: { canonicalPath($0) == expectedPath }) {
            print(
                "[launch-services] registered bundle_id=\(contract.bundleID) path=\(expectedPath) attempts=\(attempt)"
            )
            return
        }
        if attempt < registrationMaxAttempts {
            Thread.sleep(forTimeInterval: registrationRetryInterval)
        }
    }
    let seen = workspace.urlsForApplications(withBundleIdentifier: contract.bundleID).map(canonicalPath)
    throw VerificationError(
        description: "Launch Services did not report registered bundle \(expectedPath) for \(contract.bundleID); seen=\(seen)"
    )
}

private func matchesBundle(_ candidateURL: URL, contract: BundleContract) -> Bool {
    if canonicalPath(candidateURL) == canonicalPath(contract.canonicalURL) {
        return true
    }
    if let candidateBundleID = Bundle(url: candidateURL)?.bundleIdentifier,
       candidateBundleID == contract.bundleID
    {
        return true
    }
    return false
}

private func describeApp(_ appURL: URL?) -> String {
    guard let appURL else {
        return "none"
    }
    return Bundle(url: appURL)?.bundleIdentifier ?? canonicalPath(appURL)
}

private func createProbeFixtures(in probeRoot: URL) throws -> [ProbeFixture] {
    let fm = FileManager.default
    let textURL = probeRoot.appendingPathComponent("sample.txt", isDirectory: false)
    try Data("windshare launch services probe\n".utf8).write(to: textURL)

    let pngURL = probeRoot.appendingPathComponent("sample.png", isDirectory: false)
    try Data(minimalPNGBytes).write(to: pngURL)

    let unclaimedURL = probeRoot.appendingPathComponent(
        "sample.\(unclaimedProbeExtension)",
        isDirectory: false
    )
    let unclaimedBytes: [UInt8] = [0x57, 0x53, 0x00, 0x01]
    try Data(unclaimedBytes).write(to: unclaimedURL)

    let folderURL = probeRoot.appendingPathComponent("sample-folder", isDirectory: true)
    try fm.createDirectory(at: folderURL, withIntermediateDirectories: true, attributes: nil)

    return [
        ProbeFixture(label: "sample.txt", url: textURL.resolvingSymlinksInPath().standardizedFileURL),
        ProbeFixture(label: "sample.png", url: pngURL.resolvingSymlinksInPath().standardizedFileURL),
        ProbeFixture(
            label: "sample.\(unclaimedProbeExtension)",
            url: unclaimedURL.resolvingSymlinksInPath().standardizedFileURL
        ),
        ProbeFixture(
            label: "sample-folder/",
            url: URL(fileURLWithPath: canonicalPath(folderURL), isDirectory: true)
        ),
    ]
}

private func verifyLaunchServicesBehavior(contract: BundleContract) throws {
    let fm = FileManager.default
    let workspace = NSWorkspace.shared
    try awaitBundleRegistration(contract: contract, workspace: workspace)

    let probeRoot = fm.temporaryDirectory.appendingPathComponent(
        "windshare-ls-probe-\(UUID().uuidString)",
        isDirectory: true
    )
    try fm.createDirectory(at: probeRoot, withIntermediateDirectories: true, attributes: nil)
    defer {
        try? fm.removeItem(at: probeRoot)
    }

    let fixtures = try createProbeFixtures(in: probeRoot)
    var failures: [String] = []

    for fixture in fixtures {
        var acceptsDrop: DarwinBoolean = false
        let status = LSCanURLAcceptURL(
            fixture.url as CFURL,
            contract.canonicalURL as CFURL,
            .viewer,
            .acceptDefault,
            &acceptsDrop
        )
        let defaultOpener = workspace.urlForApplication(toOpen: fixture.url)
        let isDefaultOpener = defaultOpener.map { matchesBundle($0, contract: contract) } ?? false
        let openWithApps = workspace.urlsForApplications(toOpen: fixture.url)
        let appearsInOpenWith = openWithApps.contains { matchesBundle($0, contract: contract) }

        print(
            "[launch-services] fixture=\(fixture.label) ls_status=\(status) accepts_drop=\(acceptsDrop.boolValue) default_opener=\(describeApp(defaultOpener)) open_with_contains_bundle=\(appearsInOpenWith) open_with_count=\(openWithApps.count)"
        )

        if status != lsStatusOK {
            failures.append("\(fixture.label): LSCanURLAcceptURL returned OSStatus \(status)")
        } else if !acceptsDrop.boolValue {
            failures.append("\(fixture.label): LSCanURLAcceptURL rejected Dock drop / open -a")
        }
        if isDefaultOpener {
            failures.append("\(fixture.label): bundle was selected as default double-click opener")
        }
        if appearsInOpenWith {
            failures.append("\(fixture.label): bundle appeared in NSWorkspace.urlsForApplications(toOpen:) (Open With)")
        }
    }

    if !failures.isEmpty {
        throw VerificationError(description: "Launch Services contract failed:\n- " + failures.joined(separator: "\n- "))
    }
}

private func run() -> Int32 {
    let args = CommandLine.arguments
    guard args.count == 2 else {
        writeStderr("Usage: swift scripts/ci/macos/verify-launch-services.swift <path-to-app-bundle>")
        return 2
    }

    let rawBundlePath = args[1]
    var isDirectory: ObjCBool = false
    guard FileManager.default.fileExists(atPath: rawBundlePath, isDirectory: &isDirectory),
          isDirectory.boolValue
    else {
        writeStderr("App bundle directory not found: \(rawBundlePath)")
        return 1
    }

    let bundleURL = URL(fileURLWithPath: rawBundlePath, isDirectory: true)
    do {
        let contract = try validateInfoPlist(bundleURL: bundleURL)
        try verifyLaunchServicesBehavior(contract: contract)
        return 0
    } catch {
        writeStderr("error: \(error)")
        return 1
    }
}

exit(run())
