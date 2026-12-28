// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import AppKit
import CoreGraphics
import Foundation
import WebKit

/// Breaks the strong reference cycle between WKUserContentController and its message handler.
@MainActor
final class WeakScriptMessageHandler: NSObject, WKScriptMessageHandler {
    private weak var target: WKScriptMessageHandler?

    init(target: WKScriptMessageHandler) {
        self.target = target
        super.init()
    }

    func userContentController(
        _ userContentController: WKUserContentController,
        didReceive message: WKScriptMessage
    ) {
        target?.userContentController(userContentController, didReceive: message)
    }
}

/// Strict WebKit policy allowing ONLY the configured server origin and `/computer-use.html`.
/// Blocks `window.open`, file URLs, cross-origin navigations, and downloads.
@MainActor
final class LockedWebViewDelegate: NSObject, WKNavigationDelegate, WKUIDelegate {
    private let allowedScheme: String
    private let allowedHost: String
    private let allowedPort: Int
    private let allowedPath: String

    var onWebContentTerminated: (@MainActor (WKWebView) -> Void)?
    var onProvisionalNavigationFailed: (@MainActor (WKWebView, Error) -> Void)?

    init(serverURL: URL, allowedPath: String = "/computer-use.html") {
        let scheme = (serverURL.scheme ?? "http").lowercased()
        self.allowedScheme = scheme
        self.allowedHost = (serverURL.host ?? "127.0.0.1").lowercased()
        self.allowedPort = serverURL.port ?? (scheme == "https" ? 443 : 80)
        self.allowedPath = allowedPath
        super.init()
    }

    func isAllowedURL(_ url: URL) -> Bool {
        guard let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              scheme == allowedScheme,
              let host = url.host?.lowercased(),
              host == allowedHost
        else {
            return false
        }
        let port = url.port ?? (scheme == "https" ? 443 : 80)
        guard port == allowedPort else { return false }
        return url.path == allowedPath
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationAction: WKNavigationAction,
        decisionHandler: @escaping (WKNavigationActionPolicy) -> Void
    ) {
        // Block target="_blank" / window.open requests and downloads.
        guard navigationAction.targetFrame != nil,
              !navigationAction.shouldPerformDownload,
              let url = navigationAction.request.url,
              isAllowedURL(url)
        else {
            decisionHandler(.cancel)
            return
        }
        decisionHandler(.allow)
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationResponse: WKNavigationResponse,
        decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void
    ) {
        guard navigationResponse.canShowMIMEType,
              let url = navigationResponse.response.url,
              isAllowedURL(url)
        else {
            decisionHandler(.cancel)
            return
        }
        if let httpResponse = navigationResponse.response as? HTTPURLResponse,
           let disposition = httpResponse.value(forHTTPHeaderField: "Content-Disposition")?.lowercased(),
           disposition.contains("attachment")
        {
            decisionHandler(.cancel)
            return
        }
        decisionHandler(.allow)
    }

    func webView(
        _ webView: WKWebView,
        createWebViewWith configuration: WKWebViewConfiguration,
        for navigationAction: WKNavigationAction,
        windowFeatures: WKWindowFeatures
    ) -> WKWebView? {
        return nil
    }

    func webView(
        _ webView: WKWebView,
        runOpenPanelWith parameters: WKOpenPanelParameters,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping ([URL]?) -> Void
    ) {
        completionHandler(nil)
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        if let onWebContentTerminated {
            onWebContentTerminated(webView)
        } else {
            webView.reload()
        }
    }

    func webView(
        _ webView: WKWebView,
        didFailProvisionalNavigation navigation: WKNavigation!,
        withError error: Error
    ) {
        if let onProvisionalNavigationFailed {
            onProvisionalNavigationFailed(webView, error)
        } else {
            let nsErr = error as NSError
            if nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled {
                return
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) { [weak webView] in
                webView?.reload()
            }
        }
    }
}

final class OverlayWindow: NSPanel {
    override var canBecomeKey: Bool { false }
    override var canBecomeMain: Bool { false }
}

@MainActor
final class OverlayManager: NSObject, WKScriptMessageHandler {
    static let messageHandlerName = "adkcuOverlay"
    static let heartbeatFreshnessSeconds: TimeInterval = 3.0
    static let maxHitRectCount = 64
    /// 8 Hz (125 ms) window-tracking cadence while anchored annotations are active.
    static let windowTrackIntervalSeconds: TimeInterval = 0.125
    /// Minimum window movement delta (points) before shifting anchored annotations.
    static let windowMoveThresholdPt: CGFloat = 2.0
    /// Minimum relative window resize delta before proportionally rescaling anchored annotations.
    static let windowScaleThreshold: CGFloat = 0.015
    /// Minimum pixel/point spacing (`36×32 px`) between collision-filtered SoM number badges.
    nonisolated static let somBadgeMinSpacingXPt: CGFloat = 36.0
    nonisolated static let somBadgeMinSpacingYPt: CGFloat = 32.0
    /// Default lifetime (20 s) for `"show numbers"` Set-of-Mark overlay badges.
    nonisolated static let somBadgeDefaultTTLSeconds: TimeInterval = 20.0

    struct WindowAnchor: Equatable {
        let pid: pid_t
        let windowNumber: CGWindowID
        let initialBounds: CGRect
    }

    private struct HoverRectItem: Equatable {
        let id: String
        let rect: CGRect
    }

    private struct TrackedAnnotation {
        let id: String
        let displayID: CGDirectDisplayID
        let anchor: WindowAnchor
        var basePayload: [String: Any]
        var appliedDxPt: CGFloat
        var appliedDyPt: CGFloat
        var appliedScaleX: CGFloat = 1.0
        var appliedScaleY: CGFloat = 1.0
        var expiresAtUptime: TimeInterval?
    }

    /// Keep full-screen transparent overlays above normal app windows (layer 0) but
    /// strictly below macOS TCC `UserNotificationCenter` consent prompts (`modalPanel`, layer 8)
    /// so WindowServer anti-clickjacking never blocks clicks on Allow / Don't Allow.
    nonisolated static let overlayWindowLevel = NSWindow.Level(
        rawValue: Int(CGWindowLevelForKey(.floatingWindow))
    )

    private final class OverlayEntry {
        let displayID: CGDirectDisplayID
        let window: OverlayWindow
        let webView: WKWebView
        var hitRects: [CGRect] = []
        var hoverRects: [HoverRectItem] = []
        var lastHoveredIds: [String] = []
        var isReady: Bool = false
        var hasVisibleContent: Bool = false
        var lastHeartbeat: TimeInterval = 0
        var pendingScripts: [String] = []
        var reloadAttempts: Int = 0
        var reloadWorkItem: DispatchWorkItem?

        init(displayID: CGDirectDisplayID, window: OverlayWindow, webView: WKWebView) {
            self.displayID = displayID
            self.window = window
            self.webView = webView
        }
    }

    var onHitRectsChanged: (@MainActor () -> Void)?
    var onAnnotationsCleared: (@MainActor ([String]) -> Void)?
    var onDismissOverlay: (@MainActor ([String]) -> Void)?

    private(set) var isGhostCursorVisible: Bool = false

    var targetDisplayID: CGDirectDisplayID = CGMainDisplayID() {
        didSet {
            guard targetDisplayID != oldValue else { return }
            clearNonTargetOverlays(keeping: targetDisplayID)
        }
    }

    private let serverURL: URL
    private let webPolicy: LockedWebViewDelegate
    private var entries: [CGDirectDisplayID: OverlayEntry] = [:]
    private var screenObserver: NSObjectProtocol?
    private var globalMouseMonitor: Any?
    private var localMouseMonitor: Any?
    private var heartbeatExpiryWorkItem: DispatchWorkItem?
    private var windowTrackTimer: Timer?
    private var trackedAnnotations: [String: TrackedAnnotation] = [:]

    private var isSyntheticBurstActive: Bool = false
    private var isVisible: Bool = true
    private var hasInteractiveRects: Bool = false
    private var lastClearedForDisplayID: CGDirectDisplayID?

    init(serverURL: URL) {
        self.serverURL = serverURL
        self.webPolicy = LockedWebViewDelegate(serverURL: serverURL, allowedPath: "/computer-use.html")
        super.init()
        self.webPolicy.onWebContentTerminated = { [weak self] webView in
            self?.scheduleEntryRecovery(for: webView)
        }
        self.webPolicy.onProvisionalNavigationFailed = { [weak self] webView, error in
            let nsErr = error as NSError
            if nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled {
                return
            }
            self?.scheduleEntryRecovery(for: webView)
        }
    }

