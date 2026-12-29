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
import QuartzCore
import WebKit

final class HudWebView: WKWebView {
    /// Deliver the very first click directly to HUD buttons even when another
    /// app is frontmost (critical for `.nonactivatingPanel`).
    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
}

final class KeyablePanel: NSPanel {
    var allowsKeyFocus: Bool = false
    var isComposerFocusedProvider: (() -> Bool)?
    var onSessionShortcut: (() -> Void)?
    var onToggleWindowMode: (() -> Void)?

    override var canBecomeKey: Bool { allowsKeyFocus }
    override var canBecomeMain: Bool { false }

    override func performKeyEquivalent(with event: NSEvent) -> Bool {
        if event.type == .keyDown {
            let flags = event.modifierFlags.intersection(.deviceIndependentFlagsMask)
            let key = event.charactersIgnoringModifiers?.lowercased()
            if flags == [.command, .shift], key == "w" {
                onToggleWindowMode?()
                return true
            }
            if flags == [.command], key == "d", isComposerFocusedProvider?() != true {
                onSessionShortcut?()
                return true
            }
            let action: Selector?
            if flags == [.command] {
                switch key {
                case "c": action = #selector(NSText.copy(_:))
                case "v": action = #selector(NSText.paste(_:))
                case "x": action = #selector(NSText.cut(_:))
                case "a": action = #selector(NSText.selectAll(_:))
                case "z": action = Selector(("undo:"))
                default: action = nil
                }
            } else if flags == [.command, .shift], key == "z" {
                action = Selector(("redo:"))
            } else {
                action = nil
            }
            if let action {
                let target: Any? = firstResponder
                if NSApp.sendAction(action, to: target, from: self)
                    || (target != nil && NSApp.sendAction(action, to: nil, from: self))
                {
                    return true
                }
            }
        }
        return super.performKeyEquivalent(with: event)
    }
}

enum HudDisplayMode: String, Codable, Sendable, Equatable {
    case pill
    case window

    var toggled: HudDisplayMode {
        self == .pill ? .window : .pill
    }
}

enum HudDisplayModeStore {
    static let defaultsKey = "com.google.adk.computer-use.hudDisplayMode"

    static func load(defaults: UserDefaults = .standard) -> HudDisplayMode {
        guard let raw = defaults.string(forKey: defaultsKey),
              let mode = HudDisplayMode(rawValue: raw)
        else {
            return .pill
        }
        return mode
    }

    static func save(_ mode: HudDisplayMode, defaults: UserDefaults = .standard) {
        defaults.set(mode.rawValue, forKey: defaultsKey)
    }
}

enum HudSnapAnchor: String, Sendable, CaseIterable {
    case bottomLeft
    case bottomCenter
    case bottomRight
    case topLeft
    case topCenter
    case topRight

    var isBottom: Bool {
        switch self {
        case .bottomLeft, .bottomCenter, .bottomRight:
            return true
        default:
            return false
        }
    }

    var horizontalAlign: String {
        switch self {
        case .bottomLeft, .topLeft:
            return "left"
        case .bottomRight, .topRight:
            return "right"
        case .bottomCenter, .topCenter:
            return "center"
        }
    }

    func horizontalAnchorX(for frame: NSRect) -> CGFloat {
        switch self {
        case .bottomLeft, .topLeft:
            return frame.minX
        case .bottomRight, .topRight:
            return frame.maxX
        case .bottomCenter, .topCenter:
            return frame.midX
        }
    }
}

enum KeepFocusMode: String, Codable, Sendable {
    case automatic
    case always
    case never
}

@MainActor
final class HudPanel: NSObject, WKScriptMessageHandler, NSWindowDelegate {
    nonisolated static let messageHandlerName = "adkcuHud"
    /// Strictly above `OverlayManager.overlayWindowLevel` (`.floating`, layer 3) and normal
    /// app windows (layer 0), while strictly below macOS TCC `UserNotificationCenter` consent
    /// prompts (`.modalPanel`, layer 8) so system Allow/Don't Allow buttons remain clickable.
    nonisolated static let hudWindowLevel = NSWindow.Level(
        rawValue: OverlayManager.overlayWindowLevel.rawValue + 1
    )
    nonisolated static let physicalClickWindowSeconds: TimeInterval = 1.5
    nonisolated static let edgeMargin: CGFloat = 16
    nonisolated static let freePillEdgeInset: CGFloat = edgeMargin
    nonisolated static let topRightPillInset: CGFloat = 28
    nonisolated static let defaultSize = CGSize(width: 240, height: 56)
    nonisolated static let defaultWindowSize = CGSize(width: 392, height: 500)
    nonisolated static let minWindowSize = CGSize(width: 240, height: 64)
    nonisolated static let maxWindowSize = CGSize(width: 10000, height: 10000)
    nonisolated static let windowCollapseThresholdHeight: CGFloat = 120

    nonisolated static func shouldCollapseWindowToPill(height: CGFloat) -> Bool {
        height <= windowCollapseThresholdHeight
    }

    var onReady: (@MainActor () -> Void)?
    var onComposerFocusChanged: (@MainActor (Bool) -> Void)?
    var onComposerText: (@MainActor (String) -> Void)?
    var onConfirmRespond: (@MainActor (_ confirmId: String, _ approved: Bool, _ physical: Bool) -> Void)?
    var onReviewCancel: (@MainActor (_ actionId: String) -> Void)?
    var onReviewSkip: (@MainActor (_ actionId: String, _ physical: Bool) -> Void)?
    var onActionRequested: (@MainActor (String) -> Void)?
    var onDismissOverlay: (@MainActor ([String]) -> Void)?
    var onVisibilityChanged: (@MainActor (Bool) -> Void)?
    var onFrameChanged: (@MainActor () -> Void)?
    var onSafetyGateChanged: (@MainActor (Bool) -> Void)?
    var onSessionShortcut: (@MainActor () -> Void)?
    var onToggleWindowMode: (@MainActor () -> Void)?
    var onDisplayModeChanged: (@MainActor (HudDisplayMode) -> Void)?

    var keepFocusMode: KeepFocusMode = .automatic {
        didSet {
            guard keepFocusMode != oldValue else { return }
            applyKeepFocusPolicy()
        }
    }

    private(set) var isComposerFocused: Bool = false
    private(set) var isVisible: Bool = false
    private(set) var displayMode: HudDisplayMode = .pill
    private var savedWindowFrame: NSRect?

    /// True whenever a `review_pause` or `confirm_required` safety gate is active.
    var isSafetyGateActive: Bool {
        activeSafetyGate || activeConfirmId != nil
    }

    private let serverURL: URL
    private let webPolicy: LockedWebViewDelegate
    private let panel: KeyablePanel
    private let webView: HudWebView

    nonisolated static let defaultAnchor: HudSnapAnchor = .topRight

    private var snapAnchor: HudSnapAnchor = HudPanel.defaultAnchor
    private var isReady: Bool = false
    private var pendingScripts: [String] = []
    private var lastSentAudioLevel: Double = 0
    private var activeSafetyGate: Bool = false {
        didSet { notifySafetyGateIfChanged() }
    }
    private var isTemporarilyParked: Bool = false
    private var isSyntheticClickThrough: Bool = false
    private var interactiveHitRects: [CGRect] = []
    private var globalMouseMonitor: Any?
    private var localMouseMonitor: Any?
    private var lastNotifiedSafetyGateActive: Bool = false
    private var previousActiveApp: NSRunningApplication?
    private var deferredReleaseWorkItem: DispatchWorkItem?

    // Confirmation state authenticated by untagged physical input.
    private var activeConfirmId: String? {
        didSet { notifySafetyGateIfChanged() }
    }
    private var confirmRect: CGRect?
    private var lastPhysicalConfirmDown: (confirmId: String, timestamp: TimeInterval)?
    private var lastPhysicalHudDown: (confirmId: String, timestamp: TimeInterval)?
    private var respondedConfirmIds: Set<String> = []

    // Drag tracking for web-initiated drags, pill-edge stretch, and native drag snap debounce.
    private var dragStartOrigin: CGPoint?
    private var dragStartMouse: CGPoint?
    private var stretchStartMouse: CGPoint?
    private var stretchStartFrame: NSRect?
    private var stretchDirection: String = "down"
    private var stretchActivatedWindow: Bool = false
    private var pendingResizeSize: CGSize?
    private var nativeSnapWorkItem: DispatchWorkItem?
    private var isProgrammaticSnap: Bool = false

