import Darwin
import Foundation

enum SelectionResolutionError: Error, Equatable {
    case emptySelection
    case nonLocalItem
    case tooManyItems
    case cloudPlaceholder
    case hostBundleUnavailable

    var localizedMessage: String {
        switch self {
        case .emptySelection:
            return "No local files or folders were received. Please select local files or folders and try again."
        case .nonLocalItem:
            return "One or more selected items are not local files or folders. Please select local files or folders and try again."
        case .tooManyItems:
            return "Too many selected paths; share their containing folder instead."
        case .cloudPlaceholder:
            return "This item isn’t fully downloaded on this device. Make it available on this device, then share it again."
        case .hostBundleUnavailable:
            return "WindShare could not locate its host application bundle."
        }
    }
}

struct SelectionResolver {
    // Matches core/catalog.MaxSelectedRoots and windshare-activation MAX_SELECTED_ROOTS.
    static let maxSelectedRoots = 4096
    // macOS `<sys/stat.h>` `SF_DATALESS`: APFS/FileProvider evicted cloud placeholder.
    static let sfDatalessFlag: UInt32 = 0x4000_0000

    static func decodeFileURL(from loadedItem: Any?) -> URL? {
        let candidate: URL?
        if let url = loadedItem as? URL {
            candidate = url
        } else if let data = loadedItem as? Data {
            candidate = URL(dataRepresentation: data, relativeTo: nil)
        } else if let text = loadedItem as? String {
            candidate = URL(string: text)
        } else {
            candidate = nil
        }

        guard let url = candidate, url.isFileURL else {
            return nil
        }
        if let host = url.host, !host.isEmpty, host.caseInsensitiveCompare("localhost") != .orderedSame {
            return nil
        }
        let resolved = (url as NSURL).filePathURL ?? url
        guard resolved.isFileURL else {
            return nil
        }
        let path = resolved.path
        guard path.hasPrefix("/"), !path.contains("\0") else {
            return nil
        }
        if path.split(separator: "/").contains("..") {
            return nil
        }
        return resolved
    }

    static func isICloudPlaceholderName(_ name: String) -> Bool {
        let suffix = ".icloud"
        return name.count > suffix.count + 1 && name.hasPrefix(".") && name.hasSuffix(suffix)
    }

    static func isDatalessPlaceholder(at url: URL) -> Bool {
        var st = stat()
        let inspected = url.withUnsafeFileSystemRepresentation { pointer -> Bool in
            guard let pointer else { return false }
            return lstat(pointer, &st) == 0
        }
        guard inspected else {
            return false
        }
        return (st.st_flags & sfDatalessFlag) != 0
    }

    static func validateSelection(_ urls: [URL], sawNonLocalItem: Bool = false) -> Result<[URL], SelectionResolutionError> {
        if sawNonLocalItem {
            return .failure(.nonLocalItem)
        }
        if urls.isEmpty {
            return .failure(.emptySelection)
        }
        if urls.count > maxSelectedRoots {
            return .failure(.tooManyItems)
        }
        for url in urls {
            guard url.isFileURL, url.path.hasPrefix("/") else {
                return .failure(.nonLocalItem)
            }
            if isICloudPlaceholderName(url.lastPathComponent) || isDatalessPlaceholder(at: url) {
                return .failure(.cloudPlaceholder)
            }
        }
        return .success(urls)
    }

    /// Resolves the enclosing host `.app` bundle from `Contents/PlugIns/<name>.appex`
    /// and verifies its `CFBundleIdentifier` matches `expectedHostBundleID`.
    static func resolveHostAppBundle(
        extensionBundleURL: URL,
        expectedHostBundleID: String
    ) -> Result<URL, SelectionResolutionError> {
        guard !expectedHostBundleID.isEmpty else {
            return .failure(.hostBundleUnavailable)
        }
        let pluginsDir = extensionBundleURL.deletingLastPathComponent()
        guard pluginsDir.lastPathComponent == "PlugIns" else {
            return .failure(.hostBundleUnavailable)
        }
        let contentsDir = pluginsDir.deletingLastPathComponent()
        guard contentsDir.lastPathComponent == "Contents" else {
            return .failure(.hostBundleUnavailable)
        }
        let hostAppURL = contentsDir.deletingLastPathComponent()
        guard hostAppURL.pathExtension == "app" else {
            return .failure(.hostBundleUnavailable)
        }
        let hostPlistURL = contentsDir.appendingPathComponent("Info.plist")
        guard
            let plist = NSDictionary(contentsOf: hostPlistURL),
            let actualBundleID = plist["CFBundleIdentifier"] as? String,
            actualBundleID == expectedHostBundleID
        else {
            return .failure(.hostBundleUnavailable)
        }
        return .success(hostAppURL)
    }
}