    private func scheduleEntryRecovery(for webView: WKWebView) {
        guard let entry = entries.values.first(where: { $0.webView === webView }),
              let url = overlayURL()
        else {
            return
        }
        entry.isReady = false
        entry.hitRects = []
        entry.hoverRects = []
        entry.lastHoveredIds = []
        entry.lastHeartbeat = 0
        entry.window.ignoresMouseEvents = true
        syncInteractiveState()

        guard entry.reloadAttempts < 5 else { return }
        entry.reloadAttempts += 1
        let delay = min(0.5 * pow(2.0, Double(entry.reloadAttempts - 1)), 8.0)
        entry.reloadWorkItem?.cancel()
        let displayID = entry.displayID
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, let current = self.entries[displayID] else { return }
                current.reloadWorkItem = nil
                current.webView.load(URLRequest(url: url))
            }
        }
        entry.reloadWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + delay, execute: work)
    }

    func start() {
        rebuildOverlays()

        if screenObserver == nil {
            screenObserver = NotificationCenter.default.addObserver(
                forName: NSApplication.didChangeScreenParametersNotification,
                object: nil,
                queue: .main
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.rebuildOverlays()
                }
            }
        }
    }

    func stop() {
        stopMouseMonitoring()
        cancelHeartbeatExpiryCheck()
        stopWindowTracking()
        trackedAnnotations.removeAll()
        isGhostCursorVisible = false

        if let observer = screenObserver {
            NotificationCenter.default.removeObserver(observer)
            screenObserver = nil
        }

        teardownOverlays()
    }

    private func startMouseMonitoringIfNeeded() {
        let mask: NSEvent.EventTypeMask = [
            .mouseMoved,
            .leftMouseDragged,
            .rightMouseDragged,
            .otherMouseDragged,
        ]
        if globalMouseMonitor == nil {
            globalMouseMonitor = NSEvent.addGlobalMonitorForEvents(matching: mask) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.evaluateClickThrough()
                }
            }
        }
        if localMouseMonitor == nil {
            localMouseMonitor = NSEvent.addLocalMonitorForEvents(matching: mask) { [weak self] event in
                self?.evaluateClickThrough()
                return event
            }
        }
        scheduleHeartbeatExpiryCheck()
    }

    private func stopMouseMonitoring() {
        if let monitor = globalMouseMonitor {
            NSEvent.removeMonitor(monitor)
            globalMouseMonitor = nil
        }
        if let monitor = localMouseMonitor {
            NSEvent.removeMonitor(monitor)
            localMouseMonitor = nil
        }
        cancelHeartbeatExpiryCheck()
    }

    private func scheduleHeartbeatExpiryCheck() {
        heartbeatExpiryWorkItem?.cancel()
        heartbeatExpiryWorkItem = nil
        guard hasInteractiveRects else { return }

        let now = ProcessInfo.processInfo.systemUptime
        var nextRemaining: TimeInterval = Self.heartbeatFreshnessSeconds
        for entry in entries.values where !entry.hitRects.isEmpty || !entry.hoverRects.isEmpty {
            let age = max(0, now - entry.lastHeartbeat)
            let rem = max(0.05, Self.heartbeatFreshnessSeconds - age + 0.05)
            nextRemaining = min(nextRemaining, rem)
        }
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.heartbeatExpiryWorkItem = nil
                self.evaluateClickThrough()
            }
        }
        heartbeatExpiryWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + nextRemaining, execute: work)
    }

    private func cancelHeartbeatExpiryCheck() {
        heartbeatExpiryWorkItem?.cancel()
        heartbeatExpiryWorkItem = nil
    }

    private func forceAllClickThrough() {
        for entry in entries.values {
            if !entry.window.ignoresMouseEvents {
                entry.window.ignoresMouseEvents = true
            }
        }
    }

    private func syncInteractiveState() {
        let next = isVisible && entries.values.contains(where: { !$0.hitRects.isEmpty || !$0.hoverRects.isEmpty })
        hasInteractiveRects = next
        if next {
            startMouseMonitoringIfNeeded()
        } else {
            stopMouseMonitoring()
            forceAllClickThrough()
            for entry in entries.values where !entry.lastHoveredIds.isEmpty {
                emitHoverIdsIfChanged([], to: entry)
            }
        }
    }

    func setVisible(_ visible: Bool) {
        isVisible = visible
        for entry in entries.values {
            if visible && entry.displayID == targetDisplayID && entry.hasVisibleContent {
                entry.window.orderFrontRegardless()
            } else {
                entry.window.ignoresMouseEvents = true
                entry.window.orderOut(nil)
            }
        }
        syncInteractiveState()
        syncWindowTrackingTimer()
        if visible && hasInteractiveRects {
            evaluateClickThrough()
        }
    }

    func setSyntheticBurstActive(_ active: Bool) {
        isSyntheticBurstActive = active
        if active {
            // Fail-safe: force full click-through before any synthetic pointer event fires.
            forceAllClickThrough()
        } else {
            evaluateClickThrough()
        }
    }

    func updatePhysicalCursor(cgPoint: CGPoint) {
        _ = cgPoint
        guard hasInteractiveRects else {
            forceAllClickThrough()
            return
        }
        evaluateClickThrough()
    }

    /// Returns all currently active interactive overlay hitRects in global CG coordinates.
    func currentInteractiveCGRects() -> [CGRect] {
        guard isVisible, hasInteractiveRects else { return [] }
        let now = ProcessInfo.processInfo.systemUptime
        var rects: [CGRect] = []
        for entry in entries.values {
            guard now - entry.lastHeartbeat < Self.heartbeatFreshnessSeconds,
                  !entry.hitRects.isEmpty
            else {
                continue
            }
            let winFrame = entry.window.frame
            for local in entry.hitRects {
                let appKitRect = CGRect(
                    x: winFrame.minX + local.minX,
                    y: winFrame.maxY - local.maxY,
                    width: local.width,
                    height: local.height
                )
                rects.append(DisplayGeometry.appKitRectToCG(appKitRect))
            }
        }
        return rects
    }

    /// Returns true if the CoreGraphics point lies inside any active interactive overlay hitRect.
    func containsInteractiveCGPoint(_ cgPoint: CGPoint) -> Bool {
        guard isVisible, hasInteractiveRects else { return false }
        let now = ProcessInfo.processInfo.systemUptime
        let appKitPoint = DisplayGeometry.cgPointToAppKit(cgPoint)
        for entry in entries.values {
            guard now - entry.lastHeartbeat < Self.heartbeatFreshnessSeconds,
                  entry.window.frame.contains(appKitPoint)
            else {
                continue
            }
            let localPoint = CGPoint(
                x: appKitPoint.x - entry.window.frame.minX,
                y: entry.window.frame.maxY - appKitPoint.y
            )
            if entry.hitRects.contains(where: { $0.contains(localPoint) }) {
                return true
            }
        }
        return false
    }

    /// Classifies whether an inbound overlay frame introduces visible content,
    /// clears all visible content, or leaves existing visibility unchanged.
    enum OverlayContentTransition: Equatable, Sendable {
        case show
        case hide
        case unchanged
    }

    nonisolated static func classifyOverlayContentTransition(jsonString: String) -> OverlayContentTransition {
        guard let data = jsonString.data(using: .utf8),
              let dict = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let type = dict["type"] as? String
        else {
            return .unchanged
        }
        switch type {
        case "add_annotation", "show_card", "update_card", "show_text":
            return .show
        case "show_numbers":
            if let items = (dict["badges"] as? [[String: Any]])
                ?? (dict["controls"] as? [[String: Any]])
                ?? (dict["annotations"] as? [[String: Any]])
                ?? (dict["elements"] as? [[String: Any]])
            {
                return items.isEmpty ? .unchanged : .show
            }
            return .unchanged
        case "set_cursor":
            if let cursor = dict["cursor"] as? [String: Any],
               let visible = cursor["visible"] as? Bool, !visible
            {
                return .unchanged
            }
            return .show
        case "clear":
            if let ids = dict["ids"] as? [String], !ids.isEmpty {
                return .unchanged
            }
            // Only order out on clear when pinned cards are also cleared; otherwise pinned cards stay visible.
            return (dict["include_pinned"] as? Bool) == true ? .hide : .unchanged
        case "snapshot", "overlay", "ready":
            let snap = (dict["snapshot"] as? [String: Any])
                ?? (dict["overlays"] as? [String: Any])
            guard let snap else { return .unchanged }
            let annotations = (snap["annotations"] as? [Any]) ?? []
            let cards = (snap["cards"] as? [Any]) ?? []
            let bannerText: String = {
                if let banner = snap["banner"] as? [String: Any],
                   let text = banner["text"] as? String
                {
                    return text.trimmingCharacters(in: .whitespacesAndNewlines)
                }
                return ""
            }()
            let cursorVisible: Bool = {
                if let cursor = snap["cursor"] as? [String: Any] {
                    return (cursor["visible"] as? Bool) ?? true
                }
                return false
            }()
            if annotations.isEmpty && cards.isEmpty && bannerText.isEmpty && !cursorVisible {
                return .hide
            }
            return .show
        default:
            return .unchanged
        }
    }

    func sendOverlayEvent(jsonString: String, displayID: CGDirectDisplayID? = nil) {
        let resolvedDisplayID = displayID ?? targetDisplayID
        let target: OverlayEntry?
        if let entry = entries[resolvedDisplayID] {
            target = entry
        } else if let mainEntry = entries[CGMainDisplayID()] {
            target = mainEntry
        } else {
            target = entries.values.first
        }
        guard let target else { return }
        if target.displayID != lastClearedForDisplayID {
            clearNonTargetOverlays(keeping: target.displayID)
        }
        let transition = Self.classifyOverlayContentTransition(jsonString: jsonString)
        let effectiveScripts = trackOverlayEventAndApplyOffsets(
            jsonString: jsonString,
            displayID: target.displayID
        )
        if !effectiveScripts.isEmpty {
            deliverEventJSONs(effectiveScripts, to: target)
        }
        switch transition {
        case .show:
            target.hasVisibleContent = true
            if isVisible && !target.window.isVisible {
                target.window.orderFrontRegardless()
            }
        case .hide:
            target.hasVisibleContent = false
            target.window.ignoresMouseEvents = true
            if target.window.isVisible {
                target.window.orderOut(nil)
            }
        case .unchanged:
            break
        }
    }

    private func clearNonTargetOverlays(keeping activeDisplayID: CGDirectDisplayID) {
        lastClearedForDisplayID = activeDisplayID
        trackedAnnotations = trackedAnnotations.filter { $0.value.displayID == activeDisplayID }
        syncWindowTrackingTimer()
        let clearJSON = #"{"type":"clear","include_pinned":true}"#
        var clearedAny = false
        for (id, entry) in entries where id != activeDisplayID {
            if !entry.hitRects.isEmpty || !entry.hoverRects.isEmpty {
                entry.hitRects = []
                entry.hoverRects = []
                emitHoverIdsIfChanged([], to: entry)
                clearedAny = true
            }
            entry.hasVisibleContent = false
            entry.window.ignoresMouseEvents = true
            if entry.window.isVisible {
                entry.window.orderOut(nil)
                deliverEventJSON(clearJSON, to: entry)
            }
        }
        if clearedAny {
            syncInteractiveState()
            onHitRectsChanged?()
        }
    }

    private func deliverEventJSON(_ jsonString: String, to entry: OverlayEntry) {
        deliverEventJSONs([jsonString], to: entry)
    }

    private func deliverEventJSONs(_ jsonStrings: [String], to entry: OverlayEntry) {
        guard !jsonStrings.isEmpty else { return }
        if entry.isReady {
            if jsonStrings.count == 1, let single = jsonStrings.first {
                entry.webView.callAsyncJavaScript(
                    "if (window.__adkcuOnOverlayEvent) { window.__adkcuOnOverlayEvent(JSON.parse(raw)); }",
                    arguments: ["raw": single],
                    in: nil,
                    in: .page,
                    completionHandler: nil
                )
            } else {
                entry.webView.callAsyncJavaScript(
                    "if (window.__adkcuOnOverlayEvent) { for (const raw of items) { try { window.__adkcuOnOverlayEvent(JSON.parse(raw)); } catch (e) {} } }",
                    arguments: ["items": jsonStrings],
                    in: nil,
                    in: .page,
                    completionHandler: nil
                )
            }
        } else {
            let maxQueued = 64
            entry.pendingScripts.append(contentsOf: jsonStrings)
            if entry.pendingScripts.count > maxQueued {
                entry.pendingScripts.removeFirst(entry.pendingScripts.count - maxQueued)
            }
        }
    }

    // MARK: - Window Lifecycle

    private func rebuildOverlays() {
        guard let url = overlayURL() else {
            teardownOverlays()
            return
        }

        var currentScreens: [CGDirectDisplayID: NSScreen] = [:]
        for screen in NSScreen.screens {
            if let displayID = DisplayGeometry.displayID(for: screen) {
                currentScreens[displayID] = screen
            }
        }

        // Preserve existing WebViews and annotations when the display list and frames
        // are unchanged (macOS fires screen parameter notifications on Dock/menu changes).
        if !entries.isEmpty && entries.count == currentScreens.count {
            let unchanged = entries.allSatisfy { displayID, entry in
                guard let screen = currentScreens[displayID] else { return false }
                return entry.window.frame == screen.frame
            }
            if unchanged {
                return
            }
        }

        // Tear down only entries whose displays disappeared.
        let removedIDs = entries.keys.filter { currentScreens[$0] == nil }
        for displayID in removedIDs {
            if let entry = entries.removeValue(forKey: displayID) {
                teardownEntry(entry)
            }
            trackedAnnotations = trackedAnnotations.filter { $0.value.displayID != displayID }
            if lastClearedForDisplayID == displayID {
                lastClearedForDisplayID = nil
            }
        }

        // Update frames on surviving displays or create entries for newly attached displays.
        for (displayID, screen) in currentScreens {
            if let existing = entries[displayID] {
                if existing.window.frame != screen.frame {
                    existing.window.setFrame(screen.frame, display: true)
                    existing.webView.frame = NSRect(origin: .zero, size: screen.frame.size)
                }
                if isVisible && displayID == targetDisplayID && existing.hasVisibleContent {
                    existing.window.orderFrontRegardless()
                }
            } else {
                let entry = makeOverlayEntry(for: screen, displayID: displayID, url: url)
                entries[displayID] = entry
                // Keep newly created empty overlays ordered out until content arrives so
                // no idle full-screen window sits in WindowServer's occlusion tree.
            }
        }

        syncWindowTrackingTimer()
        syncInteractiveState()
    }

    private func teardownEntry(_ entry: OverlayEntry) {
        entry.reloadWorkItem?.cancel()
        entry.reloadWorkItem = nil
        for area in entry.webView.trackingAreas {
            entry.webView.removeTrackingArea(area)
        }
        entry.webView.configuration.userContentController.removeScriptMessageHandler(
            forName: Self.messageHandlerName
        )
        entry.webView.navigationDelegate = nil
        entry.webView.uiDelegate = nil
        entry.window.orderOut(nil)
        entry.window.close()
    }

    private func teardownOverlays() {
        for entry in entries.values {
            teardownEntry(entry)
        }
        entries.removeAll()
        trackedAnnotations.removeAll()
        stopWindowTracking()
        isGhostCursorVisible = false
        lastClearedForDisplayID = nil
        syncInteractiveState()
    }

    private func overlayURL() -> URL? {
        var components = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        components?.path = "/computer-use.html"
        components?.fragment = "/overlay"
        return components?.url
    }

    private func makeOverlayEntry(
        for screen: NSScreen,
        displayID: CGDirectDisplayID,
        url: URL
    ) -> OverlayEntry {
        let window = OverlayWindow(
            contentRect: screen.frame,
            styleMask: [.borderless, .nonactivatingPanel],
            backing: .buffered,
            defer: false,
            screen: screen
        )
        window.isReleasedWhenClosed = false
        window.setFrame(screen.frame, display: true)
        window.level = Self.overlayWindowLevel
        window.isOpaque = false
        window.backgroundColor = .clear
        window.hasShadow = false
        window.hidesOnDeactivate = false
        window.collectionBehavior = [
            .canJoinAllSpaces,
            .stationary,
            .fullScreenAuxiliary,
            .ignoresCycle,
        ]
        window.ignoresMouseEvents = true

        let config = WKWebViewConfiguration()
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        config.defaultWebpagePreferences.allowsContentJavaScript = true

        let contentController = WKUserContentController()
        let bootstrapJS = "window.__adkcuDisplayId = \(displayID);"
        contentController.addUserScript(
            WKUserScript(source: bootstrapJS, injectionTime: .atDocumentStart, forMainFrameOnly: true)
        )
        contentController.add(WeakScriptMessageHandler(target: self), name: Self.messageHandlerName)
        config.userContentController = contentController

        let webView = HudWebView(frame: NSRect(origin: .zero, size: screen.frame.size), configuration: config)
        webView.autoresizingMask = [.width, .height]
        webView.navigationDelegate = webPolicy
        webView.uiDelegate = webPolicy
        webView.setValue(false, forKey: "drawsBackground")
        webView.wantsLayer = true
        webView.layer?.backgroundColor = NSColor.clear.cgColor

        let trackingArea = NSTrackingArea(
            rect: .zero,
            options: [.mouseEnteredAndExited, .mouseMoved, .activeAlways, .inVisibleRect],
            owner: self,
            userInfo: ["displayID": displayID]
        )
        webView.addTrackingArea(trackingArea)

        window.contentView = webView
        webView.load(URLRequest(url: url))

        return OverlayEntry(displayID: displayID, window: window, webView: webView)
    }

    @objc func mouseEntered(with event: NSEvent) {
        evaluateClickThrough()
    }

    @objc func mouseExited(with event: NSEvent) {
        evaluateClickThrough()
    }

    @objc func mouseMoved(with event: NSEvent) {
        evaluateClickThrough()
    }

    // MARK: - Window-Tracking Annotations (8 Hz)

    private func syncWindowTrackingTimer() {
        if isVisible && !trackedAnnotations.isEmpty {
            startWindowTrackingIfNeeded()
        } else {
            stopWindowTracking()
        }
    }

    private func startWindowTrackingIfNeeded() {
        guard windowTrackTimer == nil else { return }
        let timer = Timer(timeInterval: Self.windowTrackIntervalSeconds, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.pollTrackedWindows()
            }
        }
        RunLoop.main.add(timer, forMode: .common)
        windowTrackTimer = timer
    }

    private func stopWindowTracking() {
        windowTrackTimer?.invalidate()
        windowTrackTimer = nil
    }

    private func trackOverlayEventAndApplyOffsets(
        jsonString: String,
        displayID: CGDirectDisplayID
    ) -> [String] {
        guard let data = jsonString.data(using: .utf8),
              var dict = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              let eventType = dict["type"] as? String
        else {
            return []
        }

        var modified = false

        switch eventType {
        case "show_numbers":
            let ttl = Self.finiteDouble(dict["ttl_s"]) ?? Self.somBadgeDefaultTTLSeconds
            let rawItems = (dict["badges"] as? [[String: Any]])
                ?? (dict["controls"] as? [[String: Any]])
                ?? (dict["annotations"] as? [[String: Any]])
                ?? []
            // Both `server.go` (`badges` built from `ax_controls_snapshot`) and local
            // `controls` supply control center `(x, y)` plus `(w, h)`; whenever `w > 0 && h > 0`,
            // offset to the control's top-left corner unless `coords_are_top_left == true`.
            let coordsAreCenter = (dict["coords_are_top_left"] as? Bool) != true
            let badgeAnnotations = Self.buildCollisionFilteredSoMBadges(
                from: rawItems,
                coordsAreCenter: coordsAreCenter,
                ttlSeconds: ttl > 0 ? ttl : Self.somBadgeDefaultTTLSeconds,
                displayID: displayID
            )

            // Skip clearing & re-rendering when the currently rendered SoM badges on this
            // display already match the incoming badge IDs and coordinates (prevents flash
            // when an overlay snapshot is immediately followed by `show_numbers`).
            let nowUptime = ProcessInfo.processInfo.systemUptime
            let existingBadges = trackedAnnotations.values.filter {
                $0.displayID == displayID && Self.isSoMBadgeAnnotationID($0.id)
            }
            let allActive = existingBadges.allSatisfy { tracked in
                tracked.expiresAtUptime.map { $0 > nowUptime } ?? true
            }
            if allActive && Self.somBadgesMatchRendered(
                existing: existingBadges.map(\.basePayload),
                incoming: badgeAnnotations
            ) {
                let refreshedExpiry = badgeAnnotations.first.flatMap { Self.annotationExpiryUptime(from: $0) }
                if let refreshedExpiry {
                    for badge in existingBadges {
                        if var updated = trackedAnnotations[badge.id] {
                            updated.expiresAtUptime = refreshedExpiry
                            trackedAnnotations[badge.id] = updated
                        }
                    }
                }
                syncWindowTrackingTimer()
                return []
            }

            // Replace any previous SoM number badges on this display cleanly.
            let oldBadgeIDs = existingBadges.map(\.id)
            for oldID in oldBadgeIDs {
                trackedAnnotations.removeValue(forKey: oldID)
            }

            var outgoing: [String] = []
            outgoing.reserveCapacity(badgeAnnotations.count + (oldBadgeIDs.isEmpty ? 0 : 1))
            if !oldBadgeIDs.isEmpty,
               let clearJSON = Self.serializeJSONObject(["type": "clear", "ids": oldBadgeIDs])
            {
                outgoing.append(clearJSON)
            }

            // Capture CGWindowListCopyWindowInfo ONCE per event instead of once per badge.
            let anchorSnapshot = badgeAnnotations.isEmpty
                ? nil
                : Self.captureAnchorWindowSnapshot(displayID: displayID)

            for ann in badgeAnnotations {
                if let id = ann["id"] as? String, !id.isEmpty,
                   let anchorSnapshot,
                   let anchor = Self.captureFrontmostWindowAnchor(
                    for: ann,
                    displayID: displayID,
                    windowSnapshot: anchorSnapshot
                   )
                {
                    trackedAnnotations[id] = TrackedAnnotation(
                        id: id,
                        displayID: displayID,
                        anchor: anchor,
                        basePayload: ann,
                        appliedDxPt: 0,
                        appliedDyPt: 0,
                        expiresAtUptime: Self.annotationExpiryUptime(from: ann)
                    )
                }
                if let addJSON = Self.serializeJSONObject([
                    "type": "add_annotation",
                    "annotation": ann,
                ]) {
                    outgoing.append(addJSON)
                }
            }

            syncWindowTrackingTimer()
            return outgoing

        case "add_annotation":
            if var annotation = dict["annotation"] as? [String: Any],
               let id = annotation["id"] as? String,
               !id.isEmpty
            {
                if Self.isSoMBadgeAnnotation(annotation) {
                    if Self.somBadgeCollidesWithTracked(
                        annotation,
                        displayID: displayID,
                        excludingID: id,
                        tracked: trackedAnnotations
                    ) {
                        return []
                    }
                    if Self.normalizeSoMBadgeAnnotation(&annotation) {
                        dict["annotation"] = annotation
                        modified = true
                    }
                }
                if let anchor = Self.captureFrontmostWindowAnchor(for: annotation, displayID: displayID) {
                    trackedAnnotations[id] = TrackedAnnotation(
                        id: id,
                        displayID: displayID,
                        anchor: anchor,
                        basePayload: annotation,
                        appliedDxPt: 0,
                        appliedDyPt: 0,
                        expiresAtUptime: Self.annotationExpiryUptime(from: annotation)
                    )
                } else {
                    trackedAnnotations.removeValue(forKey: id)
                }
            }

        case "remove_annotation":
            if let id = dict["id"] as? String {
                trackedAnnotations.removeValue(forKey: id)
            }

        case "clear":
            if let ids = dict["ids"] as? [String], !ids.isEmpty {
                for id in ids {
                    trackedAnnotations.removeValue(forKey: id)
                }
                if ids.contains("cursor") {
                    isGhostCursorVisible = false
                }
            } else {
                trackedAnnotations = trackedAnnotations.filter { $0.value.displayID != displayID }
                isGhostCursorVisible = false
            }

        case "set_cursor":
            if let cursor = dict["cursor"] as? [String: Any] {
                isGhostCursorVisible = (cursor["visible"] as? Bool) ?? true
            } else {
                isGhostCursorVisible = true
            }

        case "hide_cursor":
            isGhostCursorVisible = false

        case "snapshot", "overlay":
            if var snapshot = dict["snapshot"] as? [String: Any] {
                if let cursor = snapshot["cursor"] as? [String: Any] {
                    isGhostCursorVisible = (cursor["visible"] as? Bool) ?? true
                } else {
                    isGhostCursorVisible = false
                }
                if let annotations = snapshot["annotations"] as? [[String: Any]] {
                    let (filtered, didFilterBadges) = Self.filterSoMBadgeCollisions(
                        in: annotations,
                        displayID: displayID
                    )
                    let (updated, didRewrite) = reconcileTrackedSnapshot(
                        annotations: filtered,
                        displayID: displayID
                    )
                    if didFilterBadges || didRewrite {
                        snapshot["annotations"] = updated
                        dict["snapshot"] = snapshot
                        modified = true
                    }
                }
            }

        case "ready":
            if var overlays = dict["overlays"] as? [String: Any] {
                if let cursor = overlays["cursor"] as? [String: Any] {
                    isGhostCursorVisible = (cursor["visible"] as? Bool) ?? true
                } else {
                    isGhostCursorVisible = false
                }
                if let annotations = overlays["annotations"] as? [[String: Any]] {
                    let (filtered, didFilterBadges) = Self.filterSoMBadgeCollisions(
                        in: annotations,
                        displayID: displayID
                    )
                    let (updated, didRewrite) = reconcileTrackedSnapshot(
                        annotations: filtered,
                        displayID: displayID
                    )
                    if didFilterBadges || didRewrite {
                        overlays["annotations"] = updated
                        dict["overlays"] = overlays
                        modified = true
                    }
                }
            }

        default:
            break
        }

        syncWindowTrackingTimer()

        guard modified, let reencoded = Self.serializeJSONObject(dict) else {
            return [jsonString]
        }
        return [reencoded]
    }

    private func reconcileTrackedSnapshot(
        annotations: [[String: Any]],
        displayID: CGDirectDisplayID
    ) -> ([[String: Any]], Bool) {
        var incomingIDs = Set<String>()
        incomingIDs.reserveCapacity(annotations.count)
        for ann in annotations {
            if let id = ann["id"] as? String, !id.isEmpty {
                incomingIDs.insert(id)
            }
        }

        // Drop annotations on this display that are no longer in the snapshot.
        trackedAnnotations = trackedAnnotations.filter { id, tracked in
            tracked.displayID != displayID || incomingIDs.contains(id)
        }

        var output: [[String: Any]] = []
        output.reserveCapacity(annotations.count)
        var didRewrite = false
        var didCaptureWindowSnapshot = false
        var anchorSnapshot: AnchorWindowSnapshot?

        for ann in annotations {
            guard let id = ann["id"] as? String, !id.isEmpty else {
                output.append(ann)
                continue
            }

            if var existing = trackedAnnotations[id],
               existing.displayID == displayID,
               Self.annotationCoordsEqual(existing.basePayload, ann)
            {
                existing.basePayload = ann
                trackedAnnotations[id] = existing
                let hasShift = hypot(existing.appliedDxPt, existing.appliedDyPt) >= Self.windowMoveThresholdPt
                let hasScale = abs(existing.appliedScaleX - 1.0) >= Self.windowScaleThreshold
                    || abs(existing.appliedScaleY - 1.0) >= Self.windowScaleThreshold
                if hasShift || hasScale {
                    let shifted = Self.shiftedAnnotationPayload(
                        ann,
                        dxPt: existing.appliedDxPt,
                        dyPt: existing.appliedDyPt,
                        scaleX: existing.appliedScaleX,
                        scaleY: existing.appliedScaleY,
                        anchorBounds: existing.anchor.initialBounds,
                        displayID: displayID
                    )
                    output.append(shifted)
                    didRewrite = true
                } else {
                    output.append(ann)
                }
                continue
            }

            if !didCaptureWindowSnapshot {
                didCaptureWindowSnapshot = true
                anchorSnapshot = Self.captureAnchorWindowSnapshot(displayID: displayID)
            }
            if let anchorSnapshot,
               let anchor = Self.captureFrontmostWindowAnchor(
                for: ann,
                displayID: displayID,
                windowSnapshot: anchorSnapshot
               ) {
                trackedAnnotations[id] = TrackedAnnotation(
                    id: id,
                    displayID: displayID,
                    anchor: anchor,
                    basePayload: ann,
                    appliedDxPt: 0,
                    appliedDyPt: 0,
                    expiresAtUptime: Self.annotationExpiryUptime(from: ann)
                )
            } else {
                trackedAnnotations.removeValue(forKey: id)
            }
            output.append(ann)
        }

        return (output, didRewrite)
    }

    private func pollTrackedWindows() {
        guard isVisible, !trackedAnnotations.isEmpty else {
            stopWindowTracking()
            return
        }

        let now = ProcessInfo.processInfo.systemUptime
        for (id, tracked) in trackedAnnotations {
            if let expiry = tracked.expiresAtUptime, now >= expiry {
                trackedAnnotations.removeValue(forKey: id)
            }
        }
        guard !trackedAnnotations.isEmpty else {
            stopWindowTracking()
            return
        }

        let visibleWindows = Self.snapshotVisibleWindows()
        var idsToClearByDisplay: [CGDirectDisplayID: [String]] = [:]
        var terminatedIDs: [String] = []
        var updatesToDeliver: [(displayID: CGDirectDisplayID, payload: [String: Any])] = []

        for id in Array(trackedAnnotations.keys) {
            guard var tracked = trackedAnnotations[id] else { continue }
            guard let current = visibleWindows[tracked.anchor.windowNumber],
                  current.pid == tracked.anchor.pid
            else {
                // Only tell the server to prune annotations when the owning app actually
                // terminated; if it is still running (minimized or on another Space),
                // clear only the local overlay view so server-side overlays stay intact.
                let runningApp = NSRunningApplication(processIdentifier: tracked.anchor.pid)
                let appTerminated = runningApp.map(\.isTerminated) ?? true
                trackedAnnotations.removeValue(forKey: id)
                idsToClearByDisplay[tracked.displayID, default: []].append(id)
                if appTerminated {
                    terminatedIDs.append(id)
                }
                continue
            }

            let dxPt = current.bounds.minX - tracked.anchor.initialBounds.minX
            let dyPt = current.bounds.minY - tracked.anchor.initialBounds.minY
            let scaleX: CGFloat = tracked.anchor.initialBounds.width > 1.0
                ? min(max(current.bounds.width / tracked.anchor.initialBounds.width, 0.25), 4.0)
                : 1.0
            let scaleY: CGFloat = tracked.anchor.initialBounds.height > 1.0
                ? min(max(current.bounds.height / tracked.anchor.initialBounds.height, 0.25), 4.0)
                : 1.0
            let deltaSinceApplied = hypot(dxPt - tracked.appliedDxPt, dyPt - tracked.appliedDyPt)
            let scaleDelta = max(abs(scaleX - tracked.appliedScaleX), abs(scaleY - tracked.appliedScaleY))
            if deltaSinceApplied >= Self.windowMoveThresholdPt || scaleDelta >= Self.windowScaleThreshold {
                tracked.appliedDxPt = dxPt
                tracked.appliedDyPt = dyPt
                tracked.appliedScaleX = scaleX
                tracked.appliedScaleY = scaleY
                trackedAnnotations[id] = tracked
                let shifted = Self.shiftedAnnotationPayload(
                    tracked.basePayload,
                    dxPt: dxPt,
                    dyPt: dyPt,
                    scaleX: scaleX,
                    scaleY: scaleY,
                    anchorBounds: tracked.anchor.initialBounds,
                    displayID: tracked.displayID
                )
                updatesToDeliver.append((
                    displayID: tracked.displayID,
                    payload: [
                        "type": "add_annotation",
                        "annotation": shifted,
                    ]
                ))
            }
        }

        for update in updatesToDeliver {
            guard let entry = entries[update.displayID],
                  let json = Self.serializeJSONObject(update.payload)
            else {
                continue
            }
            deliverEventJSON(json, to: entry)
        }

        for (displayID, ids) in idsToClearByDisplay where !ids.isEmpty {
            guard let entry = entries[displayID],
                  let json = Self.serializeJSONObject([
                      "type": "clear",
                      "ids": ids,
                  ])
            else {
                continue
            }
            deliverEventJSON(json, to: entry)
        }

        if !terminatedIDs.isEmpty {
            onAnnotationsCleared?(terminatedIDs)
        }

        syncWindowTrackingTimer()
    }

    private struct AnchorWindowSnapshot {
        let displayBounds: CGRect
        let frontAppPid: pid_t?
        let windows: [WindowAnchor]
    }

    private static func captureAnchorWindowSnapshot(displayID: CGDirectDisplayID) -> AnchorWindowSnapshot? {
        let rawDisplayBounds = CGDisplayBounds(displayID)
        let displayBounds = rawDisplayBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawDisplayBounds
        guard displayBounds.width > 0, displayBounds.height > 0 else { return nil }

        let selfPid = ProcessInfo.processInfo.processIdentifier
        let frontAppPid: pid_t? = {
            guard let pid = NSWorkspace.shared.frontmostApplication?.processIdentifier,
                  pid != selfPid
            else {
                return nil
            }
            return pid
        }()

        guard let infoList = CGWindowListCopyWindowInfo(
            [.optionOnScreenOnly, .excludeDesktopElements],
            kCGNullWindowID
        ) as? [[String: Any]] else {
            return nil
        }

        var windows: [WindowAnchor] = []
        windows.reserveCapacity(infoList.count)
        for info in infoList {
            guard let layer = (info[kCGWindowLayer as String] as? NSNumber)?.intValue,
                  layer == 0,
                  let ownerPid = (info[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value,
                  ownerPid != selfPid,
                  let windowNum = (info[kCGWindowNumber as String] as? NSNumber)?.uint32Value,
                  windowNum > 0,
                  let boundsDict = info[kCGWindowBounds as String] as? [String: Any],
                  let bounds = CGRect(dictionaryRepresentation: boundsDict as CFDictionary),
                  bounds.width >= 40,
                  bounds.height >= 40,
                  bounds.intersects(displayBounds)
            else {
                continue
            }
            let alpha = (info[kCGWindowAlpha as String] as? NSNumber)?.doubleValue ?? 1.0
            guard alpha > 0.01 else { continue }
            windows.append(
                WindowAnchor(
                    pid: ownerPid,
                    windowNumber: CGWindowID(windowNum),
                    initialBounds: bounds
                )
            )
        }

        return AnchorWindowSnapshot(
            displayBounds: displayBounds,
            frontAppPid: frontAppPid,
            windows: windows
        )
    }

    private static func captureFrontmostWindowAnchor(
        for annotation: [String: Any],
        displayID: CGDirectDisplayID,
        windowSnapshot: AnchorWindowSnapshot? = nil
    ) -> WindowAnchor? {
        guard let snapshot = windowSnapshot ?? captureAnchorWindowSnapshot(displayID: displayID) else {
            return nil
        }
        let displayBounds = snapshot.displayBounds

        let annotationPoint: CGPoint?
        if let x = finiteDouble(annotation["x"]), let y = finiteDouble(annotation["y"]) {
            annotationPoint = CGPoint(
                x: displayBounds.minX + (x / 1000.0) * displayBounds.width,
                y: displayBounds.minY + (y / 1000.0) * displayBounds.height
            )
        } else {
            annotationPoint = nil
        }

        var frontPidFallback: WindowAnchor?
        var pointFallback: WindowAnchor?

        for candidate in snapshot.windows {
            if let frontAppPid = snapshot.frontAppPid, candidate.pid == frontAppPid {
                if let pt = annotationPoint, candidate.initialBounds.contains(pt) {
                    return candidate
                }
                if frontPidFallback == nil {
                    frontPidFallback = candidate
                }
            } else if pointFallback == nil, let pt = annotationPoint, candidate.initialBounds.contains(pt) {
                pointFallback = candidate
            }
        }

        return frontPidFallback ?? pointFallback
    }

    private static func snapshotVisibleWindows() -> [CGWindowID: (pid: pid_t, bounds: CGRect)] {
        guard let infoList = CGWindowListCopyWindowInfo(
            [.optionOnScreenOnly, .excludeDesktopElements],
            kCGNullWindowID
        ) as? [[String: Any]] else {
            return [:]
        }

        var result: [CGWindowID: (pid: pid_t, bounds: CGRect)] = [:]
        result.reserveCapacity(infoList.count)

        for info in infoList {
            guard let ownerPid = (info[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value,
                  let windowNum = (info[kCGWindowNumber as String] as? NSNumber)?.uint32Value,
                  windowNum > 0,
                  let boundsDict = info[kCGWindowBounds as String] as? [String: Any],
                  let bounds = CGRect(dictionaryRepresentation: boundsDict as CFDictionary),
                  bounds.width >= 1,
                  bounds.height >= 1
            else {
                continue
            }
            let alpha = (info[kCGWindowAlpha as String] as? NSNumber)?.doubleValue ?? 1.0
            guard alpha > 0.01 else { continue }
            result[CGWindowID(windowNum)] = (pid: ownerPid, bounds: bounds)
        }
        return result
    }

    private static func shiftedAnnotationPayload(
        _ base: [String: Any],
        dxPt: CGFloat,
        dyPt: CGFloat,
        scaleX: CGFloat = 1.0,
        scaleY: CGFloat = 1.0,
        anchorBounds: CGRect? = nil,
        displayID: CGDirectDisplayID
    ) -> [String: Any] {
        let rawDisplayBounds = CGDisplayBounds(displayID)
        let displayBounds = rawDisplayBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawDisplayBounds
        guard displayBounds.width > 0, displayBounds.height > 0 else { return base }

        let dxNorm = (Double(dxPt) / Double(displayBounds.width)) * 1000.0
        let dyNorm = (Double(dyPt) / Double(displayBounds.height)) * 1000.0
        let sx = Double(scaleX)
        let sy = Double(scaleY)
        let originXNorm = anchorBounds.map { (Double($0.minX - displayBounds.minX) / Double(displayBounds.width)) * 1000.0 } ?? 0.0
        let originYNorm = anchorBounds.map { (Double($0.minY - displayBounds.minY) / Double(displayBounds.height)) * 1000.0 } ?? 0.0

        func mapX(_ normX: Double) -> Double {
            if anchorBounds != nil && abs(sx - 1.0) >= Double(windowScaleThreshold) {
                return roundedCoord(originXNorm + (normX - originXNorm) * sx + dxNorm)
            }
            return roundedCoord(normX + dxNorm)
        }

        func mapY(_ normY: Double) -> Double {
            if anchorBounds != nil && abs(sy - 1.0) >= Double(windowScaleThreshold) {
                return roundedCoord(originYNorm + (normY - originYNorm) * sy + dyNorm)
            }
            return roundedCoord(normY + dyNorm)
        }

        var shifted = base
        if let x = finiteDouble(shifted["x"]) {
            shifted["x"] = mapX(x)
        }
        if let y = finiteDouble(shifted["y"]) {
            shifted["y"] = mapY(y)
        }
        if let w = finiteDouble(shifted["w"]), w > 0, abs(sx - 1.0) >= Double(windowScaleThreshold) {
            shifted["w"] = roundedCoord(max(1.0, w * sx))
        }
        if let h = finiteDouble(shifted["h"]), h > 0, abs(sy - 1.0) >= Double(windowScaleThreshold) {
            shifted["h"] = roundedCoord(max(1.0, h * sy))
        }
        if let x2 = finiteDouble(shifted["x2"]) {
            shifted["x2"] = mapX(x2)
        }
        if let y2 = finiteDouble(shifted["y2"]) {
            shifted["y2"] = mapY(y2)
        }
        if let rawPoints = shifted["points"] as? [[Any]] {
            var shiftedPoints: [[Double]] = []
            shiftedPoints.reserveCapacity(rawPoints.count)
            for pair in rawPoints {
                if pair.count >= 2,
                   let px = finiteDouble(pair[0]),
                   let py = finiteDouble(pair[1])
                {
                    shiftedPoints.append([
                        mapX(px),
                        mapY(py),
                    ])
                }
            }
            shifted["points"] = shiftedPoints
        }
        return shifted
    }

    private static func annotationCoordsEqual(_ lhs: [String: Any], _ rhs: [String: Any]) -> Bool {
        guard finiteDouble(lhs["x"]) == finiteDouble(rhs["x"]),
              finiteDouble(lhs["y"]) == finiteDouble(rhs["y"]),
              finiteDouble(lhs["x2"]) == finiteDouble(rhs["x2"]),
              finiteDouble(lhs["y2"]) == finiteDouble(rhs["y2"])
        else {
            return false
        }
        let lhsPts = lhs["points"] as? [[Any]]
        let rhsPts = rhs["points"] as? [[Any]]
        switch (lhsPts, rhsPts) {
        case (nil, nil):
            return true
        case let (l?, r?):
            guard l.count == r.count else { return false }
            for idx in 0..<l.count {
                guard l[idx].count >= 2, r[idx].count >= 2,
                      finiteDouble(l[idx][0]) == finiteDouble(r[idx][0]),
                      finiteDouble(l[idx][1]) == finiteDouble(r[idx][1])
                else {
                    return false
                }
            }
            return true
        default:
            return false
        }
    }

    private static func annotationExpiryUptime(from annotation: [String: Any]) -> TimeInterval? {
        guard let ttl = finiteDouble(annotation["ttl_s"]), ttl > 0 else {
            return nil
        }
        let nowUptime = ProcessInfo.processInfo.systemUptime
        if let createdAt = finiteDouble(annotation["created_at"]), createdAt > 0 {
            let remaining = (createdAt + ttl) - Date().timeIntervalSince1970
            return nowUptime + max(0.0, remaining) + 0.5
        }
        return nowUptime + ttl + 0.5
    }

    private static func roundedCoord(_ value: Double) -> Double {
        (value * 100.0).rounded() / 100.0
    }

    private static func serializeJSONObject(_ object: Any) -> String? {
        guard JSONSerialization.isValidJSONObject(object),
              let data = try? JSONSerialization.data(withJSONObject: object, options: []),
              var str = String(data: data, encoding: .utf8)
        else {
            return nil
        }
        if str.contains("\u{2028}") {
            str = str.replacingOccurrences(of: "\u{2028}", with: "\\u2028")
        }
        if str.contains("\u{2029}") {
            str = str.replacingOccurrences(of: "\u{2029}", with: "\\u2029")
        }
        return str
    }

    // MARK: - Collision-Filtered SoM Number Badges ("show numbers")

    /// Checks whether incoming `show_numbers` badges already match the currently rendered
    /// SoM badges (same IDs/refs, labels, and coordinates) so we skip clearing and flashing.
    static func somBadgesMatchRendered(
        existing: [[String: Any]],
        incoming: [[String: Any]]
    ) -> Bool {
        guard existing.count == incoming.count else { return false }
        if existing.isEmpty { return true }

        var existingByID: [String: [String: Any]] = [:]
        existingByID.reserveCapacity(existing.count)
        for item in existing {
            guard let id = item["id"] as? String, !id.isEmpty else { return false }
            existingByID[id] = item
        }

        var exactMatch = true
        for ann in incoming {
            guard let id = ann["id"] as? String,
                  let prev = existingByID[id],
                  annotationCoordsEqual(prev, ann),
                  (prev["label"] as? String) == (ann["label"] as? String)
            else {
                exactMatch = false
                break
            }
        }
        if exactMatch {
            return true
        }

        // Server `overlay` snapshot emits `som-badge-<ref>` with integer coords clamped to 4..980,
        // immediately followed by `show_numbers` producing `som-<ref>` with float coords in 0..1000.
        var existingByRef: [String: [String: Any]] = [:]
        existingByRef.reserveCapacity(existing.count)
        for item in existing {
            guard let id = item["id"] as? String,
                  let ref = canonicalSoMBadgeRef(id: id)
            else {
                return false
            }
            existingByRef[ref] = item
        }
        guard existingByRef.count == existing.count else { return false }

        for ann in incoming {
            guard let id = ann["id"] as? String,
                  let ref = canonicalSoMBadgeRef(id: id),
                  let prev = existingByRef[ref],
                  (prev["label"] as? String) == (ann["label"] as? String),
                  let px = finiteDouble(prev["x"]),
                  let py = finiteDouble(prev["y"]),
                  let nx = finiteDouble(ann["x"]),
                  let ny = finiteDouble(ann["y"])
            else {
                return false
            }
            let clampedNX = min(max(nx, 4.0), 980.0)
            let clampedNY = min(max(ny, 4.0), 980.0)
            if abs(px - clampedNX) > 1.0 || abs(py - clampedNY) > 1.0 {
                return false
            }
        }
        return true
    }

    private static func canonicalSoMBadgeRef(id: String) -> String? {
        let lower = id.lowercased()
        let prefixes = ["som-badge-", "show_numbers-", "badge-", "som-", "som_", "num-", "num_"]
        for prefix in prefixes {
            if lower.hasPrefix(prefix) {
                let suffix = String(lower.dropFirst(prefix.count))
                return suffix.isEmpty ? nil : suffix
            }
        }
        return nil
    }

    static func isSoMBadgeAnnotationID(_ id: String) -> Bool {
        let lower = id.lowercased()
        return lower.hasPrefix("som-")
            || lower.hasPrefix("som_")
            || lower.hasPrefix("num-")
            || lower.hasPrefix("num_")
            || lower.hasPrefix("badge-")
            || lower.hasPrefix("show_numbers-")
    }

    private static func isSoMBadgeAnnotation(_ ann: [String: Any]) -> Bool {
        if let kind = (ann["kind"] as? String)?.lowercased(), kind == "badge" || kind == "som_badge" {
            return true
        }
        if let id = ann["id"] as? String, isSoMBadgeAnnotationID(id) {
            return true
        }
        return false
    }

    @discardableResult
    private static func normalizeSoMBadgeAnnotation(_ ann: inout [String: Any]) -> Bool {
        var changed = false
        if let kind = (ann["kind"] as? String)?.lowercased(), kind == "badge" || kind == "som_badge" {
            // Render cleanly via ComputerUseOverlay's existing high-contrast note pill chrome.
            ann["kind"] = "note"
            changed = true
        }
        if finiteDouble(ann["ttl_s"]) == nil {
            ann["ttl_s"] = somBadgeDefaultTTLSeconds
            changed = true
        }
        if (ann["bg_color"] as? String)?.isEmpty ?? true {
            ann["bg_color"] = "rgba(37, 99, 235, 0.94)"
            changed = true
        }
        return changed
    }

    private static func somBadgeCollidesWithTracked(
        _ candidate: [String: Any],
        displayID: CGDirectDisplayID,
        excludingID: String,
        tracked: [String: TrackedAnnotation]
    ) -> Bool {
        let rawDisplayBounds = CGDisplayBounds(displayID)
        let displayBounds = rawDisplayBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawDisplayBounds
        guard displayBounds.width > 0, displayBounds.height > 0,
              let cxNorm = finiteDouble(candidate["x"]),
              let cyNorm = finiteDouble(candidate["y"])
        else {
            return false
        }
        let cx = (cxNorm / 1000.0) * Double(displayBounds.width)
        let cy = (cyNorm / 1000.0) * Double(displayBounds.height)

        for (id, existing) in tracked where id != excludingID && existing.displayID == displayID {
            guard isSoMBadgeAnnotationID(id),
                  let exNorm = finiteDouble(existing.basePayload["x"]),
                  let eyNorm = finiteDouble(existing.basePayload["y"])
            else {
                continue
            }
            let ex = (exNorm / 1000.0) * Double(displayBounds.width) + Double(existing.appliedDxPt)
            let ey = (eyNorm / 1000.0) * Double(displayBounds.height) + Double(existing.appliedDyPt)
            if abs(cx - ex) < Double(somBadgeMinSpacingXPt)
                && abs(cy - ey) < Double(somBadgeMinSpacingYPt)
            {
                return true
            }
        }
        return false
    }

    /// Collision-filters SoM badge annotations inside a snapshot using `36×32 px` min spacing
    /// (preserving order so menus/dialogs and lower `#N` indices always win) and normalizes
    /// any `"badge"` kind into ComputerUseOverlay's `"note"` pill with a `20 s` default TTL.
    static func filterSoMBadgeCollisions(
        in annotations: [[String: Any]],
        displayID: CGDirectDisplayID
    ) -> ([[String: Any]], Bool) {
        let rawDisplayBounds = CGDisplayBounds(displayID)
        let displayBounds = rawDisplayBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawDisplayBounds
        guard displayBounds.width > 0, displayBounds.height > 0 else {
            return (annotations, false)
        }

        var acceptedBadgePoints: [(x: Double, y: Double)] = []
        var output: [[String: Any]] = []
        output.reserveCapacity(annotations.count)
        var changed = false

        for rawAnn in annotations {
            guard isSoMBadgeAnnotation(rawAnn) else {
                output.append(rawAnn)
                continue
            }
            var ann = rawAnn
            if normalizeSoMBadgeAnnotation(&ann) {
                changed = true
            }
            if let xNorm = finiteDouble(ann["x"]), let yNorm = finiteDouble(ann["y"]) {
                let px = (xNorm / 1000.0) * Double(displayBounds.width)
                let py = (yNorm / 1000.0) * Double(displayBounds.height)
                let collides = acceptedBadgePoints.contains { existing in
                    abs(px - existing.x) < Double(somBadgeMinSpacingXPt)
                        && abs(py - existing.y) < Double(somBadgeMinSpacingYPt)
                }
                if collides {
                    changed = true
                    continue
                }
                acceptedBadgePoints.append((px, py))
            }
            output.append(ann)
        }

        return (output, changed)
    }

    /// Builds collision-filtered numbered badge annotations (`36×32 px` min spacing, `20 s` TTL)
    /// positioned at each `#N` control's top-left corner on the `0..1000` grid.
    static func buildCollisionFilteredSoMBadges(
        from items: [[String: Any]],
        coordsAreCenter: Bool,
        ttlSeconds: TimeInterval = somBadgeDefaultTTLSeconds,
        displayID: CGDirectDisplayID
    ) -> [[String: Any]] {
        let rawDisplayBounds = CGDisplayBounds(displayID)
        let displayBounds = rawDisplayBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawDisplayBounds
        guard displayBounds.width > 0, displayBounds.height > 0 else { return [] }

        let nowSec = Date().timeIntervalSince1970
        var acceptedPoints: [(x: Double, y: Double)] = []
        var badges: [[String: Any]] = []
        badges.reserveCapacity(min(items.count, AXControlScanner.maxSnapshotControls))

        for (index, item) in items.prefix(AXControlScanner.maxSnapshotControls).enumerated() {
            guard let rawX = finiteDouble(item["x"]),
                  let rawY = finiteDouble(item["y"])
            else {
                continue
            }
            let w = finiteDouble(item["w"]) ?? 0
            let h = finiteDouble(item["h"]) ?? 0

            // Place each numbered badge at the control's top-left corner.
            let topLeftXNorm: Double
            let topLeftYNorm: Double
            if coordsAreCenter && w > 0 && h > 0 {
                topLeftXNorm = min(max(rawX - (w / 2.0), 0.0), 1000.0)
                topLeftYNorm = min(max(rawY - (h / 2.0), 0.0), 1000.0)
            } else {
                topLeftXNorm = min(max(rawX, 0.0), 1000.0)
                topLeftYNorm = min(max(rawY, 0.0), 1000.0)
            }

            let px = (topLeftXNorm / 1000.0) * Double(displayBounds.width)
            let py = (topLeftYNorm / 1000.0) * Double(displayBounds.height)
            let collides = acceptedPoints.contains { existing in
                abs(px - existing.x) < Double(somBadgeMinSpacingXPt)
                    && abs(py - existing.y) < Double(somBadgeMinSpacingYPt)
            }
            if collides {
                continue
            }
            acceptedPoints.append((px, py))

            let refNumber: Int
            if let explicitNum = (item["ref"] as? NSNumber)?.intValue, explicitNum > 0 {
                refNumber = explicitNum
            } else if let explicitIdNum = (item["id"] as? NSNumber)?.intValue, explicitIdNum > 0 {
                refNumber = explicitIdNum
            } else {
                refNumber = index + 1
            }

            let badgeID: String
            if let existingID = item["id"] as? String, !existingID.isEmpty {
                badgeID = isSoMBadgeAnnotationID(existingID) ? existingID : "som-\(existingID)"
            } else {
                badgeID = "som-\(refNumber)"
            }

            let badgeLabel: String
            if let explicitBadge = item["badge"] as? String, !explicitBadge.isEmpty {
                badgeLabel = explicitBadge
            } else if let rawLabel = item["label"] as? String, rawLabel.hasPrefix("#") {
                badgeLabel = rawLabel
            } else {
                badgeLabel = "#\(refNumber)"
            }

            badges.append([
                "id": badgeID,
                "kind": "note",
                "x": roundedCoord(topLeftXNorm),
                "y": roundedCoord(topLeftYNorm),
                "label": badgeLabel,
                "color": "#ffffff",
                "bg_color": "rgba(37, 99, 235, 0.94)",
                "ttl_s": ttlSeconds,
                "created_at": nowSec,
            ])
        }

        return badges
    }

    // MARK: - Click-Through Safety

    private func isCursorInsideOwnInteractiveWindow(_ appKitPoint: CGPoint) -> Bool {
        for window in NSApp.windows {
            guard window.isVisible,
                  !(window is OverlayWindow),
                  !window.ignoresMouseEvents,
                  window.alphaValue > 0.01
            else {
                continue
            }
            if window.frame.contains(appKitPoint) {
                return true
            }
        }
        return false
    }

    private func emitHoverIdsIfChanged(_ ids: [String], to entry: OverlayEntry) {
        guard ids != entry.lastHoveredIds else { return }
        entry.lastHoveredIds = ids
        guard entry.isReady,
              let json = Self.serializeJSONObject([
                  "type": "hover_ids",
                  "ids": ids,
              ])
        else {
            return
        }
        deliverEventJSON(json, to: entry)
    }

    private func evaluateClickThrough() {
        guard hasInteractiveRects else {
            forceAllClickThrough()
            for entry in entries.values where !entry.lastHoveredIds.isEmpty {
                emitHoverIdsIfChanged([], to: entry)
            }
            return
        }
        let now = ProcessInfo.processInfo.systemUptime
        let cursorAppKit = NSEvent.mouseLocation
        guard isVisible,
              !isSyntheticBurstActive,
              !isCursorInsideOwnInteractiveWindow(cursorAppKit)
        else {
            forceAllClickThrough()
            for entry in entries.values where !entry.lastHoveredIds.isEmpty {
                emitHoverIdsIfChanged([], to: entry)
            }
            return
        }

        for entry in entries.values {
            let heartbeatFresh = (now - entry.lastHeartbeat) < Self.heartbeatFreshnessSeconds
            let shouldAcceptMouse: Bool
            var hoveredIds: [String] = []
            if heartbeatFresh, entry.window.frame.contains(cursorAppKit) {
                let localPoint = CGPoint(
                    x: cursorAppKit.x - entry.window.frame.minX,
                    y: entry.window.frame.maxY - cursorAppKit.y
                )
                if !entry.hitRects.isEmpty {
                    shouldAcceptMouse = entry.hitRects.contains(where: { $0.contains(localPoint) })
                } else {
                    shouldAcceptMouse = false
                }
                if !entry.hoverRects.isEmpty {
                    var seen = Set<String>()
                    for item in entry.hoverRects {
                        if item.rect.insetBy(dx: -12, dy: -12).contains(localPoint),
                           seen.insert(item.id).inserted
                        {
                            hoveredIds.append(item.id)
                        }
                    }
                }
            } else {
                shouldAcceptMouse = false
            }

            let desiredIgnore = !shouldAcceptMouse
            if entry.window.ignoresMouseEvents != desiredIgnore {
                entry.window.ignoresMouseEvents = desiredIgnore
            }
            emitHoverIdsIfChanged(hoveredIds, to: entry)
        }
    }

    // MARK: - WKScriptMessageHandler

    func userContentController(
        _ userContentController: WKUserContentController,
        didReceive message: WKScriptMessage
    ) {
        guard message.name == Self.messageHandlerName,
              let webView = message.webView,
              let entry = entries.values.first(where: { $0.webView === webView }),
              let body = message.body as? [String: Any]
        else {
            return
        }

        let allowedKeys: Set<String> = ["hitRects", "hoverRects", "ready", "heartbeat", "dismissOverlay"]
        let bodyKeys = Set(body.keys)
        guard !bodyKeys.isEmpty, bodyKeys.isSubset(of: allowedKeys) else {
            return
        }

        if let dismissRaw = body["dismissOverlay"] {
            let ids = Self.extractOverlayIds(dismissRaw)
            if !ids.isEmpty {
                for id in ids {
                    trackedAnnotations.removeValue(forKey: id)
                }
                syncWindowTrackingTimer()
                onDismissOverlay?(ids)
            }
        }

        if let readyValue = body["ready"] as? Bool, readyValue {
            entry.isReady = true
            entry.reloadAttempts = 0
            entry.reloadWorkItem?.cancel()
            entry.reloadWorkItem = nil
            entry.lastHeartbeat = ProcessInfo.processInfo.systemUptime
            let queued = entry.pendingScripts
            entry.pendingScripts.removeAll()
            if !queued.isEmpty {
                entry.webView.callAsyncJavaScript(
                    "if (window.__adkcuOnOverlayEvent) { for (const raw of items) { try { window.__adkcuOnOverlayEvent(JSON.parse(raw)); } catch (e) {} } }",
                    arguments: ["items": queued],
                    in: nil,
                    in: .page,
                    completionHandler: nil
                )
            }
        }

        if let heartbeat = body["heartbeat"] {
            if let num = Self.finiteDouble(heartbeat), num >= 0 {
                entry.lastHeartbeat = ProcessInfo.processInfo.systemUptime
                scheduleHeartbeatExpiryCheck()
                if hasInteractiveRects {
                    evaluateClickThrough()
                }
            } else if let flag = heartbeat as? Bool, flag {
                entry.lastHeartbeat = ProcessInfo.processInfo.systemUptime
                scheduleHeartbeatExpiryCheck()
                if hasInteractiveRects {
                    evaluateClickThrough()
                }
            }
        }

        if let rawRects = body["hitRects"] {
            guard entry.displayID == targetDisplayID else {
                if !entry.hitRects.isEmpty {
                    entry.hitRects = []
                    entry.window.ignoresMouseEvents = true
                    syncInteractiveState()
                    onHitRectsChanged?()
                }
                return
            }
            guard let array = rawRects as? [[String: Any]] else {
                if !entry.hitRects.isEmpty {
                    entry.hitRects = []
                    syncInteractiveState()
                    evaluateClickThrough()
                    onHitRectsChanged?()
                }
                return
            }
            let maxW = Double(entry.window.frame.width)
            let maxH = Double(entry.window.frame.height)
            var validated: [CGRect] = []
            validated.reserveCapacity(min(array.count, Self.maxHitRectCount))

            for item in array.prefix(Self.maxHitRectCount) {
                guard let x = Self.finiteDouble(item["x"]),
                      let y = Self.finiteDouble(item["y"]),
                      let width = Self.finiteDouble(item["width"]),
                      let height = Self.finiteDouble(item["height"]),
                      width >= 0, height >= 0,
                      width <= maxW, height <= maxH,
                      x >= -maxW, y >= -maxH,
                      x <= maxW * 2, y <= maxH * 2
                else {
                    continue
                }
                if width > 0 && height > 0 {
                    validated.append(CGRect(x: x, y: y, width: width, height: height))
                }
            }
            if validated != entry.hitRects {
                entry.hitRects = validated
                syncInteractiveState()
                evaluateClickThrough()
                onHitRectsChanged?()
            }
        }

        if let rawHoverRects = body["hoverRects"] {
            guard entry.displayID == targetDisplayID else {
                if !entry.hoverRects.isEmpty {
                    entry.hoverRects = []
                    emitHoverIdsIfChanged([], to: entry)
                    syncInteractiveState()
                }
                return
            }
            guard let array = rawHoverRects as? [[String: Any]] else {
                if !entry.hoverRects.isEmpty {
                    entry.hoverRects = []
                    emitHoverIdsIfChanged([], to: entry)
                    syncInteractiveState()
                }
                return
            }
            let maxW = Double(entry.window.frame.width)
            let maxH = Double(entry.window.frame.height)
            var validatedHover: [HoverRectItem] = []
            validatedHover.reserveCapacity(min(array.count, Self.maxHitRectCount))

            for item in array.prefix(Self.maxHitRectCount) {
                guard let rawId = item["id"] as? String else { continue }
                let id = rawId.trimmingCharacters(in: .whitespacesAndNewlines)
                guard !id.isEmpty,
                      let x = Self.finiteDouble(item["x"]),
                      let y = Self.finiteDouble(item["y"]),
                      let width = Self.finiteDouble(item["width"]),
                      let height = Self.finiteDouble(item["height"]),
                      width > 0, height > 0,
                      width <= maxW, height <= maxH,
                      x >= -maxW, y >= -maxH,
                      x <= maxW * 2, y <= maxH * 2
                else {
                    continue
                }
                validatedHover.append(HoverRectItem(id: id, rect: CGRect(x: x, y: y, width: width, height: height)))
            }
            if validatedHover != entry.hoverRects {
                entry.hoverRects = validatedHover
                syncInteractiveState()
                evaluateClickThrough()
            }
        }
    }

    private static func extractOverlayIds(_ raw: Any?) -> [String] {
        let candidates: [String]
        if let list = raw as? [String] {
            candidates = list
        } else if let dict = raw as? [String: Any], let list = dict["ids"] as? [String] {
            candidates = list
        } else if let single = raw as? String {
            candidates = [single]
        } else {
            return []
        }
        var cleaned: [String] = []
        var seen = Set<String>()
        for item in candidates.prefix(64) {
            let trimmed = item.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty && seen.insert(trimmed).inserted {
                cleaned.append(trimmed)
            }
        }
        return cleaned
    }

    private static func finiteDouble(_ value: Any?) -> Double? {
        guard let number = value as? NSNumber else { return nil }
        // Reject booleans bridged as NSNumber.
        if CFGetTypeID(number) == CFBooleanGetTypeID() {
            return nil
        }
        let d = number.doubleValue
        return d.isFinite ? d : nil
    }
}