    // Anchor-preserving bar bounds: records the user's chosen `(anchorX, edgeY)`
    // (minX for left anchors, midX for center, maxX for right) so expanding or
    // collapsing cards underneath never shifts the pill horizontally.
    private var savedAnchorX: CGFloat?
    private var savedAnchorEdgeY: CGFloat?
    private var lastPlacedFrame: NSRect?
    private var webReloadAttempts: Int = 0
    private var webReloadWorkItem: DispatchWorkItem?
    private static let maxWebReloadAttempts: Int = 5
    private(set) var isStartingMic: Bool = false
    private var briefNoticeClearWorkItem: DispatchWorkItem?
    private var nextBriefNoticeToken: UInt64 = 0
    private var isDispatchingBriefNotice: Bool = false

    private static func screenContainingMouse() -> NSScreen? {
        let mouse = NSEvent.mouseLocation
        return NSScreen.screens.first(where: { $0.frame.contains(mouse) })
            ?? NSScreen.main
            ?? NSScreen.screens.first
    }

    init(serverURL: URL) {
        self.serverURL = serverURL
        self.webPolicy = LockedWebViewDelegate(serverURL: serverURL, allowedPath: "/computer-use.html")

        let initialFrame = Self.frameForAnchor(
            Self.defaultAnchor,
            size: Self.defaultSize,
            on: Self.screenContainingMouse()
        )
        self.savedAnchorX = Self.defaultAnchor.horizontalAnchorX(for: initialFrame)
        self.savedAnchorEdgeY = Self.defaultAnchor.isBottom ? initialFrame.minY : initialFrame.maxY
        self.lastPlacedFrame = initialFrame

        let panel = KeyablePanel(
            contentRect: initialFrame,
            styleMask: [.borderless, .nonactivatingPanel],
            backing: .buffered,
            defer: false
        )
        // Render strictly above OverlayManager's OverlayWindow while staying below
        // macOS TCC modalPanel prompts (layer 8).
        panel.level = Self.hudWindowLevel
        panel.isOpaque = false
        panel.backgroundColor = .clear
        panel.hasShadow = false
        panel.hidesOnDeactivate = false
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary]
        // Protect confirmation prompts and HUD chrome from external screen-capture tools.
        panel.sharingType = .none
        // Click-through by default: only intercept mouse events when the user's physical
        // cursor hovers over an interactive HUD button/card (never over floating caption
        // text or transparent panel padding, and NEVER during synthetic actions).
        panel.ignoresMouseEvents = true
        // Dragging is handled explicitly via the HUD pill `drag` bridge so
        // mouseDown inside the WKWebView composer/buttons is never swallowed.
        panel.isMovableByWindowBackground = false
        self.panel = panel

        let config = WKWebViewConfiguration()
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        config.defaultWebpagePreferences.allowsContentJavaScript = true

        let webView = HudWebView(frame: NSRect(origin: .zero, size: initialFrame.size), configuration: config)
        webView.autoresizingMask = [.width, .height]
        webView.setValue(false, forKey: "drawsBackground")
        webView.wantsLayer = true
        webView.layer?.backgroundColor = NSColor.clear.cgColor
        self.webView = webView

        super.init()

        config.userContentController.add(
            WeakScriptMessageHandler(target: self),
            name: Self.messageHandlerName
        )
        webView.navigationDelegate = webPolicy
        webView.uiDelegate = webPolicy
        webPolicy.onWebContentTerminated = { [weak self] _ in
            self?.handleWebContentRecovery()
        }
        webPolicy.onProvisionalNavigationFailed = { [weak self] _, error in
            let nsErr = error as NSError
            if nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled {
                return
            }
            self?.handleWebContentRecovery()
        }
        panel.delegate = self
        panel.contentView = webView
        panel.isComposerFocusedProvider = { [weak self] in
            self?.isComposerFocused ?? false
        }
        panel.onSessionShortcut = { [weak self] in
            self?.onSessionShortcut?()
        }
        panel.onToggleWindowMode = { [weak self] in
            self?.onToggleWindowMode?()
        }

