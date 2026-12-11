import AppKit
import Foundation
import OSLog
import UniformTypeIdentifiers

@objc(WindShareShareViewController)
final class ShareViewController: NSViewController {
    private static let hostBundleIdInfoKey = "WindShareHostBundleIdentifier"
    private static let logger = Logger(
        subsystem: Bundle.main.bundleIdentifier ?? "top.ourworld.WindShare.ShareExtension",
        category: "share-extension"
    )

    private var didStartHandoff = false
    private let statusLabel = NSTextField(wrappingLabelWithString: "Opening WindShare…")
    private let closeButton = NSButton(title: "Close", target: nil, action: nil)

    override func loadView() {
        let root = NSView(frame: NSRect(x: 0, y: 0, width: 320, height: 112))
        root.translatesAutoresizingMaskIntoConstraints = false

        statusLabel.font = NSFont.systemFont(ofSize: 13)
        statusLabel.textColor = .labelColor
        statusLabel.translatesAutoresizingMaskIntoConstraints = false

        closeButton.target = self
        closeButton.action = #selector(dismissExtension)
        closeButton.bezelStyle = .rounded
        closeButton.isHidden = true
        closeButton.translatesAutoresizingMaskIntoConstraints = false

        root.addSubview(statusLabel)
        root.addSubview(closeButton)

        NSLayoutConstraint.activate([
            root.widthAnchor.constraint(greaterThanOrEqualToConstant: 300),
            root.heightAnchor.constraint(greaterThanOrEqualToConstant: 96),
            statusLabel.leadingAnchor.constraint(equalTo: root.leadingAnchor, constant: 18),
            statusLabel.trailingAnchor.constraint(equalTo: root.trailingAnchor, constant: -18),
            statusLabel.topAnchor.constraint(equalTo: root.topAnchor, constant: 18),
            closeButton.topAnchor.constraint(equalTo: statusLabel.bottomAnchor, constant: 14),
            closeButton.trailingAnchor.constraint(equalTo: root.trailingAnchor, constant: -18),
            closeButton.bottomAnchor.constraint(equalTo: root.bottomAnchor, constant: -16),
        ])
        self.view = root
    }

    override func viewDidAppear() {
        super.viewDidAppear()
        guard !didStartHandoff else { return }
        didStartHandoff = true
        handoffSelection()
    }

    private func handoffSelection() {
        let inputItems = (extensionContext?.inputItems as? [NSExtensionItem]) ?? []
        let attachments = inputItems.flatMap { $0.attachments ?? [] }
        guard !attachments.isEmpty else {
            presentError(SelectionResolutionError.emptySelection.localizedMessage)
            return
        }
        if attachments.count > SelectionResolver.maxSelectedRoots {
            presentError(SelectionResolutionError.tooManyItems.localizedMessage)
            return
        }

        let lock = NSLock()
        var resolved = Array<URL?>(repeating: nil, count: attachments.count)
        var sawNonLocalItem = false
        let group = DispatchGroup()
        let fileURLType = UTType.fileURL.identifier

        for (index, provider) in attachments.enumerated() {
            guard provider.hasItemConformingToTypeIdentifier(fileURLType) else {
                lock.lock()
                sawNonLocalItem = true
                lock.unlock()
                continue
            }
            group.enter()
            provider.loadItem(forTypeIdentifier: fileURLType, options: nil) { item, error in
                defer { group.leave() }
                if let error {
                    Self.logger.warning("Attachment \(index) failed to load: \(error.localizedDescription, privacy: .public)")
                }
                let decoded = SelectionResolver.decodeFileURL(from: item)
                lock.lock()
                if let decoded {
                    resolved[index] = decoded
                } else {
                    sawNonLocalItem = true
                }
                lock.unlock()
            }
        }

        group.notify(queue: .main) { [weak self] in
            guard let self else { return }
            let urls = resolved.compactMap { $0 }
            self.openHostApp(with: SelectionResolver.validateSelection(urls, sawNonLocalItem: sawNonLocalItem))
        }
    }

    private func openHostApp(with validation: Result<[URL], SelectionResolutionError>) {
        let urls: [URL]
        switch validation {
        case .success(let valid):
            urls = valid
        case .failure(let error):
            Self.logger.warning("Share selection rejected: \(error.localizedMessage, privacy: .public)")
            presentError(error.localizedMessage)
            return
        }

        let expectedBundleID =
            (Bundle.main.object(forInfoDictionaryKey: Self.hostBundleIdInfoKey) as? String) ?? ""
        let hostAppURL: URL
        switch SelectionResolver.resolveHostAppBundle(
            extensionBundleURL: Bundle.main.bundleURL,
            expectedHostBundleID: expectedBundleID
        ) {
        case .success(let resolvedHost):
            hostAppURL = resolvedHost
        case .failure(let error):
            Self.logger.error("Host app bundle resolution failed for expected ID \(expectedBundleID, privacy: .public)")
            presentError(error.localizedMessage)
            return
        }

        let configuration = NSWorkspace.OpenConfiguration()
        configuration.activates = true
        configuration.addsToRecentItems = false

        NSWorkspace.shared.open(urls, withApplicationAt: hostAppURL, configuration: configuration) { [weak self] _, error in
            DispatchQueue.main.async {
                guard let self else { return }
                if let error {
                    Self.logger.error("Failed to open WindShare host app: \(error.localizedDescription, privacy: .public)")
                    self.presentError("Could not open WindShare: \(error.localizedDescription)")
                    return
                }
                Self.logger.info("Forwarded \(urls.count) item(s) to WindShare host app")
                self.extensionContext?.completeRequest(returningItems: nil, completionHandler: nil)
            }
        }
    }

    private func presentError(_ message: String) {
        statusLabel.stringValue = message
        closeButton.isHidden = false
    }

    @objc private func dismissExtension() {
        let error = NSError(
            domain: Bundle.main.bundleIdentifier ?? "top.ourworld.WindShare.ShareExtension",
            code: NSUserCancelledError,
            userInfo: [NSLocalizedDescriptionKey: statusLabel.stringValue]
        )
        extensionContext?.cancelRequest(withError: error)
    }
}