        loadHud()
        installHitTestMonitors()
    }

    private func installHitTestMonitors() {
        let update: () -> Void = { [weak self] in
            Task { @MainActor [weak self] in
                self?.refreshClickThroughState()
            }
        }
        globalMouseMonitor = NSEvent.addGlobalMonitorForEvents(matching: [.mouseMoved, .leftMouseDragged]) { _ in
            update()
        }
        localMouseMonitor = NSEvent.addLocalMonitorForEvents(matching: [.mouseMoved, .leftMouseDragged]) { event in
            update()
            return event
        }
    }

    /// Pure click-through decision used by `refreshClickThroughState` and unit tests.
    nonisolated static func shouldIgnoreMouseEvents(
        isVisible: Bool,
        isTemporarilyParked: Bool,
        isSyntheticClickThrough: Bool,
        isSafetyGateActive: Bool,
        isComposerFocused: Bool,
        isDragging: Bool,
        panelFrame: NSRect,
        mouseLocation: CGPoint,
        interactiveHitRects: [CGRect]
    ) -> Bool {
        if isSyntheticClickThrough && !isSafetyGateActive && !isComposerFocused {
            return true
        }
        guard isVisible, !isTemporarilyParked else {
            return true
        }
        if isSafetyGateActive || isComposerFocused || isDragging {
            return false
        }
        guard !interactiveHitRects.isEmpty else {
            return true
        }
        guard panelFrame.contains(mouseLocation) else {
            return true
        }
        let localPt = CGPoint(
            x: mouseLocation.x - panelFrame.minX,
            y: panelFrame.maxY - mouseLocation.y
        )
        let insideInteractive = interactiveHitRects.contains { $0.insetBy(dx: -4, dy: -4).contains(localPt) }
        return !insideInteractive
    }

    /// Recomputes `panel.ignoresMouseEvents` so transparent HUD areas and click-through
    /// floating captions NEVER swallow user or synthetic clicks. In Window Mode, the full
    /// resizable window stays interactive except during synthetic click-through or parking.
    func refreshClickThroughState() {
        let shouldIgnore: Bool
        if displayMode == .window {
            if isSyntheticClickThrough && !isSafetyGateActive && !isComposerFocused {
                shouldIgnore = true
            } else {
                shouldIgnore = !isVisible || isTemporarilyParked
            }
        } else {
            shouldIgnore = Self.shouldIgnoreMouseEvents(
                isVisible: isVisible,
                isTemporarilyParked: isTemporarilyParked,
                isSyntheticClickThrough: isSyntheticClickThrough,
                isSafetyGateActive: isSafetyGateActive,
                isComposerFocused: isComposerFocused,
                isDragging: dragStartOrigin != nil,
                panelFrame: panel.frame,
                mouseLocation: NSEvent.mouseLocation,
                interactiveHitRects: interactiveHitRects
            )
        }
        if panel.ignoresMouseEvents != shouldIgnore {
            panel.ignoresMouseEvents = shouldIgnore
        }
    }

    /// Switches the unified HUD seamlessly between Floating Pill mode and Top-Right
    /// resizable Window Mode without losing any transcript, ambient badge, or live state.
    func setDisplayMode(_ mode: HudDisplayMode, dockTopRight: Bool = false) {
        let changed = displayMode != mode
        if displayMode == .window && mode == .pill {
            savedWindowFrame = panel.frame
        }
        displayMode = mode

        let screen = panel.screen ?? NSScreen.main ?? NSScreen.screens.first
        let visible = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)

        isProgrammaticSnap = true
        switch mode {
        case .window:
            panel.styleMask = [.nonactivatingPanel, .titled, .resizable, .fullSizeContentView]
            panel.titleVisibility = .hidden
            panel.titlebarAppearsTransparent = true
            panel.standardWindowButton(.closeButton)?.isHidden = true
            panel.standardWindowButton(.miniaturizeButton)?.isHidden = true
            panel.standardWindowButton(.zoomButton)?.isHidden = true
            panel.isMovableByWindowBackground = false
            panel.hasShadow = true
            panel.minSize = Self.minWindowSize
            panel.maxSize = Self.maxWindowSize

            let targetFrame: NSRect
            if !dockTopRight, let saved = savedWindowFrame {
                targetFrame = Self.clampedWindowFrame(saved, in: visible)
            } else {
                let desiredSize = savedWindowFrame?.size ?? Self.defaultWindowSize
                targetFrame = Self.topRightWindowFrame(size: desiredSize, in: visible)
            }
            panel.setFrame(targetFrame, display: true, animate: false)
            savedWindowFrame = targetFrame

        case .pill:
            panel.styleMask = [.borderless, .nonactivatingPanel]
            panel.hasShadow = false
            panel.minSize = NSSize(width: 84, height: 44)
            panel.maxSize = NSSize(width: 720, height: 600)
            if changed {
                let pillFrame: NSRect
                if let anchorX = savedAnchorX, let edgeY = savedAnchorEdgeY {
                    pillFrame = Self.clampedPillFrame(
                        requestedSize: Self.defaultSize,
                        anchor: snapAnchor,
                        anchorX: anchorX,
                        anchorEdgeY: edgeY,
                        visibleFrame: visible
                    )
                } else {
                    pillFrame = Self.frameForAnchor(snapAnchor, size: Self.defaultSize, visibleFrame: visible)
                }
                recordAnchor(from: pillFrame)
                panel.setFrame(pillFrame, display: true, animate: false)
            }
        }
        isProgrammaticSnap = false

        dispatchEvent(["type": "hud_display_mode", "mode": mode.rawValue])
        if changed && mode == .pill {
            dispatchAnchorEvent()
        }
        refreshClickThroughState()
        onFrameChanged?()
    }

    /// Forces the entire unfocused, non-safety-gate HUD panel into click-through mode
    /// (`ignoresMouseEvents = true`) for the full duration of any synthetic pointer action,
    /// guaranteeing the computer can ALWAYS click anywhere on screen without the HUD blocking it.
    func withSyntheticClickThrough<T: Sendable>(
        action: @Sendable () async throws -> T
    ) async throws -> T {
        if isSafetyGateActive || isComposerFocused {
            return try await action()
        }
        isSyntheticClickThrough = true
        panel.ignoresMouseEvents = true
        defer {
            isSyntheticClickThrough = false
            refreshClickThroughState()
        }
        return try await action()
    }

    func loadHud() {
        guard let url = hudURL() else { return }
        webReloadWorkItem?.cancel()
        webReloadWorkItem = nil
        isReady = false
        lastSentAudioLevel = 0
        webView.load(URLRequest(url: url))
    }

    private func handleWebContentRecovery() {
        isReady = false
        lastSentAudioLevel = 0
        activeSafetyGate = false
        activeConfirmId = nil
        confirmRect = nil
        lastPhysicalConfirmDown = nil
        lastPhysicalHudDown = nil
        isComposerFocused = false
        onComposerFocusChanged?(false)
        panel.allowsKeyFocus = false
        previousActiveApp = nil
        dragStartOrigin = nil
        dragStartMouse = nil
        stretchStartMouse = nil
        stretchStartFrame = nil
        stretchActivatedWindow = false
        interactiveHitRects.removeAll()
        refreshClickThroughState()

        guard webReloadAttempts < Self.maxWebReloadAttempts else { return }
        webReloadAttempts += 1
        let delay = min(0.5 * pow(2.0, Double(webReloadAttempts - 1)), 8.0)
        webReloadWorkItem?.cancel()
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.webReloadWorkItem = nil
                self.loadHud()
            }
        }
        webReloadWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + delay, execute: work)
    }

    func show() {
        let wasVisible = isVisible
        if let mouseScreen = Self.screenContainingMouse() {
            let visible = mouseScreen.visibleFrame
            let onMouseScreen = mouseScreen.frame.intersects(panel.frame)
            if !wasVisible || !onMouseScreen {
                isProgrammaticSnap = true
                if displayMode == .window {
                    let base = savedWindowFrame ?? panel.frame
                    let target: NSRect
                    if mouseScreen.frame.intersects(base) {
                        target = Self.clampedWindowFrame(base, in: visible)
                    } else {
                        target = Self.topRightWindowFrame(size: base.size, in: visible)
                    }
                    panel.setFrame(target, display: true, animate: false)
                    savedWindowFrame = target
                } else {
                    let target: NSRect
                    if !onMouseScreen {
                        target = Self.frameForAnchor(snapAnchor, size: panel.frame.size, visibleFrame: visible)
                    } else {
                        target = Self.clampedFreePillFrame(panel.frame, in: visible)
                    }
                    recordAnchor(from: target)
                    panel.setFrame(target, display: true, animate: false)
                }
                isProgrammaticSnap = false
            }
        }
        isVisible = true
        panel.alphaValue = 1.0
        panel.orderFrontRegardless()
        onVisibilityChanged?(true)
        onFrameChanged?()
        refreshClickThroughState()
    }

    /// Glides the floating pill gently into the default top-right corner with a soft fade-in.
    func glideIn() {
        let targetFrame = Self.frameForAnchor(
            Self.defaultAnchor,
            size: panel.frame.size,
            on: Self.screenContainingMouse()
        )
        let previousAnchor = snapAnchor
        snapAnchor = Self.defaultAnchor
        if snapAnchor != previousAnchor {
            dispatchAnchorEvent()
        }
        var startFrame = targetFrame
        startFrame.origin.y += Self.defaultAnchor.isBottom ? -16 : 16

        isVisible = true
        isProgrammaticSnap = true
        recordAnchor(from: targetFrame)
        panel.setFrame(startFrame, display: false)
        panel.alphaValue = 0.0
        panel.orderFrontRegardless()
        onVisibilityChanged?(true)
        onFrameChanged?()

        NSAnimationContext.runAnimationGroup(
            { context in
                context.duration = 0.28
                context.timingFunction = CAMediaTimingFunction(name: .easeOut)
                panel.animator().setFrame(targetFrame, display: true)
                panel.animator().alphaValue = 1.0
            },
            completionHandler: { [weak self] in
                Task { @MainActor [weak self] in
                    self?.isProgrammaticSnap = false
                    self?.refreshClickThroughState()
                    self?.onFrameChanged?()
                }
            }
        )
    }

    func hide() {
        isVisible = false
        lastSentAudioLevel = 0
        if isReady {
            webView.callAsyncJavaScript(
                "if (window.__adkcuSetAudioLevel) { window.__adkcuSetAudioLevel(level); }",
                arguments: ["level": 0.0],
                in: nil,
                in: .page,
                completionHandler: nil
            )
        }
        deferredReleaseWorkItem?.cancel()
        deferredReleaseWorkItem = nil
        briefNoticeClearWorkItem?.cancel()
        briefNoticeClearWorkItem = nil
        nextBriefNoticeToken &+= 1
        lastPhysicalConfirmDown = nil
        lastPhysicalHudDown = nil
        panel.allowsKeyFocus = false
        previousActiveApp = nil
        if isComposerFocused {
            isComposerFocused = false
            onComposerFocusChanged?(false)
        }
        panel.orderOut(nil)
        onVisibilityChanged?(false)
        onFrameChanged?()
    }

    func toggle() {
        if isVisible {
            hide()
        } else {
            show()
        }
    }

    func teardown() {
        isVisible = false
        lastSentAudioLevel = 0
        deferredReleaseWorkItem?.cancel()
        deferredReleaseWorkItem = nil
        briefNoticeClearWorkItem?.cancel()
        briefNoticeClearWorkItem = nil
        nextBriefNoticeToken &+= 1
        nativeSnapWorkItem?.cancel()
        nativeSnapWorkItem = nil
        webReloadWorkItem?.cancel()
        webReloadWorkItem = nil
        if let gm = globalMouseMonitor {
            NSEvent.removeMonitor(gm)
            globalMouseMonitor = nil
        }
        if let lm = localMouseMonitor {
            NSEvent.removeMonitor(lm)
            localMouseMonitor = nil
        }
        interactiveHitRects.removeAll()
        panel.allowsKeyFocus = false
        previousActiveApp = nil
        activeSafetyGate = false
        activeConfirmId = nil
        confirmRect = nil
        lastPhysicalConfirmDown = nil
        lastPhysicalHudDown = nil
        webView.configuration.userContentController.removeScriptMessageHandler(
            forName: Self.messageHandlerName
        )
        webView.navigationDelegate = nil
        webView.uiDelegate = nil
        panel.delegate = nil
        panel.orderOut(nil)
        panel.close()
        onFrameChanged?()
    }

    private func notifySafetyGateIfChanged() {
        let active = isSafetyGateActive
        refreshClickThroughState()
        guard active != lastNotifiedSafetyGateActive else { return }
        lastNotifiedSafetyGateActive = active
        onSafetyGateChanged?(active)
    }

    var currentVisibleCGFrame: CGRect? {
        guard isVisible, !isTemporarilyParked, !panel.ignoresMouseEvents else { return nil }
        return DisplayGeometry.appKitRectToCG(panel.frame)
    }

    private func isTopmostWindow(at cgPoint: CGPoint) -> Bool {
        let appKitPoint = DisplayGeometry.cgPointToAppKit(cgPoint)
        return NSWindow.windowNumber(at: appKitPoint, belowWindowWithWindowNumber: 0) == panel.windowNumber
    }

    func containsCGPoint(_ cgPoint: CGPoint) -> Bool {
        currentVisibleCGFrame?.contains(cgPoint) ?? false
    }

    /// True only when `cgPoint` hits the HUD AND no higher-level window (menu, Control Center,
    /// modal panel) covers it — used for physical user-input checks without affecting auto-park.
    func isPhysicalHit(at cgPoint: CGPoint) -> Bool {
        containsCGPoint(cgPoint) && isTopmostWindow(at: cgPoint)
    }

    func setSafetyGateActive(_ active: Bool) {
        activeSafetyGate = active
    }

    /// Pure geometry helper picking the nearest unobstructed screen edge/corner
    /// anchor frame clear of all `targetsAppKit` (with `clearancePt` margin).
    /// Returns `nil` if every anchor collides so callers can fall back to `orderOut`.
    nonisolated static func bestClearAnchorFrame(
        avoiding targetsAppKit: [CGPoint],
        currentFrame: NSRect,
        size: CGSize,
        visibleFrame: NSRect,
        clearancePt: CGFloat = 24
    ) -> (anchor: HudSnapAnchor, frame: NSRect)? {
        guard !targetsAppKit.isEmpty else { return nil }
        var best: (anchor: HudSnapAnchor, frame: NSRect, dist: CGFloat)?
        for anchor in HudSnapAnchor.allCases {
            let candidate = frameForAnchor(anchor, size: size, visibleFrame: visibleFrame)
            let padded = candidate.insetBy(dx: -clearancePt, dy: -clearancePt)
            if targetsAppKit.contains(where: { padded.contains($0) }) {
                continue
            }
            let dist = hypot(candidate.midX - currentFrame.midX, candidate.midY - currentFrame.midY)
            if best == nil || dist < best!.dist {
                best = (anchor, candidate, dist)
            }
        }
        guard let chosen = best else { return nil }
        return (chosen.anchor, chosen.frame)
    }

    /// Smoothly slides the HUD pill to the nearest unobstructed corner/edge anchor
    /// instead of blinking out with `orderOut`. Returns the previous frame and anchor
    /// so `parkTemporarily` can slide it back once the action finishes, or `nil` if
    /// no unobstructed anchor exists (triggering `orderOut` fallback).
    private func dodgeToClearAnchor(avoiding targetsCG: [CGPoint]) -> (previousFrame: NSRect, previousAnchor: HudSnapAnchor)? {
        guard displayMode == .pill, !targetsCG.isEmpty else { return nil }
        let screen = panel.screen ?? Self.screenContainingMouse()
        let visible = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
        let targetsAppKit = targetsCG.map { DisplayGeometry.cgPointToAppKit($0) }
        guard let clear = Self.bestClearAnchorFrame(
            avoiding: targetsAppKit,
            currentFrame: panel.frame,
            size: panel.frame.size,
            visibleFrame: visible
        ) else {
            return nil
        }

        let previousFrame = panel.frame
        let previousAnchor = snapAnchor
        isProgrammaticSnap = true
        NSAnimationContext.runAnimationGroup { context in
            context.duration = 0.14
            context.timingFunction = CAMediaTimingFunction(name: .easeOut)
            panel.animator().setFrame(clear.frame, display: true)
        }
        snapAnchor = clear.anchor
        dispatchAnchorEvent()
        isProgrammaticSnap = false
        return (previousFrame, previousAnchor)
    }

    /// Temporarily dodges (smooth corner slide) or hides (`orderOut` fallback) the HUD
    /// while a synthetic pointer action targets a point behind `panel.frame`, then
    /// restores it without stealing focus. Refuses to move if a safety gate
    /// (`review_pause` or `confirm_required`) is active or if the composer is focused.
    func parkTemporarily<T: Sendable>(
        for target: CGPoint? = nil,
        action: @Sendable () async throws -> T
    ) async throws -> T {
        let targets = target.map { [$0] } ?? []
        return try await parkTemporarily(avoiding: targets, action: action)
    }

    func parkTemporarily<T: Sendable>(
        avoiding targets: [CGPoint],
        action: @Sendable () async throws -> T
    ) async throws -> T {
        if isSafetyGateActive {
            throw InputInjectionError.targetInsideComputerUseWindow
        }
        if let rect = confirmRect {
            for target in targets {
                if let local = localWebPoint(forCGPoint: target), rect.contains(local) {
                    throw InputInjectionError.targetInsideComputerUseWindow
                }
            }
        }

        let overlapsPanel: Bool = {
            if !targets.isEmpty {
                return targets.contains(where: { containsCGPoint($0) })
            }
            return isVisible && !isTemporarilyParked
        }()

        guard overlapsPanel else {
            return try await action()
        }

        // Refuse to park only when the user is actively typing in the composer.
        // Do NOT refuse merely because panel.isKeyWindow is true — otherwise ComputerUse
        // cannot auto-park Window Mode to click top-right UI behind it (e.g. Chrome profile).
        guard !isComposerFocused else {
            throw InputInjectionError.targetInsideComputerUseWindow
        }

        isTemporarilyParked = true
        isSyntheticClickThrough = true
        panel.ignoresMouseEvents = true

        let dodged = dodgeToClearAnchor(avoiding: targets)
        if dodged == nil {
            panel.orderOut(nil)
        }
        onFrameChanged?()
        defer {
            isTemporarilyParked = false
            isSyntheticClickThrough = false
            if let dodged {
                if isVisible && displayMode == .pill {
                    isProgrammaticSnap = true
                    NSAnimationContext.runAnimationGroup { context in
                        context.duration = 0.14
                        context.timingFunction = CAMediaTimingFunction(name: .easeOut)
                        panel.animator().setFrame(dodged.previousFrame, display: true)
                    }
                    snapAnchor = dodged.previousAnchor
                    recordAnchor(from: dodged.previousFrame)
                    dispatchAnchorEvent()
                    isProgrammaticSnap = false
                }
            } else if isVisible {
                panel.orderFrontRegardless()
            }
            refreshClickThroughState()
            onFrameChanged?()
        }

        try await Task.sleep(nanoseconds: 35_000_000)
        return try await action()
    }

    func setAudioLevel(_ level: Double) {
        guard isVisible, isReady else { return }
        let clamped = level.isFinite ? min(max(level, 0.0), 1.0) : 0.0
        guard abs(clamped - lastSentAudioLevel) >= 0.02 || (clamped == 0 && lastSentAudioLevel != 0) else {
            return
        }
        lastSentAudioLevel = clamped
        webView.callAsyncJavaScript(
            "if (window.__adkcuSetAudioLevel) { window.__adkcuSetAudioLevel(level); }",
            arguments: ["level": clamped],
            in: nil,
            in: .page,
            completionHandler: nil
        )
    }

    /// Dispatches a structured `mic_state` frame to the HUD WebView, including
    /// `"starting": true` / `"active": false` / `"Starting mic..."` while cold-starting the mic.
    func dispatchMicState(muted: Bool, starting: Bool = false, label: String? = nil) {
        isStartingMic = starting
        var payload: [String: Any] = [
            "type": "mic_state",
            "muted": muted,
            "active": !muted && !starting,
            "starting": starting,
        ]
        if starting {
            payload["state"] = "starting_mic"
            payload["label"] = label ?? "Starting mic..."
        } else if let label, !label.isEmpty {
            payload["label"] = label
        }
        dispatchEvent(payload)
    }

    /// Displays a transient HUD banner notice (e.g. premature PTT release while mic was
    /// still cold-starting) and automatically clears it after `durationSeconds` unless
    /// superseded by a newer server banner.
    func showBriefNotice(_ message: String, durationSeconds: TimeInterval = 2.5) {
        let trimmed = message.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        briefNoticeClearWorkItem?.cancel()
        briefNoticeClearWorkItem = nil
        nextBriefNoticeToken &+= 1
        let noticeToken = nextBriefNoticeToken
        let clampedDuration = min(max(durationSeconds, 0.5), 10.0)

        isDispatchingBriefNotice = true
        dispatchEvent([
            "type": "show_text",
            "banner": [
                "text": trimmed,
                "ttl_s": clampedDuration,
                "updated_at": Int64(Date().timeIntervalSince1970 * 1000),
            ],
        ])
        isDispatchingBriefNotice = false

        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, self.nextBriefNoticeToken == noticeToken else { return }
                self.briefNoticeClearWorkItem = nil
                self.isDispatchingBriefNotice = true
                self.dispatchEvent(["type": "clear_text"])
                self.isDispatchingBriefNotice = false
            }
        }
        briefNoticeClearWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + clampedDuration, execute: work)
    }

    func dispatchEvent(_ payload: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: payload),
              let str = String(data: data, encoding: .utf8)
        else {
            return
        }
        updateSafetyGateState(from: payload)
        enqueueOrEvaluateHudEvent(jsonString: str)
    }

    func dispatchEvent(jsonString: String) {
        sendHudEvent(jsonString: jsonString)
    }

    func sendHudEvent(jsonString: String) {
        updateSafetyGateState(from: jsonString)
        enqueueOrEvaluateHudEvent(jsonString: jsonString)
    }

    private func enqueueOrEvaluateHudEvent(jsonString: String) {
        // Validate JSON before forwarding; pass as an explicit JS argument via
        // callAsyncJavaScript so untrusted data is never interpolated into code.
        guard let data = jsonString.data(using: .utf8),
              (try? JSONSerialization.jsonObject(with: data)) != nil
        else {
            return
        }
        if isReady {
            webView.callAsyncJavaScript(
                "if (window.__adkcuOnHudEvent) { window.__adkcuOnHudEvent(JSON.parse(raw)); }",
                arguments: ["raw": jsonString],
                in: nil,
                in: .page,
                completionHandler: nil
            )
        } else {
            if pendingScripts.count >= 32 {
                pendingScripts.removeFirst()
            }
            pendingScripts.append(jsonString)
        }
    }

    private func updateSafetyGateState(from jsonString: String) {
        guard let data = jsonString.data(using: .utf8),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        else {
            return
        }
        updateSafetyGateState(from: obj)
    }

    private func updateSafetyGateState(from dict: [String: Any]) {
        guard let type = dict["type"] as? String else { return }
        switch type {
        case "settings", "ready", "hud_ready":
            let settingsObj = (dict["settings"] as? [String: Any]) ?? dict
            if let raw = settingsObj["keep_focus"] as? String,
               let mode = KeepFocusMode(rawValue: raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased())
            {
                keepFocusMode = mode
            }
        case "safety":
            if let verdict = dict["verdict"] as? [String: Any],
               let tier = verdict["tier"] as? String,
               (tier == "review_pause" || tier == "confirm_required")
            {
                activeSafetyGate = true
            }
        case "safety_resolved", "emergency_stop":
            activeSafetyGate = false
        case "state", "session_state":
            let active = (dict["session_active"] as? Bool) ?? (dict["active"] as? Bool)
            if active == false {
                activeSafetyGate = false
                isStartingMic = false
            }
        case "mic_state":
            isStartingMic = (dict["starting"] as? Bool) ?? false
        case "show_text", "clear_text":
            if !isDispatchingBriefNotice {
                briefNoticeClearWorkItem?.cancel()
                briefNoticeClearWorkItem = nil
                nextBriefNoticeToken &+= 1
            }
        default:
            break
        }
    }

    private func releaseKeyFocus() {
        deferredReleaseWorkItem?.cancel()
        deferredReleaseWorkItem = nil

        guard !isComposerFocused else { return }

        // Defer release while a mouse button is down so clicking Send or Mic
        // while the composer is focused never drops the click mid-press.
        if NSEvent.pressedMouseButtons != 0 {
            let work = DispatchWorkItem { [weak self] in
                Task { @MainActor [weak self] in
                    self?.releaseKeyFocus()
                }
            }
            deferredReleaseWorkItem = work
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.05, execute: work)
            return
        }

        panel.allowsKeyFocus = false
        if panel.isKeyWindow {
            // Never call resignKey() directly; ordering out cleanly returns key focus
            // to the prior app, then orderFrontRegardless restores the non-activating pill.
            panel.orderOut(nil)
            if isVisible && !isTemporarilyParked {
                panel.orderFrontRegardless()
            }
        }

        if let prev = previousActiveApp {
            previousActiveApp = nil
            if !prev.isTerminated && prev != NSRunningApplication.current {
                prev.activate()
            }
        }
    }

    private func applyKeepFocusPolicy() {
        guard isVisible else { return }
        switch keepFocusMode {
        case .automatic, .never:
            if !isComposerFocused, (panel.isKeyWindow || panel.allowsKeyFocus) {
                releaseKeyFocus()
            }
        case .always:
            break
        }
    }

    private func applyPostSubmitFocusPolicy() {
        switch keepFocusMode {
        case .always:
            if isVisible {
                panel.allowsKeyFocus = true
                panel.makeKeyAndOrderFront(nil)
            }
        case .never, .automatic:
            if isComposerFocused {
                isComposerFocused = false
                onComposerFocusChanged?(false)
            }
            webView.evaluateJavaScript(
                "document.activeElement && document.activeElement.blur && document.activeElement.blur();",
                completionHandler: nil
            )
            releaseKeyFocus()
        }
    }

    // MARK: - Physical Confirmation Authentication

    /// Called by SafetyMonitor on every untagged physical leftMouseDown.
    func recordPhysicalMouseDown(cgPoint: CGPoint, timestamp: TimeInterval) {
        guard isVisible,
              isSafetyGateActive,
              isTopmostWindow(at: cgPoint),
              let localPoint = localWebPoint(forCGPoint: cgPoint)
        else {
            return
        }
        let confirmId = activeConfirmId ?? ""
        lastPhysicalHudDown = (confirmId: confirmId, timestamp: timestamp)
        if !confirmId.isEmpty,
           let rect = confirmRect,
           rect.insetBy(dx: -12, dy: -12).contains(localPoint)
        {
            lastPhysicalConfirmDown = (confirmId: confirmId, timestamp: timestamp)
        }
    }

    /// Called by SafetyMonitor on every untagged physical leftMouseUp.
    func recordPhysicalMouseUp(cgPoint: CGPoint, timestamp: TimeInterval) {
        guard isVisible,
              isTopmostWindow(at: cgPoint),
              let confirmId = activeConfirmId,
              let rect = confirmRect,
              let down = lastPhysicalConfirmDown,
              down.confirmId == confirmId,
              (timestamp - down.timestamp) <= Self.physicalClickWindowSeconds,
              let localPoint = localWebPoint(forCGPoint: cgPoint),
              rect.contains(localPoint)
        else {
            return
        }
        emitPhysicalConfirm(confirmId: confirmId)
    }

    private func emitPhysicalConfirm(confirmId: String) {
        guard !respondedConfirmIds.contains(confirmId) else { return }
        respondedConfirmIds.insert(confirmId)
        if respondedConfirmIds.count > 256 {
            respondedConfirmIds.removeFirst()
        }
        activeConfirmId = nil
        confirmRect = nil
        lastPhysicalConfirmDown = nil
        lastPhysicalHudDown = nil
        activeSafetyGate = false
        onConfirmRespond?(confirmId, true, true)
    }

    private func localWebPoint(forCGPoint cgPoint: CGPoint) -> CGPoint? {
        let appKitPoint = DisplayGeometry.cgPointToAppKit(cgPoint)
        guard panel.frame.contains(appKitPoint) else { return nil }
        return CGPoint(
            x: appKitPoint.x - panel.frame.minX,
            y: panel.frame.maxY - appKitPoint.y
        )
    }

    // MARK: - Magnetic 6-Edge Snap

    private func dispatchAnchorEvent() {
        dispatchEvent([
            "type": "hud_anchor",
            "edge": snapAnchor.isBottom ? "bottom" : "top",
            "align": snapAnchor.horizontalAlign,
        ])
    }

    func snapToNearestAnchor(animated: Bool = true) {
        let center = CGPoint(x: panel.frame.midX, y: panel.frame.midY)
        let targetScreen = NSScreen.screens.first(where: { $0.frame.contains(center) })
            ?? panel.screen
            ?? NSScreen.main
            ?? NSScreen.screens.first
        guard let screen = targetScreen else { return }

        let visible = screen.visibleFrame
        let relativeY = (center.y - visible.minY) / max(1, visible.height)
        let relativeX = (center.x - visible.minX) / max(1, visible.width)
        let isBottom = relativeY < 0.5
        let previousAnchor = snapAnchor
        if relativeX < 0.33 {
            snapAnchor = isBottom ? .bottomLeft : .topLeft
        } else if relativeX > 0.67 {
            snapAnchor = isBottom ? .bottomRight : .topRight
        } else {
            snapAnchor = isBottom ? .bottomCenter : .topCenter
        }

        if snapAnchor != previousAnchor {
            dispatchAnchorEvent()
        }

        let clamped = Self.clampedFreePillFrame(panel.frame, in: visible)
        recordAnchor(from: clamped)
        isProgrammaticSnap = true
        defer {
            isProgrammaticSnap = false
            refreshClickThroughState()
            onFrameChanged?()
        }
        if abs(clamped.origin.x - panel.frame.origin.x) > 0.5 || abs(clamped.origin.y - panel.frame.origin.y) > 0.5 {
            panel.setFrame(clamped, display: true, animate: animated)
        }
    }

    /// Keeps a freely-dragged floating pill at the exact spot the user dropped it,
    /// clamping only when it extends outside the visible display frame.
    nonisolated static func clampedFreePillFrame(
        _ current: NSRect,
        in visible: NSRect,
        padding: CGFloat = freePillEdgeInset
    ) -> NSRect {
        let minX = visible.minX + padding
        let maxX = max(minX, visible.maxX - current.width - padding)
        let minY = visible.minY + padding
        let maxY = max(minY, visible.maxY - current.height - padding)
        let x = min(max(current.origin.x, minX), maxX)
        let y = min(max(current.origin.y, minY), maxY)
        return NSRect(x: x.rounded(), y: y.rounded(), width: current.width.rounded(), height: current.height.rounded())
    }

    /// Re-clamps the HUD panel cleanly inside the visible screen frame after display
    /// geometry changes (even when hidden, preventing off-screen stranding after monitor unplug).
    func handleScreenParametersChanged() {
        let screens = NSScreen.screens
        guard !screens.isEmpty else { return }
        if displayMode == .window {
            let candidate = savedWindowFrame ?? panel.frame
            let targetScreen = screens.first(where: { $0.frame.intersects(candidate) })
                ?? Self.screenContainingMouse()
                ?? screens.first
            let visible = targetScreen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
            let clamped = Self.clampedWindowFrame(candidate, in: visible)
            isProgrammaticSnap = true
            panel.setFrame(clamped, display: isVisible, animate: false)
            isProgrammaticSnap = false
            savedWindowFrame = clamped
            refreshClickThroughState()
            onFrameChanged?()
            return
        }
        if !screens.contains(where: { $0.frame.intersects(panel.frame) }) {
            let targetScreen = Self.screenContainingMouse() ?? screens.first
            if let visible = targetScreen?.visibleFrame {
                let targetFrame = Self.frameForAnchor(snapAnchor, size: panel.frame.size, visibleFrame: visible)
                recordAnchor(from: targetFrame)
                isProgrammaticSnap = true
                panel.setFrame(targetFrame, display: isVisible, animate: false)
                isProgrammaticSnap = false
                refreshClickThroughState()
                onFrameChanged?()
                return
            }
        }
        snapToNearestAnchor(animated: false)
    }

    nonisolated static func topRightWindowFrame(
        size: CGSize = defaultWindowSize,
        in visibleFrame: NSRect,
        padding: CGFloat = edgeMargin
    ) -> NSRect {
        let maxAvailW = max(240, visibleFrame.width - padding * 2)
        let maxAvailH = max(180, visibleFrame.height - padding * 2)
        let clampedW = min(max(size.width, min(minWindowSize.width, maxAvailW)), min(maxWindowSize.width, maxAvailW))
        let clampedH = min(max(size.height, min(minWindowSize.height, maxAvailH)), min(maxWindowSize.height, maxAvailH))
        let x = visibleFrame.maxX - clampedW - padding
        let y = visibleFrame.maxY - clampedH - padding
        return NSRect(x: x.rounded(), y: y.rounded(), width: clampedW.rounded(), height: clampedH.rounded())
    }

    nonisolated static func clampedWindowFrame(
        _ current: NSRect,
        in visibleFrame: NSRect,
        padding: CGFloat = edgeMargin
    ) -> NSRect {
        let maxAvailW = max(240, visibleFrame.width - padding * 2)
        let maxAvailH = max(180, visibleFrame.height - padding * 2)
        let width = min(max(current.width, min(minWindowSize.width, maxAvailW)), min(maxWindowSize.width, maxAvailW))
        let height = min(max(current.height, min(minWindowSize.height, maxAvailH)), min(maxWindowSize.height, maxAvailH))
        let minX = visibleFrame.minX + padding
        let maxX = max(minX, visibleFrame.maxX - width - padding)
        let minY = visibleFrame.minY + padding
        let maxY = max(minY, visibleFrame.maxY - height - padding)
        let x = min(max(current.origin.x, minX), maxX)
        let y = min(max(current.origin.y, minY), maxY)
        return NSRect(x: x.rounded(), y: y.rounded(), width: width.rounded(), height: height.rounded())
    }

    private func recordAnchor(from frame: NSRect) {
        savedAnchorX = snapAnchor.horizontalAnchorX(for: frame)
        savedAnchorEdgeY = snapAnchor.isBottom ? frame.minY : frame.maxY
        lastPlacedFrame = frame
    }

    nonisolated static func frameForAnchor(
        _ anchor: HudSnapAnchor,
        size: CGSize,
        visibleFrame visible: NSRect
    ) -> NSRect {
        let maxW = max(240, min(720, visible.width - edgeMargin * 2))
        let maxH = max(56, min(600, visible.height - edgeMargin * 2))
        let clampedW = min(max(size.width, 96), maxW)
        let clampedH = min(max(size.height, 44), maxH)
        let y: CGFloat = anchor.isBottom
            ? visible.minY + 12
            : visible.maxY - clampedH - 8

        let x: CGFloat
        switch anchor {
        case .bottomLeft, .topLeft:
            x = visible.minX + edgeMargin
        case .bottomCenter, .topCenter:
            x = visible.midX - clampedW / 2.0
        case .bottomRight, .topRight:
            x = max(visible.minX + edgeMargin, visible.maxX - clampedW - topRightPillInset)
        }
        return NSRect(x: x.rounded(), y: y.rounded(), width: clampedW.rounded(), height: clampedH.rounded())
    }

    private static func frameForAnchor(
        _ anchor: HudSnapAnchor,
        size: CGSize,
        on screen: NSScreen?
    ) -> NSRect {
        let visible = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
        return frameForAnchor(anchor, size: size, visibleFrame: visible)
    }

    /// Anchor-preserving resize geometry: grows upward when anchored to the bottom edge
    /// and downward when anchored to the top edge, while pinning the horizontal anchor
    /// edge (left for left anchors, right for right anchors, center for center anchors)
    /// so expanding cards underneath never shift the pill sideways.
    nonisolated static func clampedPillFrame(
        requestedSize: CGSize,
        anchor: HudSnapAnchor,
        anchorX: CGFloat,
        anchorEdgeY: CGFloat,
        visibleFrame visible: NSRect
    ) -> NSRect {
        let clampedW = min(max(requestedSize.width, 84), max(84, visible.width - freePillEdgeInset * 2))
        let clampedH = min(max(requestedSize.height, 44), max(44, visible.height - freePillEdgeInset * 2))

        let minX = visible.minX + freePillEdgeInset
        let maxX = max(minX, visible.maxX - clampedW - freePillEdgeInset)
        let rawX: CGFloat
        switch anchor {
        case .bottomLeft, .topLeft:
            rawX = anchorX
        case .bottomRight, .topRight:
            rawX = anchorX - clampedW
        case .bottomCenter, .topCenter:
            rawX = anchorX - clampedW / 2.0
        }
        let x = min(max(rawX.rounded(), minX), maxX)

        let rawY = anchor.isBottom ? anchorEdgeY : (anchorEdgeY - clampedH)
        let minY = visible.minY + 12
        let maxY = max(minY, visible.maxY - clampedH - 8)
        let y = min(max(rawY.rounded(), minY), maxY)

        return NSRect(x: x, y: y, width: clampedW.rounded(), height: clampedH.rounded())
    }

    private func hudURL() -> URL? {
        var components = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        components?.path = "/computer-use.html"
        components?.fragment = "/hud"
        return components?.url
    }

    // MARK: - NSWindowDelegate

    func windowDidMove(_ notification: Notification) {
        guard !isProgrammaticSnap, dragStartOrigin == nil else { return }
        if displayMode == .window {
            savedWindowFrame = panel.frame
            onFrameChanged?()
            return
        }
        nativeSnapWorkItem?.cancel()
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                self?.snapToNearestAnchor(animated: true)
            }
        }
        nativeSnapWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.18, execute: work)
    }

    func windowDidEndLiveResize(_ notification: Notification) {
        if displayMode == .window {
            if Self.shouldCollapseWindowToPill(height: panel.frame.height) {
                // Keep the previous comfortable savedWindowFrame so re-opening via Cmd+Shift+W
                // doesn't reopen at the collapsed height.
                let previousSaved = savedWindowFrame
                setDisplayMode(.pill, dockTopRight: false)
                if let previousSaved, !Self.shouldCollapseWindowToPill(height: previousSaved.height) {
                    savedWindowFrame = previousSaved
                }
                onDisplayModeChanged?(.pill)
                return
            }
            savedWindowFrame = panel.frame
            onFrameChanged?()
            return
        }
        snapToNearestAnchor(animated: true)
    }

    func windowDidResignKey(_ notification: Notification) {
        panel.allowsKeyFocus = false
        if isComposerFocused {
            isComposerFocused = false
            onComposerFocusChanged?(false)
        }
    }

    // MARK: - WKScriptMessageHandler

    func userContentController(
        _ userContentController: WKUserContentController,
        didReceive message: WKScriptMessage
    ) {
        guard message.name == Self.messageHandlerName,
              let body = message.body as? [String: Any]
        else {
            return
        }

        if let ready = body["ready"] as? Bool, ready {
            isReady = true
            webReloadAttempts = 0
            webReloadWorkItem?.cancel()
            webReloadWorkItem = nil
            let queued = pendingScripts
            pendingScripts.removeAll()
            if !queued.isEmpty {
                webView.callAsyncJavaScript(
                    "if (window.__adkcuOnHudEvent) { for (const raw of items) { try { window.__adkcuOnHudEvent(JSON.parse(raw)); } catch (e) {} } }",
                    arguments: ["items": queued],
                    in: nil,
                    in: .page,
                    completionHandler: nil
                )
            }
            dispatchAnchorEvent()
            dispatchEvent(["type": "hud_display_mode", "mode": displayMode.rawValue])
            onReady?()
        }

        if let focused = body["composerFocused"] as? Bool {
            if focused {
                deferredReleaseWorkItem?.cancel()
                deferredReleaseWorkItem = nil
                if let front = NSWorkspace.shared.frontmostApplication,
                   front != NSRunningApplication.current
                {
                    previousActiveApp = front
                }
                // WKWebView's out-of-process WebContent only receives keyboard
                // input on macOS when the host app is active and the panel is key.
                // Avoid calling makeFirstResponder(webView) if an internal WKContentView
                // descendant is already first responder (otherwise AppKit resigns it and blurs DOM).
                panel.allowsKeyFocus = true
                NSApp.activate()
                panel.makeKeyAndOrderFront(nil)
                let alreadyInsideWebView: Bool
                if let responderView = panel.firstResponder as? NSView {
                    alreadyInsideWebView = responderView.isDescendant(of: webView)
                } else {
                    alreadyInsideWebView = false
                }
                if !alreadyInsideWebView {
                    panel.makeFirstResponder(webView)
                }
                if !isComposerFocused {
                    isComposerFocused = true
                    onComposerFocusChanged?(true)
                }
            } else {
                if isComposerFocused {
                    isComposerFocused = false
                    onComposerFocusChanged?(false)
                }
                if keepFocusMode != .always, (panel.isKeyWindow || panel.allowsKeyFocus) {
                    releaseKeyFocus()
                }
            }
        }

        if let confirmObj = body["confirmRect"] as? [String: Any] {
            if let clear = confirmObj["clear"] as? Bool, clear {
                activeConfirmId = nil
                confirmRect = nil
                lastPhysicalConfirmDown = nil
                lastPhysicalHudDown = nil
            } else if let confirmId = confirmObj["confirmId"] as? String,
                      !confirmId.isEmpty,
                      let x = Self.finiteDouble(confirmObj["x"]),
                      let y = Self.finiteDouble(confirmObj["y"]),
                      let width = Self.finiteDouble(confirmObj["width"]),
                      let height = Self.finiteDouble(confirmObj["height"]),
                      width > 0, height > 0
            {
                activeConfirmId = confirmId
                confirmRect = CGRect(x: x, y: y, width: width, height: height)
            }
        }

        if let approveId = body["confirmApprove"] as? String, !approveId.isEmpty {
            let now = ProcessInfo.processInfo.systemUptime
            // Only honor approval when backed by an untagged physical mouseDown on the
            // Allow button or inside the HUD panel within physicalClickWindowSeconds.
            let matchedConfirmDown = lastPhysicalConfirmDown.map { down in
                down.confirmId == approveId && (now - down.timestamp) <= Self.physicalClickWindowSeconds
            } ?? false
            let matchedHudDown = lastPhysicalHudDown.map { down in
                down.confirmId == approveId && (now - down.timestamp) <= Self.physicalClickWindowSeconds
            } ?? false
            if matchedConfirmDown || matchedHudDown {
                emitPhysicalConfirm(confirmId: approveId)
            }
        }

        if let rejectId = body["confirmReject"] as? String, !rejectId.isEmpty {
            // Allow Deny immediately without blocking on the physical click window.
            if !respondedConfirmIds.contains(rejectId) {
                respondedConfirmIds.insert(rejectId)
                if respondedConfirmIds.count > 256 {
                    respondedConfirmIds.removeFirst()
                }
                activeConfirmId = nil
                confirmRect = nil
                lastPhysicalConfirmDown = nil
                lastPhysicalHudDown = nil
                activeSafetyGate = false
                onConfirmRespond?(rejectId, false, true)
            }
        }

        if let cancelId = Self.extractActionId(body["review_cancel"]) ?? Self.extractActionId(body["reviewCancel"]) {
            activeSafetyGate = false
            onReviewCancel?(cancelId)
        }

        if let skipId = Self.extractActionId(body["review_skip"]) ?? Self.extractActionId(body["reviewSkip"]) {
            let now = ProcessInfo.processInfo.systemUptime
            let matchedPhysicalDown = lastPhysicalHudDown.map { down in
                (now - down.timestamp) <= Self.physicalClickWindowSeconds
            } ?? false
            guard matchedPhysicalDown else {
                return
            }
            lastPhysicalHudDown = nil
            activeSafetyGate = false
            onReviewSkip?(skipId, true)
        }

        if let rawText = body["composerText"] as? String {
            let clean = Self.sanitizeComposerText(rawText)
            if !clean.isEmpty {
                onComposerText?(clean)
                applyPostSubmitFocusPolicy()
            }
        }

        if let rawHitRects = body["hitRects"] as? [[String: Any]] {
            var parsed: [CGRect] = []
            parsed.reserveCapacity(rawHitRects.count)
            for item in rawHitRects {
                if let x = Self.finiteDouble(item["x"]),
                   let y = Self.finiteDouble(item["y"]),
                   let width = Self.finiteDouble(item["width"]),
                   let height = Self.finiteDouble(item["height"]),
                   width > 0, height > 0
                {
                    parsed.append(CGRect(x: x, y: y, width: width, height: height))
                }
            }
            interactiveHitRects = parsed
            refreshClickThroughState()
        }

        if displayMode == .pill,
           let resize = body["resize"] as? [String: Any],
           let w = Self.finiteDouble(resize["width"]),
           let h = Self.finiteDouble(resize["height"]),
           w >= 48, h >= 36
        {
            let clampedW = min(max(w, 84), 720)
            let clampedH = min(max(h, 44), 600)
            let requestedSize = CGSize(width: clampedW, height: clampedH)
            guard dragStartOrigin == nil else {
                pendingResizeSize = requestedSize
                return
            }
            pendingResizeSize = nil
            applyPanelSizeIfNeeded(requestedSize)
        }

        if let drag = (body["hudDrag"] as? [String: Any]) ?? (body["drag"] as? [String: Any]),
           let phase = drag["phase"] as? String
        {
            switch phase {
            case "start":
                dragStartOrigin = panel.frame.origin
                dragStartMouse = NSEvent.mouseLocation
            case "move":
                if let startOrigin = dragStartOrigin, let startMouse = dragStartMouse {
                    let current = NSEvent.mouseLocation
                    let newOrigin = CGPoint(
                        x: startOrigin.x + (current.x - startMouse.x),
                        y: startOrigin.y + (current.y - startMouse.y)
                    )
                    panel.setFrameOrigin(newOrigin)
                }
            case "end":
                dragStartOrigin = nil
                dragStartMouse = nil
                if displayMode == .window {
                    savedWindowFrame = panel.frame
                    onFrameChanged?()
                } else {
                    snapToNearestAnchor(animated: true)
                    if let queuedSize = pendingResizeSize {
                        pendingResizeSize = nil
                        applyPanelSizeIfNeeded(queuedSize)
                    }
                }
            default:
                break
            }
        }

        if let stretch = body["pillStretch"] as? [String: Any],
           let phase = stretch["phase"] as? String
        {
            switch phase {
            case "start":
                stretchStartMouse = NSEvent.mouseLocation
                stretchStartFrame = panel.frame
                stretchDirection = (stretch["direction"] as? String) ?? (snapAnchor.isBottom ? "up" : "down")
                stretchActivatedWindow = false
            case "move":
                guard let startMouse = stretchStartMouse,
                      let startFrame = stretchStartFrame
                else { break }
                let cur = NSEvent.mouseLocation
                let delta = stretchDirection == "up" ? (cur.y - startMouse.y) : (startMouse.y - cur.y)
                if !stretchActivatedWindow && delta >= 28 {
                    stretchActivatedWindow = true
                    let screen = panel.screen ?? NSScreen.main ?? NSScreen.screens.first
                    let visible = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
                    let targetW = max(360, savedWindowFrame?.width ?? Self.defaultWindowSize.width)
                    let targetH = max(140, startFrame.height + delta)
                    let rawX = startFrame.midX - targetW / 2.0
                    let rawY = stretchDirection == "up" ? startFrame.minY : (startFrame.maxY - targetH)
                    let targetFrame = Self.clampedWindowFrame(
                        NSRect(x: rawX, y: rawY, width: targetW, height: targetH),
                        in: visible
                    )
                    isProgrammaticSnap = true
                    displayMode = .window
                    panel.styleMask = [.nonactivatingPanel, .titled, .resizable, .fullSizeContentView]
                    panel.titleVisibility = .hidden
                    panel.titlebarAppearsTransparent = true
                    panel.standardWindowButton(.closeButton)?.isHidden = true
                    panel.standardWindowButton(.miniaturizeButton)?.isHidden = true
                    panel.standardWindowButton(.zoomButton)?.isHidden = true
                    panel.isMovableByWindowBackground = false
                    panel.hasShadow = true
                    panel.minSize = Self.minWindowSize
                    panel.maxSize = Self.maxWindowSize
                    panel.setFrame(targetFrame, display: true, animate: false)
                    isProgrammaticSnap = false
                    dispatchEvent(["type": "hud_display_mode", "mode": HudDisplayMode.window.rawValue])
                    refreshClickThroughState()
                    onFrameChanged?()
                } else if stretchActivatedWindow && displayMode == .window {
                    let screen = panel.screen ?? NSScreen.main ?? NSScreen.screens.first
                    let visible = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
                    let curFrame = panel.frame
                    let targetH = max(Self.minWindowSize.height, startFrame.height + delta)
                    let rawY = stretchDirection == "up" ? startFrame.minY : (startFrame.maxY - targetH)
                    let targetFrame = Self.clampedWindowFrame(
                        NSRect(x: curFrame.origin.x, y: rawY, width: curFrame.width, height: targetH),
                        in: visible
                    )
                    isProgrammaticSnap = true
                    panel.setFrame(targetFrame, display: true, animate: false)
                    isProgrammaticSnap = false
                    onFrameChanged?()
                }
            case "end":
                let activated = stretchActivatedWindow
                stretchStartMouse = nil
                stretchStartFrame = nil
                stretchActivatedWindow = false
                if activated && displayMode == .window {
                    if Self.shouldCollapseWindowToPill(height: panel.frame.height) {
                        let previousSaved = savedWindowFrame
                        setDisplayMode(.pill, dockTopRight: false)
                        if let previousSaved, !Self.shouldCollapseWindowToPill(height: previousSaved.height) {
                            savedWindowFrame = previousSaved
                        }
                        onDisplayModeChanged?(.pill)
                    } else {
                        savedWindowFrame = panel.frame
                        onDisplayModeChanged?(.window)
                        onFrameChanged?()
                    }
                }
            default:
                break
            }
        }

        if let action = body["action"] as? String, !action.isEmpty {
            switch action {
            case "toggleWindowMode":
                onToggleWindowMode?()
            default:
                onActionRequested?(action)
            }
        }

        if let dismissRaw = body["dismissOverlay"] {
            let ids = Self.extractOverlayIds(dismissRaw)
            if !ids.isEmpty {
                onDismissOverlay?(ids)
            }
        }
    }

    private func applyPanelSizeIfNeeded(_ size: CGSize) {
        let cur = panel.frame
        if abs(cur.width - size.width) > 1.0 || abs(cur.height - size.height) > 1.0 {
            let screen = panel.screen ?? NSScreen.main ?? NSScreen.screens.first
            let visible = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)

            // If the user moved the panel since our last programmatic placement,
            // establish a new anchor from the current frame; otherwise preserve the
            // saved anchor so collapsing an expanded card undoes any edge-clamp shift.
            if savedAnchorX == nil || savedAnchorEdgeY == nil {
                recordAnchor(from: cur)
            } else if let last = lastPlacedFrame,
                      (abs(cur.minX - last.minX) > 1.5 || abs(cur.minY - last.minY) > 1.5)
            {
                recordAnchor(from: cur)
            }

            let anchorX = savedAnchorX ?? snapAnchor.horizontalAnchorX(for: cur)
            let anchorEdgeY = savedAnchorEdgeY ?? (snapAnchor.isBottom ? cur.minY : cur.maxY)

            let targetFrame = Self.clampedPillFrame(
                requestedSize: size,
                anchor: snapAnchor,
                anchorX: anchorX,
                anchorEdgeY: anchorEdgeY,
                visibleFrame: visible
            )
            lastPlacedFrame = targetFrame

            isProgrammaticSnap = true
            defer {
                isProgrammaticSnap = false
                refreshClickThroughState()
                onFrameChanged?()
            }
            panel.setFrame(targetFrame, display: true, animate: false)
        }
    }

    private static func finiteDouble(_ value: Any?) -> Double? {
        guard let number = value as? NSNumber else { return nil }
        if CFGetTypeID(number) == CFBooleanGetTypeID() {
            return nil
        }
        let d = number.doubleValue
        return d.isFinite ? d : nil
    }

    private static func extractActionId(_ value: Any?) -> String? {
        if let str = value as? String {
            let trimmed = str.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }
        if let dict = value as? [String: Any],
           let str = (dict["action_id"] as? String) ?? (dict["id"] as? String)
        {
            let trimmed = str.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }
        return nil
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

    private static func sanitizeComposerText(_ raw: String) -> String {
        let filteredScalars = raw.unicodeScalars.filter { scalar in
            if scalar == "\t" || scalar == "\n" || scalar == " " {
                return true
            }
            return !CharacterSet.controlCharacters.contains(scalar)
        }
        let collapsed = String(String.UnicodeScalarView(filteredScalars))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        if collapsed.count > 4000 {
            return String(collapsed.prefix(4000))
        }
        return collapsed
    }
}
