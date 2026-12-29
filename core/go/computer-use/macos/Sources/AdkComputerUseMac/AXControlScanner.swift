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
import ApplicationServices
import CoreGraphics
import CryptoKit
import Foundation

/// Foreground-window Accessibility control scanner assigning compact `#N` refs.
/// `controls/mac.js` + `controls/map.js`:
/// - Strict 160 ms wall-clock budget, 0.04 s per-element AX messaging timeout
///   (NEVER mutating the global timeout on `AXUIElementCreateSystemWide()`).
/// - BFS over `AXVisibleChildren` (falling back to `AXChildren`), bounded to
///   256 queued nodes and 64 matched controls.
/// - Never reads `AXValue` and never descends into secure/password fields.
/// - Z-order verified via `AXUIElementCopyElementAtPosition`.
/// - PII/secret scrubbed labels (`cleanName`).
/// - Safe one-shot `tryAXPress(atNormalizedX:y:displayId:)` with press-time
///   Z-order and focus re-verification.
enum AXControlScanner {
    static let wallClockBudgetSeconds: TimeInterval = 0.220
    static let bfsReserveSeconds: TimeInterval = 0.025
    static let perElementTimeoutSeconds: Float = 0.04
    static let hitTestTimeoutSeconds: Float = 0.06
    static let axPressActionTimeoutSeconds: Float = 0.25
    static let maxQueueSize: Int = 512
    static let maxControls: Int = 128
    static let maxSnapshotControls: Int = 96
    static let maxLabelLength: Int = 96
    static let maxDialogTextLength: Int = 200
    static let maxDialogTextNodes: Int = 24

    // Tracks PIDs on which we have already enabled Chromium/Electron web AX trees
    // (AXEnhancedUserInterface / AXManualAccessibility) so Chrome/Arc/Brave/VS Code/Slack
    // expose live AXWebArea links, buttons, headlines, and inputs without CDP flags.
    private static let enhancedAXLock = NSLock()
    private static var enhancedAXPids = Set<pid_t>()

    private static func ensureEnhancedAccessibilityEnabled(pid: pid_t) {
        guard pid > 0, pid != ProcessInfo.processInfo.processIdentifier else { return }
        enhancedAXLock.lock()
        let alreadyEnabled = enhancedAXPids.contains(pid)
        enhancedAXLock.unlock()
        if alreadyEnabled { return }

        guard let runningApp = NSRunningApplication(processIdentifier: pid),
              !runningApp.isTerminated,
              let bundleId = runningApp.bundleIdentifier,
              !bundleId.isEmpty
        else {
            return
        }
        // Skip Apple first-party apps (native AX already active) and denylisted vaults.
        let lower = bundleId.lowercased()
        if lower.hasPrefix("com.apple.") && !isBrowserBundleId(bundleId) {
            enhancedAXLock.lock()
            enhancedAXPids.insert(pid)
            enhancedAXLock.unlock()
            return
        }

        let appEl = AXUIElementCreateApplication(pid)
        // Always scope short timeout to the individual app ref (never systemWide).
        _ = AXUIElementSetMessagingTimeout(appEl, perElementTimeoutSeconds)
        if isBrowserBundleId(bundleId) {
            _ = AXUIElementSetAttributeValue(
                appEl,
                "AXEnhancedUserInterface" as CFString,
                kCFBooleanTrue
            )
        } else {
            // Electron / Chromium-embedded desktop apps (VS Code, Slack, Figma, Notion, Discord).
            _ = AXUIElementSetAttributeValue(
                appEl,
                "AXManualAccessibility" as CFString,
                kCFBooleanTrue
            )
            _ = AXUIElementSetAttributeValue(
                appEl,
                "AXEnhancedUserInterface" as CFString,
                kCFBooleanTrue
            )
        }
        enhancedAXLock.lock()
        if enhancedAXPids.count > 64 {
            enhancedAXPids.removeAll(keepingCapacity: true)
        }
        enhancedAXPids.insert(pid)
        enhancedAXLock.unlock()
    }

    /// Bounded shallow BFS (max 40 nodes, <= 25 ms) locating the active tab's
    /// `AXWebArea` inside a browser/Electron window so visible page controls are
    /// seeded into the main scan ahead of tab-strip/toolbar chrome.
    private static func discoverWebAreaRoots(
        window: AXUIElement,
        ownerPid: pid_t,
        deadline: TimeInterval
    ) -> [AXUIElement] {
        let probeDeadline = min(deadline - bfsReserveSeconds, ProcessInfo.processInfo.systemUptime + 0.025)
        var probeQueue: [AXUIElement] = [window]
        var webAreas: [AXUIElement] = []
        var idx = 0
        let maxProbeNodes = 40
        while idx < probeQueue.count && idx < maxProbeNodes && ProcessInfo.processInfo.systemUptime < probeDeadline {
            let el = probeQueue[idx]
            idx += 1
            _ = AXUIElementSetMessagingTimeout(el, perElementTimeoutSeconds)
            var roleRef: CFTypeRef?
            if AXUIElementCopyAttributeValue(el, kAXRoleAttribute as CFString, &roleRef) == .success,
               let role = roleRef as? String,
               role == "AXWebArea"
            {
                webAreas.append(el)
                if webAreas.count >= 2 { break }
                continue
            }
            let room = maxProbeNodes - probeQueue.count
            guard room > 0 else { continue }
            let kids = copyChildren(el, attribute: kAXVisibleChildrenAttribute as CFString, maxCount: room)
                ?? copyChildren(el, attribute: kAXChildrenAttribute as CFString, maxCount: room)
            if let kids {
                for child in kids.prefix(room) {
                    if elementPid(child) == ownerPid {
                        probeQueue.append(child)
                    }
                }
            }
        }
        return webAreas
    }

    /// 4-state outcome for mouse-free `AXPress` activation:
    /// - `.notEligible`: control was not eligible or press was not attempted; safe to fall back to `CGEvent` click.
    /// - `.pressed`: `AXUIElementPerformAction(kAXPressAction)` returned `.success`.
    /// - `.uncertain`: `AXPress` was dispatched on a valid eligible control and returned `.cannotComplete`
    ///   (e.g. a modal dialog/sheet blocked the AX reply); caller MUST NOT fall back to a duplicate click.
    /// - `.drifted`: drift guard rejected the press because the control moved (> 4 pt) or
    ///   changed identity since the snapshot; caller MUST NOT fall back to a stale coordinate click.
    enum AXPressOutcome: Sendable, Equatable {
        case notEligible
        case pressed
        case uncertain
        case drifted
    }

    /// Rich result from `tryAXPressWithState` / `verifyAndPressRefWithState`, including
    /// whether the target control's AX state (`AXValue`/`AXSelected`/`AXExpanded`) changed
    /// across the press.
    struct AXPressResult: Sendable, Equatable {
        let outcome: AXPressOutcome
        let axStateChanged: Bool
    }

    struct ScannedControl: Sendable, Equatable {
        let role: String
        let axRole: String
        let name: String
        let frame: CGRect
        let normalizedX: Int
        let normalizedY: Int
        let normalizedW: Int
        let normalizedH: Int
        let layer: String?
        let dialogText: String?

        init(
            role: String,
            axRole: String,
            name: String,
            frame: CGRect,
            normalizedX: Int,
            normalizedY: Int,
            normalizedW: Int,
            normalizedH: Int,
            layer: String? = nil,
            dialogText: String? = nil
        ) {
            self.role = role
            self.axRole = axRole
            self.name = name
            self.frame = frame
            self.normalizedX = normalizedX
            self.normalizedY = normalizedY
            self.normalizedW = normalizedW
            self.normalizedH = normalizedH
            self.layer = layer
            self.dialogText = dialogText
        }
    }

    struct CompactControl: Sendable, Equatable, Hashable {
        let id: Int
        let label: String
        let role: String
        let x: Int
        let y: Int
        let w: Int
        let h: Int
        let layer: String?
        let dialogText: String?

        init(
            id: Int,
            label: String,
            role: String,
            x: Int,
            y: Int,
            w: Int,
            h: Int,
            layer: String? = nil,
            dialogText: String? = nil
        ) {
            self.id = id
            self.label = label
            self.role = role
            self.x = x
            self.y = y
            self.w = w
            self.h = h
            self.layer = layer
            self.dialogText = dialogText
        }
    }

    /// Privacy-scrubbed cursor deixis snapshot (normalized `0..1000` cursor position
    /// and element role/label under the cursor; NEVER reads `AXValue` or secure fields).
    struct CursorContext: Sendable, Equatable, Hashable {
        let x: Int
        let y: Int
        let role: String
        let label: String
    }

    struct AXControlsSnapshot: Sendable, Equatable {
        let app: String
        let controls: [CompactControl]
        let cursor: CursorContext?
        let digest: String
        let dialogText: String?
        let statsSummary: String

        init(
            app: String,
            controls: [CompactControl],
            cursor: CursorContext?,
            digest: String,
            dialogText: String? = nil,
            statsSummary: String = ""
        ) {
            self.app = app
            self.controls = controls
            self.cursor = cursor
            self.digest = digest
            self.dialogText = dialogText
            self.statsSummary = statsSummary
        }
    }

    /// Privacy-safe macOS Notification Center banner occlusion rect on the active
    /// display's normalized `0..1000` grid (NEVER carries message body, sender, or OTP text).
    struct NotificationBannerState: Sendable, Equatable {
        let present: Bool
        let sourceApp: String
        let x: Int
        let y: Int
        let w: Int
        let h: Int
    }

    private static let browserBundlePrefixes: [String] = [
        "com.apple.safari",
        "com.google.chrome",
        "org.chromium.",
        "company.thebrowser.browser",
        "com.brave.browser",
        "com.microsoft.edgemac",
        "org.mozilla.",
        "com.vivaldi.vivaldi",
        "com.operasoftware.opera",
        "app.zen-browser.",
        "com.kagi.kagimacOS",
    ]

    private static let browserTraversalRoles: Set<String> = [
        "AXWindow",
        "AXGroup",
        "AXSplitGroup",
        "AXTabGroup",
        "AXScrollArea",
        "AXSheet",
        "AXWebArea",
    ]

    private static let notificationCenterBundleId = "com.apple.notificationcenterui"

    private static let interactiveRoles: [String: String] = [
        "AXButton": "button",
        "AXLink": "link",
        "AXMenuItem": "menuitem",
        "AXMenuButton": "button",
        "AXPopUpButton": "button",
        "AXRadioButton": "radio",
        "AXCheckBox": "checkbox",
        "AXTab": "tab",
        "AXTabButton": "tab",
        "AXSwitch": "switch",
        "AXTextField": "textfield",
        "AXSearchField": "searchfield",
        "AXComboBox": "combobox",
        "AXSlider": "slider",
        "AXDisclosureTriangle": "button",
    ]

    private static let textFieldRoles: Set<String> = [
        "AXTextField",
        "AXSearchField",
        "AXComboBox",
    ]

    /// Native pressable controls eligible for mouse-free `AXPress` activation.
    /// Explicitly excludes text/search/combo inputs which require mouse focus.
    private static let axPressableRoles: Set<String> = [
        "AXButton",
        "AXCheckBox",
        "AXRadioButton",
        "AXTab",
        "AXTabButton",
        "AXSwitch",
        "AXPopUpButton",
        "AXLink",
        "AXDisclosureTriangle",
    ]

    private static var axPressDisabledByEnv: Bool {
        let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_AX_PRESS"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        return raw == "0" || raw == "false" || raw == "no"
    }

    private static let containerRoles: Set<String> = [
        "AXGroup",
        "AXToolbar",
        "AXWebArea",
        "AXScrollArea",
        "AXSplitGroup",
        "AXTabGroup",
        "AXRadioGroup",
        "AXSheet",
        "AXDialog",
        "AXApplicationDialog",
        "AXApplicationAlertDialog",
        "AXDrawer",
        "AXPopover",
        "AXList",
        "AXTable",
        "AXOutline",
        "AXRow",
        "AXCell",
        "AXGrid",
        "AXMenu",
        "AXMenuBar",
        "AXLayoutArea",
        "AXLayoutItem",
        "AXSection",
        "AXBrowser",
        "AXColumn",
    ]

    private static let dialogSubroles: Set<String> = [
        "AXDialog",
        "AXSystemDialog",
        "AXStandardAlert",
        "AXApplicationDialog",
        "AXApplicationAlertDialog",
    ]

    /// Maps an AX role/subrole to an overlay layer tag (`"menu"`, `"popover"`, `"sheet"`, `"dialog"`),
    /// or `nil` for regular window content.
    static func layerForAXRole(_ axRole: String, subrole: String?) -> String? {
        switch axRole {
        case "AXMenu":
            return "menu"
        case "AXPopover":
            return "popover"
        case "AXSheet":
            return "sheet"
        case "AXDialog", "AXApplicationDialog", "AXApplicationAlertDialog":
            return "dialog"
        default:
            if let subrole {
                if subrole == "AXSheet" { return "sheet" }
                if subrole == "AXPopover" { return "popover" }
                if dialogSubroles.contains(subrole) { return "dialog" }
            }
            return nil
        }
    }

    /// Priority ordering for overlay layers before regular window controls (lower = higher priority).
    static func layerPriority(_ layer: String?) -> Int {
        switch layer {
        case "menu": return 0
        case "popover": return 1
        case "sheet": return 2
        case "dialog": return 3
        case .some: return 4
        case nil: return 5
        }
    }

    /// Stable sort placing open menus/popovers/sheets/dialogs BEFORE regular window controls
    /// while preserving original BFS discovery order within the same layer.
    static func sortControlsOverlayFirst(_ controls: [ScannedControl]) -> [ScannedControl] {
        controls.enumerated()
            .sorted { lhs, rhs in
                let lp = layerPriority(lhs.element.layer)
                let rp = layerPriority(rhs.element.layer)
                if lp != rp { return lp < rp }
                return lhs.offset < rhs.offset
            }
            .map(\.element)
    }

    private static let controlSuffixes: [String] = [
        " button",
        " tab",
        " link",
        " icon",
        " toggle",
    ]

    // Pre-compiled thread-safe regexes for PII/secret scrubbing.
    private static let secretPrefixRegex: NSRegularExpression = {
        // swiftlint:disable:next force_try
        try! NSRegularExpression(
            pattern: #"\b(?:sk-|pk_|rk_|ak_|gh[pousr]_|github_pat_|xox[baprs]-|AIza[0-9A-Za-z_-]{10}|ya29\.|bearer\b|otp\b)"#,
            options: [.caseInsensitive]
        )
    }()

    private static let piiAndSecretRegex: NSRegularExpression = {
        // swiftlint:disable:next force_try
        try! NSRegularExpression(
            pattern: #"(?:@|://|www\.|\b(?:password|passcode|secret|token|api[ _-]?key|verification code)\b|[\w-]{26}|(?:\d[ -]?){6})"#,
            options: [.caseInsensitive]
        )
    }()

    private enum MatchTier: Int, Comparable {
        case word = 1
        case exactStripped = 2
        case exactFull = 3

        static func < (lhs: MatchTier, rhs: MatchTier) -> Bool {
            lhs.rawValue < rhs.rawValue
        }
    }

    private struct MatchHit {
        let tier: MatchTier
        let control: ScannedControl
    }

    private struct FocusedWindowContext {
        let ownerPid: pid_t
        let appElement: AXUIElement
        let window: AXUIElement
        let windowRect: CGRect
        let windowLayer: String?
    }

    private struct QueueEntry {
        let element: AXUIElement
        let layer: String?
        let dialogText: String?
    }

    private final class PressStateTracker: @unchecked Sendable {
        private let lock = NSLock()
        private var lastChanged: Bool = false

        func set(_ changed: Bool) {
            lock.lock()
            lastChanged = changed
            lock.unlock()
        }

        func get() -> Bool {
            lock.lock()
            let val = lastChanged
            lock.unlock()
            return val
        }
    }

    private static let pressStateTracker = PressStateTracker()

    /// Whether the most recent `AXPress` (`tryAXPress*` / `verifyAndPressRef*`) observed a
    /// live AX state change (`AXValue` / `AXSelected` / `AXExpanded`) on the pressed control.
    static var lastPressStateChanged: Bool {
        pressStateTracker.get()
    }

    private struct RetainedItem {
        let element: AXUIElement
        let control: ScannedControl
    }

    private final class SnapshotCache: @unchecked Sendable {
        enum ClaimResult {
            case allowed
            case alreadyPressed
            case drifted
        }

        private let lock = NSLock()
        private var ownerPid: pid_t = 0
        private var window: AXUIElement?
        private var windowRect: CGRect = .zero
        private var items: [RetainedItem] = []
        private var pressedControlKeys: Set<String> = []

        private static func controlKey(for control: ScannedControl) -> String {
            "\(control.role)|\(control.name)|\(control.normalizedX)|\(control.normalizedY)"
        }

        func store(
            ownerPid: pid_t,
            window: AXUIElement,
            windowRect: CGRect,
            items: [RetainedItem]
        ) {
            lock.lock()
            self.ownerPid = ownerPid
            self.window = window
            self.windowRect = windowRect
            self.items = items
            self.pressedControlKeys.removeAll(keepingCapacity: false)
            lock.unlock()
        }

        func clear() {
            lock.lock()
            ownerPid = 0
            window = nil
            windowRect = .zero
            items.removeAll(keepingCapacity: false)
            pressedControlKeys.removeAll(keepingCapacity: false)
            lock.unlock()
        }

        /// Enforces per-element repeat semantics AND 1-pt..4-pt drift verification
        /// when the target belongs to the most recently scanned window snapshot.
        /// - Returns `.drifted` ONLY when the control's live role, name, or center
        ///   genuinely drifted beyond `maxDriftPt`.
        /// - Returns `.alreadyPressed` when the exact same control key was already
        ///   pressed in this snapshot (sibling controls in the same window remain pressable).
        func claimPressIfMatchingSnapshot(
            ownerPid: pid_t,
            window: AXUIElement,
            element: AXUIElement,
            liveControl: ScannedControl,
            maxDriftPt: CGFloat = 4.0
        ) -> ClaimResult {
            lock.lock()
            defer { lock.unlock() }
            guard let savedWindow = self.window,
                  self.ownerPid == ownerPid,
                  CFEqual(savedWindow, window),
                  let savedItem = items.first(where: { CFEqual($0.element, element) })
            else {
                return .allowed
            }
            let dx = liveControl.frame.midX - savedItem.control.frame.midX
            let dy = liveControl.frame.midY - savedItem.control.frame.midY
            guard savedItem.control.axRole == liveControl.axRole,
                  savedItem.control.name == liveControl.name,
                  hypot(dx, dy) <= maxDriftPt
            else {
                // Drop the stale press snapshot immediately so the follow-up click
                // using fresh screenshot coordinates is not blocked by old bounds.
                self.ownerPid = 0
                self.window = nil
                self.items.removeAll()
                self.pressedControlKeys.removeAll()
                return .drifted
            }
            let key = Self.controlKey(for: savedItem.control)
            guard !pressedControlKeys.contains(key) else {
                return .alreadyPressed
            }
            pressedControlKeys.insert(key)
            return .allowed
        }
    }

    private final class RefSnapshotCache: @unchecked Sendable {
        private let lock = NSLock()
        private var ownerPid: pid_t = 0
        private var window: AXUIElement?
        private var byRefId: [Int: RetainedItem] = [:]

        func store(ownerPid: pid_t, window: AXUIElement, items: [RetainedItem]) {
            lock.lock()
            self.ownerPid = ownerPid
            self.window = window
            var map: [Int: RetainedItem] = [:]
            map.reserveCapacity(items.count)
            for (idx, item) in items.enumerated() {
                map[idx + 1] = item
            }
            self.byRefId = map
            lock.unlock()
        }

        func clear() {
            lock.lock()
            ownerPid = 0
            window = nil
            byRefId.removeAll(keepingCapacity: false)
            lock.unlock()
        }

        func lookup(
            refId: Int,
            ownerPid: pid_t,
            window: AXUIElement
        ) -> RetainedItem? {
            lock.lock()
            defer { lock.unlock() }
            guard let savedWin = self.window,
                  self.ownerPid == ownerPid,
                  CFEqual(savedWin, window)
            else {
                return nil
            }
            return byRefId[refId]
        }

        func verifyNoDriftIfTracked(
            ownerPid: pid_t,
            window: AXUIElement,
            element: AXUIElement,
            liveControl: ScannedControl,
            maxDriftPt: CGFloat
        ) -> Bool {
            lock.lock()
            defer { lock.unlock() }
            guard let savedWin = self.window,
                  self.ownerPid == ownerPid,
                  CFEqual(savedWin, window),
                  let savedItem = byRefId.values.first(where: { CFEqual($0.element, element) })
            else {
                return true
            }
            let dx = liveControl.frame.midX - savedItem.control.frame.midX
            let dy = liveControl.frame.midY - savedItem.control.frame.midY
            return savedItem.control.axRole == liveControl.axRole
                && savedItem.control.name == liveControl.name
                && hypot(dx, dy) <= maxDriftPt
        }
    }

    private static let snapshotCache = SnapshotCache()
    private static let refSnapshotCache = RefSnapshotCache()

    // MARK: - Public API

    /// Scrubs PII, emails, URLs, secret keywords, opaque tokens, API key prefixes,
    /// control/format characters, and long digit runs (>= 6 digits) from an AX label.
    /// Returns an empty string if the label is rejected or blank.
    static func cleanName(_ raw: String) -> String {
        guard !raw.isEmpty, raw.count <= maxLabelLength else { return "" }
        for scalar in raw.unicodeScalars {
            let category = scalar.properties.generalCategory
            if category == .control || category == .format {
                return ""
            }
        }
        let fullRange = NSRange(raw.startIndex..<raw.endIndex, in: raw)
        if secretPrefixRegex.firstMatch(in: raw, options: [], range: fullRange) != nil {
            return ""
        }
        if piiAndSecretRegex.firstMatch(in: raw, options: [], range: fullRange) != nil {
            return ""
        }
        let collapsed = raw
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .components(separatedBy: .whitespacesAndNewlines)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
        return collapsed
    }

    /// Scrubs and concatenates static text fragments from an enclosing `AXSheet`/`AXDialog`
    /// into a single PII-safe string capped at `maxLength` (default `200` chars).
    /// Fragments containing control chars, emails, URLs, secret prefixes, tokens, or
    /// `>= 6` digit runs are dropped completely.
    static func cleanDialogText(
        _ fragments: [String],
        maxLength: Int = maxDialogTextLength
    ) -> String? {
        guard maxLength > 0, !fragments.isEmpty else { return nil }
        var kept: [String] = []
        var totalLen = 0
        for raw in fragments {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { continue }
            var hasDisallowedScalar = false
            for scalar in trimmed.unicodeScalars {
                let category = scalar.properties.generalCategory
                if (category == .control && scalar != "\n" && scalar != "\t" && scalar != "\r")
                    || category == .format
                {
                    hasDisallowedScalar = true
                    break
                }
            }
            if hasDisallowedScalar { continue }
            let fullRange = NSRange(trimmed.startIndex..<trimmed.endIndex, in: trimmed)
            if secretPrefixRegex.firstMatch(in: trimmed, options: [], range: fullRange) != nil {
                continue
            }
            if piiAndSecretRegex.firstMatch(in: trimmed, options: [], range: fullRange) != nil {
                continue
            }
            let collapsed = trimmed
                .components(separatedBy: .whitespacesAndNewlines)
                .filter { !$0.isEmpty }
                .joined(separator: " ")
            guard !collapsed.isEmpty else { continue }
            if kept.contains(collapsed) { continue }
            let sepLen = kept.isEmpty ? 0 : 3 // " — "
            if totalLen + sepLen >= maxLength { break }
            let remaining = maxLength - totalLen - sepLen
            if collapsed.count <= remaining {
                kept.append(collapsed)
                totalLen += sepLen + collapsed.count
            } else {
                kept.append(String(collapsed.prefix(remaining)))
                totalLen = maxLength
                break
            }
        }
        guard !kept.isEmpty else { return nil }
        return kept.joined(separator: " — ")
    }

    /// Scans the frontmost application's focused/main window (plus open menus, popovers,
    /// sheets, and dialogs FIRST) off the main thread and returns visible, Z-order-verified,
    /// secret-scrubbed interactive controls mapped onto `displayId`/`captureRegion`'s
    /// normalized `0..1000` grid.
    static func scanForegroundControls(
        displayId: CGDirectDisplayID? = nil,
        limit: Int = maxControls,
        captureRegion: CGRect? = nil
    ) -> [ScannedControl] {
        guard let result = scanForegroundInternal(
            displayId: displayId,
            limit: min(max(1, limit), maxControls),
            updatePressCache: true,
            captureRegion: captureRegion
        ) else {
            return []
        }
        return result.controls
    }

    /// Scans up to `maxSnapshotControls` (32) visible interactive controls on the
    /// frontmost app's open overlays (menus/popovers/sheets/dialogs FIRST) and focused/main
    /// window, and computes a deterministic SHA-256 digest for delta-triggered host sync.
    /// - Returns `nil` when Accessibility is unavailable or our own ComputerUse app is
    ///   briefly frontmost (preserving the target app's cached controls).
    /// - Returns an empty snapshot (`app: "", controls: []`) when a denylisted app is
    ///   frontmost so stale controls are cleared on the server.
    static func scanForegroundSnapshot(
        displayId: CGDirectDisplayID? = nil,
        limit: Int = maxSnapshotControls,
        captureRegion: CGRect? = nil
    ) -> AXControlsSnapshot? {
        guard AXIsProcessTrusted() else { return nil }
        let boundedLimit = min(max(1, limit), maxSnapshotControls)
        guard let result = scanForegroundInternal(
            displayId: displayId,
            limit: boundedLimit,
            updatePressCache: false,
            captureRegion: captureRegion
        ) else {
            return nil
        }
        if result.isDenylisted {
            return AXControlsSnapshot(
                app: "",
                controls: [],
                cursor: nil,
                digest: computeSnapshotDigest(app: "", controls: [], cursor: nil, dialogText: nil),
                dialogText: nil
            )
        }
        let compact: [CompactControl] = result.controls.prefix(boundedLimit).enumerated().map { idx, c in
            CompactControl(
                id: idx + 1,
                label: c.name,
                role: c.role,
                x: c.normalizedX,
                y: c.normalizedY,
                w: c.normalizedW,
                h: c.normalizedH,
                layer: c.layer,
                dialogText: c.dialogText
            )
        }
        let cursor = inspectCursorContext(displayId: displayId, captureRegion: captureRegion)
        let digest = computeSnapshotDigest(
            app: result.appName,
            controls: compact,
            cursor: cursor,
            dialogText: result.dialogText
        )
        return AXControlsSnapshot(
            app: result.appName,
            controls: compact,
            cursor: cursor,
            digest: digest,
            dialogText: result.dialogText,
            statsSummary: result.statsSummary
        )
    }

    /// Inspects the element currently under the physical mouse pointer on `displayId`
    /// (or `captureRegion` when single-app private capture is active) for cursor deixis
    /// (`"this"`/`"that"`/`"here"`). Uses a scoped `0.04 s` timeout on individual element
    /// refs (NEVER `systemWide`), skips own PID / denylisted apps / secure password fields,
    /// NEVER reads `AXValue`, and scrubs labels via `cleanName`.
    static func inspectCursorContext(
        displayId: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> CursorContext? {
        guard AXIsProcessTrusted() else { return nil }
        guard let loc = CGEvent(source: nil)?.location,
              loc.x.isFinite, loc.y.isFinite
        else {
            return nil
        }
        let coordBounds = DisplayGeometry.effectiveBounds(displayID: displayId, captureRegion: captureRegion)
        guard coordBounds.width > 0, coordBounds.height > 0,
              coordBounds.contains(loc)
        else {
            return nil
        }
        guard let (cx, cy) = DisplayGeometry.cgPointToNormalized1000(
            loc,
            displayID: displayId,
            captureRegion: captureRegion
        ) else {
            return nil
        }

        guard let cursorPid = resolveTopmostWindowPid(at: loc),
              cursorPid > 0,
              cursorPid != ProcessInfo.processInfo.processIdentifier
        else {
            return CursorContext(x: cx, y: cy, role: "", label: "")
        }
        if isDenylisted(pid: cursorPid) {
            return nil
        }
        let cursorApp = AXUIElementCreateApplication(cursorPid)
        guard AXUIElementSetMessagingTimeout(cursorApp, hitTestTimeoutSeconds) == .success else {
            return CursorContext(x: cx, y: cy, role: "", label: "")
        }
        var hitRef: AXUIElement?
        guard AXUIElementCopyElementAtPosition(cursorApp, Float(loc.x), Float(loc.y), &hitRef) == .success,
              let hit = hitRef
        else {
            return CursorContext(x: cx, y: cy, role: "", label: "")
        }

        let pid = elementPid(hit)
        if pid <= 0 || pid == ProcessInfo.processInfo.processIdentifier {
            return nil
        }
        if isDenylisted(pid: pid) {
            return nil
        }
        guard AXUIElementSetMessagingTimeout(hit, perElementTimeoutSeconds) == .success else {
            return CursorContext(x: cx, y: cy, role: "", label: "")
        }

        let attrs: [CFString] = [
            kAXRoleAttribute as CFString,
            kAXSubroleAttribute as CFString,
            kAXTitleAttribute as CFString,
            kAXDescriptionAttribute as CFString,
            kAXParentAttribute as CFString,
        ]
        var valuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(hit, attrs as CFArray, [], &valuesRef) == .success,
              let values = valuesRef
        else {
            return CursorContext(x: cx, y: cy, role: "", label: "")
        }

        var axRole = cfString(cfArrayElement(values, at: 0)) ?? ""
        var subrole = cfString(cfArrayElement(values, at: 1))
        if axRole == "AXSecureTextField" || subrole == "AXSecureTextField" {
            return CursorContext(x: cx, y: cy, role: "", label: "")
        }

        var rawLabel = cfString(cfArrayElement(values, at: 2))
            ?? cfString(cfArrayElement(values, at: 3))
            ?? ""

        // Step up one level from inner caption/icon to its parent interactive control.
        if (axRole == "AXStaticText" || axRole == "AXImage"),
           let parent = cfAXElement(cfArrayElement(values, at: 4)),
           elementPid(parent) == pid,
           AXUIElementSetMessagingTimeout(parent, perElementTimeoutSeconds) == .success
        {
            let pAttrs: [CFString] = [
                kAXRoleAttribute as CFString,
                kAXSubroleAttribute as CFString,
                kAXTitleAttribute as CFString,
                kAXDescriptionAttribute as CFString,
            ]
            var pValuesRef: CFArray?
            if AXUIElementCopyMultipleAttributeValues(parent, pAttrs as CFArray, [], &pValuesRef) == .success,
               let pValues = pValuesRef
            {
                let pRole = cfString(cfArrayElement(pValues, at: 0)) ?? ""
                let pSubrole = cfString(cfArrayElement(pValues, at: 1))
                if pRole == "AXSecureTextField" || pSubrole == "AXSecureTextField" {
                    return CursorContext(x: cx, y: cy, role: "", label: "")
                }
                if interactiveRoles[pRole] != nil {
                    axRole = pRole
                    subrole = pSubrole
                    let pLabel = cfString(cfArrayElement(pValues, at: 2))
                        ?? cfString(cfArrayElement(pValues, at: 3))
                        ?? ""
                    if !pLabel.isEmpty {
                        rawLabel = pLabel
                    }
                }
            }
        }

        let canonicalRole: String
        if subrole == "AXSwitch" {
            canonicalRole = "switch"
        } else if subrole == "AXTabButton" {
            canonicalRole = "tab"
        } else if let mapped = interactiveRoles[axRole] {
            canonicalRole = mapped
        } else if axRole.hasPrefix("AX"), axRole.count > 2 {
            let stripped = String(axRole.dropFirst(2)).lowercased()
            canonicalRole = stripped.count <= 24 ? stripped : ""
        } else {
            canonicalRole = ""
        }

        let cleanLabel = cleanName(rawLabel)
        return CursorContext(x: cx, y: cy, role: canonicalRole, label: cleanLabel)
    }

    private final class ScanRejectStats {
        var queued: Int = 0
        var visited: Int = 0
        var rejectedRole: Int = 0
        var rejectedWin: Int = 0
        var rejectedBounds: Int = 0
        var rejectedLabel: Int = 0
        var rejectedHit: Int = 0
        var sampleTopApp: String = ""
    }

    private struct ScanInternalResult {
        let appName: String
        let isDenylisted: Bool
        let controls: [ScannedControl]
        let dialogText: String?
        let statsSummary: String
    }

    private static func scanForegroundInternal(
        displayId: CGDirectDisplayID?,
        limit: Int,
        updatePressCache: Bool,
        captureRegion: CGRect? = nil
    ) -> ScanInternalResult? {
        guard AXIsProcessTrusted() else { return nil }
        let deadline = ProcessInfo.processInfo.systemUptime + wallClockBudgetSeconds
        let systemWide = AXUIElementCreateSystemWide()
        let coordBounds = DisplayGeometry.effectiveBounds(displayID: displayId, captureRegion: captureRegion)
        guard coordBounds.width > 0, coordBounds.height > 0 else { return nil }

        guard let active = resolveFocusedWindow(systemWide: systemWide, deadline: deadline) else {
            return nil
        }

        // Refuse scanning denylisted sensitive applications.
        if isDenylisted(pid: active.ownerPid) {
            snapshotCache.clear()
            refSnapshotCache.clear()
            return ScanInternalResult(appName: "", isDenylisted: true, controls: [], dialogText: nil, statsSummary: "denylisted")
        }

        // Unlock Chromium/Electron AXWebArea trees once per PID (never for denylisted apps).
        ensureEnhancedAccessibilityEnabled(pid: active.ownerPid)

        let stats = ScanRejectStats()
        var queue: [QueueEntry] = []
        queue.reserveCapacity(maxQueueSize)
        var retainedItems: [RetainedItem] = []
        retainedItems.reserveCapacity(min(maxControls, max(32, limit)))
        var topDialogText: String?

        func appendIfRoom(_ element: AXUIElement, layer: String?, dialogText: String?) {
            guard queue.count < maxQueueSize else { return }
            if queue.contains(where: { CFEqual($0.element, element) }) { return }
            queue.append(QueueEntry(element: element, layer: layer, dialogText: dialogText))
        }

        func enqueueChildren(of parent: AXUIElement, layer: String?, dialogText: String?) {
            let room = maxQueueSize - queue.count
            guard room > 0, ProcessInfo.processInfo.systemUptime < deadline - bfsReserveSeconds else {
                return
            }
            let list = copyChildren(parent, attribute: kAXVisibleChildrenAttribute as CFString, maxCount: room)
                ?? copyChildren(parent, attribute: kAXChildrenAttribute as CFString, maxCount: room)
            if let list {
                for child in list.prefix(room) {
                    appendIfRoom(child, layer: layer, dialogText: dialogText)
                }
            }
        }

        // Seed BFS FIRST from open app-level and window-level menus, popovers, sheets, and dialogs
        // so transient overlays are always discovered and prioritized ahead of background chrome.
        let overlayRoots = discoverOverlayRoots(active: active, deadline: deadline)
        for root in overlayRoots {
            var rootDialogText: String? = nil
            if root.layer == "sheet" || root.layer == "dialog" {
                rootDialogText = extractDialogText(
                    from: root.element,
                    ownerPid: active.ownerPid,
                    deadline: deadline
                )
                if topDialogText == nil, let dt = rootDialogText {
                    topDialogText = dt
                }
            }
            enqueueChildren(of: root.element, layer: root.layer, dialogText: rootDialogText)
        }

        // If the active focused window itself is a dialog/sheet, capture its dialog text too.
        var activeWindowDialogText: String? = nil
        if active.windowLayer == "sheet" || active.windowLayer == "dialog" {
            activeWindowDialogText = extractDialogText(
                from: active.window,
                ownerPid: active.ownerPid,
                deadline: deadline
            )
            if topDialogText == nil, let dt = activeWindowDialogText {
                topDialogText = dt
            }
        }
        // Seed active AXWebArea visible children ahead of browser toolbar/tab chrome
        // so real web links, headlines, buttons, and inputs aren't crowded out.
        let webAreas = discoverWebAreaRoots(
            window: active.window,
            ownerPid: active.ownerPid,
            deadline: deadline
        )
        for webArea in webAreas {
            enqueueChildren(of: webArea, layer: active.windowLayer, dialogText: activeWindowDialogText)
        }
        enqueueChildren(of: active.window, layer: active.windowLayer, dialogText: activeWindowDialogText)

        // Snapshot on-screen windows (layers >= 0) ONCE for app-scoped Z-order hit tests.
        let onScreenWindows = snapshotOnScreenWindows()

        // Collect up to `maxControls` (128) before applying overlay-first priority sort and `limit` cap.
        let scanCap = max(limit, min(maxControls, 96))
        var index = 0
        while index < queue.count {
            if retainedItems.count >= scanCap
                || ProcessInfo.processInfo.systemUptime >= deadline - bfsReserveSeconds
            {
                break
            }
            let entry = queue[index]
            index += 1
            stats.visited += 1

            guard let control = inspectElement(
                entry.element,
                context: active,
                systemWide: systemWide,
                displayBounds: coordBounds,
                deadline: deadline,
                inheritedLayer: entry.layer,
                inheritedDialogText: entry.dialogText,
                onDialogTextDiscovered: { discovered in
                    if topDialogText == nil {
                        topDialogText = discovered
                    }
                },
                enqueue: enqueueChildren,
                windows: onScreenWindows,
                stats: stats
            ) else {
                continue
            }

            if retainedItems.contains(where: { CFEqual($0.element, entry.element) }) {
                continue
            }
            retainedItems.append(RetainedItem(element: entry.element, control: control))
        }

        // Give focus verification its own short 60 ms deadline so a BFS iteration
        // that finished a few milliseconds past `deadline` never discards all scanned controls!
        let verifyDeadline = ProcessInfo.processInfo.systemUptime + 0.060
        guard isStillFocused(active, systemWide: systemWide, deadline: verifyDeadline)
        else {
            if updatePressCache {
                snapshotCache.clear()
            }
            return nil
        }

        // Stable overlay-first ordering (menu > popover > sheet > dialog > window) BEFORE the 32-item cap.
        let sortedRetained: [RetainedItem] = retainedItems.enumerated()
            .sorted { lhs, rhs in
                let lp = layerPriority(lhs.element.control.layer)
                let rp = layerPriority(rhs.element.control.layer)
                if lp != rp { return lp < rp }
                return lhs.offset < rhs.offset
            }
            .prefix(limit)
            .map(\.element)

        if updatePressCache {
            snapshotCache.store(
                ownerPid: active.ownerPid,
                window: active.window,
                windowRect: active.windowRect,
                items: sortedRetained
            )
        } else {
            refSnapshotCache.store(
                ownerPid: active.ownerPid,
                window: active.window,
                items: sortedRetained
            )
        }
        stats.queued = queue.count
        let statsSummary = "q=\(stats.queued) vis=\(stats.visited) role=\(stats.rejectedRole) win=\(stats.rejectedWin) bnd=\(stats.rejectedBounds) lbl=\(stats.rejectedLabel) hit=\(stats.rejectedHit)\(stats.sampleTopApp.isEmpty ? "" : " top=\(stats.sampleTopApp)")"
        let appName = resolvedAppName(for: active.ownerPid)
        return ScanInternalResult(
            appName: appName,
            isDenylisted: false,
            controls: sortedRetained.map(\.control),
            dialogText: topDialogText,
            statsSummary: statsSummary
        )
    }

    private struct OverlayRoot {
        let element: AXUIElement
        let layer: String
    }

    /// Discovers open app-level and window-level `AXMenu`, `AXPopover`, `AXSheet`, and `AXDialog`
    /// roots on the frontmost app using scoped `0.04 s` per-element timeouts (NEVER `systemWide`).
    private static func discoverOverlayRoots(
        active: FocusedWindowContext,
        deadline: TimeInterval
    ) -> [OverlayRoot] {
        guard ProcessInfo.processInfo.systemUptime < deadline - bfsReserveSeconds else {
            return []
        }
        var roots: [OverlayRoot] = []

        func consider(_ candidate: AXUIElement, forcedLayer: String? = nil) {
            guard ProcessInfo.processInfo.systemUptime < deadline - bfsReserveSeconds else { return }
            guard !CFEqual(candidate, active.window) else { return }
            guard elementPid(candidate) == active.ownerPid,
                  AXUIElementSetMessagingTimeout(candidate, perElementTimeoutSeconds) == .success
            else {
                return
            }
            if roots.contains(where: { CFEqual($0.element, candidate) }) { return }
            let attrs: [CFString] = [
                kAXRoleAttribute as CFString,
                kAXSubroleAttribute as CFString,
                kAXHiddenAttribute as CFString,
                kAXMinimizedAttribute as CFString,
            ]
            var valuesRef: CFArray?
            guard AXUIElementCopyMultipleAttributeValues(candidate, attrs as CFArray, [], &valuesRef) == .success,
                  let values = valuesRef,
                  cfBool(cfArrayElement(values, at: 2)) != true,
                  cfBool(cfArrayElement(values, at: 3)) != true
            else {
                return
            }
            if let forcedLayer {
                roots.append(OverlayRoot(element: candidate, layer: forcedLayer))
                return
            }
            guard let role = cfString(cfArrayElement(values, at: 0)) else { return }
            let subrole = cfString(cfArrayElement(values, at: 1))
            if let layer = layerForAXRole(role, subrole: subrole) {
                roots.append(OverlayRoot(element: candidate, layer: layer))
            }
        }

        // 1. Direct sheets attached to the focused window (`AXSheets`).
        if let sheets = copyChildren(active.window, attribute: "AXSheets" as CFString, maxCount: 4) {
            for sheet in sheets {
                consider(sheet, forcedLayer: "sheet")
            }
        }

        // 2. Direct overlay children of the app (open menus, popovers, sheets, floating dialogs).
        if let appChildren = copyChildren(active.appElement, attribute: kAXChildrenAttribute as CFString, maxCount: 24) {
            for child in appChildren {
                consider(child)
            }
        }

        // 3. App windows that are sheets, popovers, or dialogs (e.g. alert panels).
        if let appWindows = copyChildren(active.appElement, attribute: kAXWindowsAttribute as CFString, maxCount: 8) {
            for win in appWindows {
                consider(win)
            }
        }

        // 4. Direct overlay children of the active window (popovers/sheets/dialogs not listed in AXSheets).
        if let winChildren = copyChildren(active.window, attribute: kAXVisibleChildrenAttribute as CFString, maxCount: 16)
            ?? copyChildren(active.window, attribute: kAXChildrenAttribute as CFString, maxCount: 16)
        {
            for child in winChildren {
                consider(child)
            }
        }

        // Sort discovered overlay roots by layer priority: menu > popover > sheet > dialog.
        return roots.enumerated()
            .sorted { lhs, rhs in
                let lp = layerPriority(lhs.element.layer)
                let rp = layerPriority(rhs.element.layer)
                if lp != rp { return lp < rp }
                return lhs.offset < rhs.offset
            }
            .map(\.element)
    }

    /// Extracts capped (`<= 200` chars), PII-scrubbed static text from an enclosing
    /// `AXSheet`/`AXDialog`/`AXApplicationDialog`/`AXApplicationAlertDialog`.
    /// STRICT PRIVACY: ONLY reads `AXStaticText`; NEVER inspects or descends into
    /// `AXSecureTextField`, `AXTextField`, `AXTextArea`, `AXSearchField`, or `AXComboBox`.
    private static func extractDialogText(
        from root: AXUIElement,
        ownerPid: pid_t,
        deadline: TimeInterval
    ) -> String? {
        var queue: [AXUIElement] = [root]
        queue.reserveCapacity(maxDialogTextNodes)
        var fragments: [String] = []
        var idx = 0

        while idx < queue.count,
              fragments.count < 8,
              ProcessInfo.processInfo.systemUptime < deadline - bfsReserveSeconds
        {
            let node = queue[idx]
            idx += 1
            guard elementPid(node) == ownerPid,
                  AXUIElementSetMessagingTimeout(node, perElementTimeoutSeconds) == .success
            else {
                continue
            }
            let attrs: [CFString] = [
                kAXRoleAttribute as CFString,
                kAXSubroleAttribute as CFString,
                kAXHiddenAttribute as CFString,
            ]
            var valsRef: CFArray?
            guard AXUIElementCopyMultipleAttributeValues(node, attrs as CFArray, [], &valsRef) == .success,
                  let vals = valsRef,
                  let role = cfString(cfArrayElement(vals, at: 0))
            else {
                continue
            }
            let subrole = cfString(cfArrayElement(vals, at: 1))
            if cfBool(cfArrayElement(vals, at: 2)) == true { continue }

            // Strictly skip secure/editable text fields — never read their value or descend.
            if role == "AXSecureTextField"
                || subrole == "AXSecureTextField"
                || textFieldRoles.contains(role)
                || role == "AXTextArea"
            {
                continue
            }

            if role == "AXStaticText" {
                let textAttrs: [CFString] = [
                    kAXValueAttribute as CFString,
                    kAXTitleAttribute as CFString,
                    kAXDescriptionAttribute as CFString,
                ]
                var tRef: CFArray?
                if AXUIElementCopyMultipleAttributeValues(node, textAttrs as CFArray, [], &tRef) == .success,
                   let tVals = tRef
                {
                    let raw = cfString(cfArrayElement(tVals, at: 0))
                        ?? cfString(cfArrayElement(tVals, at: 1))
                        ?? cfString(cfArrayElement(tVals, at: 2))
                    if let raw, !raw.isEmpty {
                        fragments.append(raw)
                    }
                }
                continue
            }

            if role == "AXWindow" || containerRoles.contains(role) || layerForAXRole(role, subrole: subrole) != nil {
                let room = maxDialogTextNodes - queue.count
                if room > 0,
                   let children = copyChildren(node, attribute: kAXVisibleChildrenAttribute as CFString, maxCount: room)
                    ?? copyChildren(node, attribute: kAXChildrenAttribute as CFString, maxCount: room)
                {
                    queue.append(contentsOf: children.prefix(room))
                }
            }
        }

        return cleanDialogText(fragments, maxLength: maxDialogTextLength)
    }

    private static func resolvedAppName(for pid: pid_t) -> String {
        let app = NSRunningApplication(processIdentifier: pid)
        let raw = app?.localizedName ?? app?.bundleIdentifier ?? ""
        let filtered = raw.unicodeScalars.filter { scalar in
            let cat = scalar.properties.generalCategory
            return cat != .control && cat != .format
        }
        let cleaned = String(String.UnicodeScalarView(filtered))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        if cleaned.count > 64 {
            return String(cleaned.prefix(64))
        }
        return cleaned
    }

    private static func computeSnapshotDigest(
        app: String,
        controls: [CompactControl],
        cursor: CursorContext?,
        dialogText: String? = nil
    ) -> String {
        var canonical = app
        canonical.append("\n")
        if let dialogText, !dialogText.isEmpty {
            canonical.append("dialog|")
            canonical.append(dialogText)
            canonical.append("\n")
        }
        for c in controls {
            canonical.append("\(c.id)|")
            canonical.append(c.role)
            canonical.append("|")
            canonical.append(c.label)
            canonical.append("|")
            canonical.append("\(c.x),\(c.y),\(c.w),\(c.h)")
            if let layer = c.layer, !layer.isEmpty {
                canonical.append("|L:")
                canonical.append(layer)
            }
            canonical.append("\n")
        }
        if let cursor {
            // Quantize cursor position by 20 units so micro-jitter doesn't spam snapshots
            // while moving across controls updates deixis context immediately.
            canonical.append("cursor|\(cursor.x / 20),\(cursor.y / 20)|\(cursor.role)|\(cursor.label)\n")
        }
        let digest = SHA256.hash(data: Data(canonical.utf8))
        return digest.map { String(format: "%02x", $0) }.joined()
    }

    /// Locates an interactive control matching `query` in the frontmost app's
    /// focused/main window (and open overlays). Returns an unambiguous `TextSnapResult`
    /// (`found: true`) on a unique best-tier hit, a `TextSnapResult` with `found: false`
    /// and `2..6` disambiguation `candidates` when ambiguous, or `nil` when no match exists.
    static func locateControl(
        query: String,
        displayId: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> TextSnapResult? {
        let baseQuery = normalizeText(query)
        guard !baseQuery.isEmpty else { return nil }
        let withoutLeadingThe = stripLeadingThe(baseQuery)
        guard !withoutLeadingThe.isEmpty else { return nil }
        let strippedQuery = stripTrailingControlSuffix(withoutLeadingThe)

        let startTime = ProcessInfo.processInfo.systemUptime
        let controls = scanForegroundControls(displayId: displayId, captureRegion: captureRegion)
        guard !controls.isEmpty else { return nil }

        var hits: [MatchHit] = []
        for control in controls {
            let controlNameLower = normalizeText(control.name)
            guard !controlNameLower.isEmpty else { continue }
            let roleQualified = "\(controlNameLower) \(control.role)"

            if controlNameLower == withoutLeadingThe || roleQualified == withoutLeadingThe {
                hits.append(MatchHit(tier: .exactFull, control: control))
                continue
            }
            if !strippedQuery.isEmpty,
               strippedQuery != withoutLeadingThe,
               controlNameLower == strippedQuery
            {
                hits.append(MatchHit(tier: .exactStripped, control: control))
                continue
            }
            let wordNeedle = !strippedQuery.isEmpty ? strippedQuery : withoutLeadingThe
            if wordNeedle.count >= 2, containsWholeWord(wordNeedle, in: controlNameLower) {
                hits.append(MatchHit(tier: .word, control: control))
            }
        }

        guard let bestTier = hits.map(\.tier).max() else {
            return nil
        }
        let bestHits = hits.filter { $0.tier == bestTier }
        let latencyMs = (ProcessInfo.processInfo.systemUptime - startTime) * 1000.0

        if bestHits.count > 1 {
            guard bestHits.count <= 6 else { return nil }
            let mapped = bestHits.map { hit in
                TextSnapCandidate(
                    x: hit.control.normalizedX,
                    y: hit.control.normalizedY,
                    matchedText: hit.control.name,
                    confidence: 1.0,
                    quadrant: quadrantLabel(x: hit.control.normalizedX, y: hit.control.normalizedY)
                )
            }.sorted { ($0.y, $0.x) < ($1.y, $1.x) }
            return TextSnapResult(
                found: false,
                x: 0,
                y: 0,
                matchedText: "",
                confidence: 0,
                latencyMs: latencyMs,
                candidates: mapped
            )
        }

        guard let winner = bestHits.first else { return nil }
        return TextSnapResult(
            found: true,
            x: winner.control.normalizedX,
            y: winner.control.normalizedY,
            matchedText: winner.control.name,
            confidence: 1.0,
            latencyMs: latencyMs
        )
    }

    /// Safe one-shot mouse-free `AXPress` activation for a Z-order-verified native
    /// pressable control (`AXButton`, `AXCheckBox`, `AXRadioButton`, `AXTab`,
    /// `AXTabButton`, `AXSwitch`, `AXPopUpButton`, `AXLink`, `AXDisclosureTriangle`)
    /// at normalized `0..1000` coordinates on `displayId` (or `captureRegion`).
    /// Raises ONLY the single target element's messaging timeout to `0.25 s` right
    /// before `AXUIElementPerformAction` (NEVER mutating `systemWide`), diffs
    /// `(kAXValueAttribute, kAXSelectedAttribute, kAXExpandedAttribute)` across the
    /// press for `ax_state_changed`, and returns 4-state `AXPressOutcome`.
    @discardableResult
    static func tryAXPress(
        atNormalizedX x: Double,
        y: Double,
        displayId: CGDirectDisplayID? = nil,
        coordScale: Double = 1000.0,
        captureRegion: CGRect? = nil
    ) -> AXPressOutcome {
        tryAXPressWithState(
            atNormalizedX: x,
            y: y,
            displayId: displayId,
            coordScale: coordScale,
            captureRegion: captureRegion
        ).outcome
    }

    /// Rich `AXPress` variant returning both 4-state `AXPressOutcome` and `axStateChanged`
    /// (diff of `AXValue`, `AXSelected`, `AXExpanded` before/after `AXPress` on pressable controls).
    static func tryAXPressWithState(
        atNormalizedX x: Double,
        y: Double,
        displayId: CGDirectDisplayID? = nil,
        coordScale: Double = 1000.0,
        captureRegion: CGRect? = nil
    ) -> AXPressResult {
        pressStateTracker.set(false)
        guard !axPressDisabledByEnv, AXIsProcessTrusted(), coordScale > 0 else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        let deadline = ProcessInfo.processInfo.systemUptime + wallClockBudgetSeconds
        let systemWide = AXUIElementCreateSystemWide()
        let coordBounds = DisplayGeometry.effectiveBounds(displayID: displayId, captureRegion: captureRegion)
        guard coordBounds.width > 0, coordBounds.height > 0 else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }

        let cgPoint = DisplayGeometry.normalizedToCGPoint(
            normalizedX: x / coordScale,
            normalizedY: y / coordScale,
            displayID: displayId,
            captureRegion: captureRegion
        )

        guard let active = resolveFocusedWindow(systemWide: systemWide, deadline: deadline) else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        guard !isDenylisted(pid: active.ownerPid) else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        guard coordBounds.contains(cgPoint) else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }

        // App-scoped Z-order hit test at the target coordinate (layers >= 0, 0.06 s timeout;
        // never calls AXUIElementCopyElementAtPosition on AXUIElementCreateSystemWide()).
        let onScreenWindows = snapshotOnScreenWindows()
        guard let hitPid = resolveTopmostWindowPid(at: cgPoint, in: onScreenWindows),
              hitPid == active.ownerPid
        else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        let hitApp = AXUIElementCreateApplication(hitPid)
        guard AXUIElementSetMessagingTimeout(hitApp, hitTestTimeoutSeconds) == .success else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        var hitRef: AXUIElement?
        guard AXUIElementCopyElementAtPosition(
            hitApp,
            Float(cgPoint.x),
            Float(cgPoint.y),
            &hitRef
        ) == .success,
              let hit = hitRef,
              elementPid(hit) == active.ownerPid,
              AXUIElementSetMessagingTimeout(hit, perElementTimeoutSeconds) == .success
        else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }

        // Resolve inner caption/icon (AXStaticText / AXImage) one level up to its parent control.
        let targetElement: AXUIElement
        let hitRole = copyStringAttribute(hit, kAXRoleAttribute as CFString)
        if hitRole == "AXStaticText" || hitRole == "AXImage" {
            var parentRef: CFTypeRef?
            guard AXUIElementCopyAttributeValue(hit, kAXParentAttribute as CFString, &parentRef) == .success,
                  let parent = cfAXElement(parentRef),
                  elementPid(parent) == active.ownerPid,
                  AXUIElementSetMessagingTimeout(parent, perElementTimeoutSeconds) == .success
            else {
                return AXPressResult(outcome: .notEligible, axStateChanged: false)
            }
            targetElement = parent
        } else {
            targetElement = hit
        }

        // Detect whether the target sits inside an open overlay (menu/popover/sheet/dialog)
        // belonging to the active app (which may lie outside `active.windowRect`).
        let isOutsideMainWindow = !active.windowRect.contains(cgPoint)
        let inferredLayer: String? = isOutsideMainWindow ? "menu" : active.windowLayer

        // Inspect live attributes and re-verify Z-order at the element center.
        guard let control = inspectElement(
            targetElement,
            context: active,
            systemWide: systemWide,
            displayBounds: coordBounds,
            deadline: deadline,
            inheritedLayer: inferredLayer,
            inheritedDialogText: nil,
            onDialogTextDiscovered: nil,
            enqueue: nil,
            windows: onScreenWindows
        ) else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        guard axPressableRoles.contains(control.axRole),
              !textFieldRoles.contains(control.axRole),
              control.frame.contains(cgPoint),
              supportsAXPress(targetElement),
              hitControl(targetElement, at: cgPoint, ownerPid: active.ownerPid, windows: onScreenWindows),
              ProcessInfo.processInfo.systemUptime < deadline,
              isStillFocused(active, systemWide: systemWide, deadline: deadline)
        else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }

        // Pre-action 1..4 pt drift guard against numbered `#N` ref cache + one-shot snapshot guard.
        guard refSnapshotCache.verifyNoDriftIfTracked(
            ownerPid: active.ownerPid,
            window: active.window,
            element: targetElement,
            liveControl: control,
            maxDriftPt: 4.0
        ) else {
            refSnapshotCache.clear()
            snapshotCache.clear()
            return AXPressResult(outcome: .drifted, axStateChanged: false)
        }

        // Per-element repeat guard + drift guard against cached snapshot.
        switch snapshotCache.claimPressIfMatchingSnapshot(
            ownerPid: active.ownerPid,
            window: active.window,
            element: targetElement,
            liveControl: control,
            maxDriftPt: 4.0
        ) {
        case .allowed:
            break
        case .alreadyPressed:
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        case .drifted:
            return AXPressResult(outcome: .drifted, axStateChanged: false)
        }

        return performAXPressWithStateDiff(targetElement, axRole: control.axRole)
    }

    /// Rich `#N` ref press variant returning both 4-state `AXPressOutcome` and `axStateChanged`.
    static func verifyAndPressRefWithState(
        _ refId: Int,
        maxDriftPt: CGFloat = 1.0,
        displayId: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> AXPressResult {
        pressStateTracker.set(false)
        guard !axPressDisabledByEnv,
              refId >= 1,
              refId <= maxSnapshotControls,
              AXIsProcessTrusted()
        else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
        let deadline = ProcessInfo.processInfo.systemUptime + wallClockBudgetSeconds
        let systemWide = AXUIElementCreateSystemWide()
        let coordBounds = DisplayGeometry.effectiveBounds(displayID: displayId, captureRegion: captureRegion)
        guard coordBounds.width > 0, coordBounds.height > 0,
              let active = resolveFocusedWindow(systemWide: systemWide, deadline: deadline),
              !isDenylisted(pid: active.ownerPid),
              let saved = refSnapshotCache.lookup(refId: refId, ownerPid: active.ownerPid, window: active.window),
              let live = inspectElement(
                saved.element,
                context: active,
                systemWide: systemWide,
                displayBounds: coordBounds,
                deadline: deadline,
                inheritedLayer: saved.control.layer,
                inheritedDialogText: saved.control.dialogText,
                onDialogTextDiscovered: nil,
                enqueue: nil
              )
        else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }

        let dx = live.frame.midX - saved.control.frame.midX
        let dy = live.frame.midY - saved.control.frame.midY
        guard live.axRole == saved.control.axRole,
              live.name == saved.control.name,
              hypot(dx, dy) <= maxDriftPt
        else {
            return AXPressResult(outcome: .drifted, axStateChanged: false)
        }
        guard axPressableRoles.contains(live.axRole),
              !textFieldRoles.contains(live.axRole),
              supportsAXPress(saved.element),
              ProcessInfo.processInfo.systemUptime < deadline,
              isStillFocused(active, systemWide: systemWide, deadline: deadline)
        else {
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }

        return performAXPressWithStateDiff(saved.element, axRole: live.axRole)
    }

    struct PressableStateSnapshot: Equatable, Sendable {
        let valid: Bool
        let hasObservableState: Bool
        let valueToken: String?
        let selected: Bool?
        let expanded: Bool?

        init(
            valid: Bool,
            hasObservableState: Bool? = nil,
            valueToken: String?,
            selected: Bool?,
            expanded: Bool?
        ) {
            self.valid = valid
            self.valueToken = valueToken
            self.selected = selected
            self.expanded = expanded
            self.hasObservableState = hasObservableState ?? ((valueToken != nil) || (selected != nil) || (expanded != nil))
        }
    }

    /// Returns `true` ONLY when BOTH pre- and post-press AX snapshots succeeded and at
    /// least one of `(AXValue, AXSelected, AXExpanded)` changed (prevents transient AX IPC
    /// timeouts on post-press reads from producing false-positive `ax_state_changed: true`).
    static func didPressableStateChange(
        before: PressableStateSnapshot,
        after: PressableStateSnapshot
    ) -> Bool {
        guard before.valid, after.valid else { return false }
        return before.valueToken != after.valueToken
            || before.selected != after.selected
            || before.expanded != after.expanded
    }

    /// Snapshots `(kAXValueAttribute, kAXSelectedAttribute, kAXExpandedAttribute)` ONLY on
    /// native pressable controls (NEVER on editable/secure fields) and hashes any string value
    /// so raw content is never stored or logged.
    private static func snapshotPressableState(
        _ element: AXUIElement,
        axRole: String
    ) -> PressableStateSnapshot {
        guard axPressableRoles.contains(axRole),
              !textFieldRoles.contains(axRole),
              axRole != "AXSecureTextField"
        else {
            return PressableStateSnapshot(valid: false, valueToken: nil, selected: nil, expanded: nil)
        }
        let attrs: [CFString] = [
            kAXValueAttribute as CFString,
            kAXSelectedAttribute as CFString,
            kAXExpandedAttribute as CFString,
        ]
        var valuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(element, attrs as CFArray, [], &valuesRef) == .success,
              let values = valuesRef
        else {
            return PressableStateSnapshot(valid: false, valueToken: nil, selected: nil, expanded: nil)
        }
        let rawVal = cfArrayElement(values, at: 0)
        let valueToken: String?
        if let b = cfBool(rawVal) {
            valueToken = b ? "b:1" : "b:0"
        } else if let raw = rawVal, CFGetTypeID(raw) == CFNumberGetTypeID(), let num = raw as? NSNumber {
            valueToken = "n:\(num.doubleValue)"
        } else if let str = cfString(rawVal) {
            // Hash string values so state changes are detected without retaining raw content.
            let digest = SHA256.hash(data: Data(str.utf8))
            valueToken = "s:" + digest.prefix(8).map { String(format: "%02x", $0) }.joined()
        } else {
            valueToken = nil
        }
        let selected = cfBool(cfArrayElement(values, at: 1))
        let expanded = cfBool(cfArrayElement(values, at: 2))
        let hasObservableState = (valueToken != nil) || (selected != nil) || (expanded != nil)
        return PressableStateSnapshot(
            valid: true,
            hasObservableState: hasObservableState,
            valueToken: valueToken,
            selected: selected,
            expanded: expanded
        )
    }

    /// Executes `AXUIElementPerformAction(kAXPressAction)` with a scoped `0.25 s` single-element
    /// timeout (NEVER mutating `systemWide`) and diffs pressable AX state before/after.
    private static func performAXPressWithStateDiff(
        _ element: AXUIElement,
        axRole: String
    ) -> AXPressResult {
        let before = snapshotPressableState(element, axRole: axRole)

        // Raise single-element messaging timeout to 0.25 s right before AXPress (NEVER systemWide)
        // so modal sheets/menus have room to respond without triggering false fallback clicks.
        _ = AXUIElementSetMessagingTimeout(element, axPressActionTimeoutSeconds)
        let status = AXUIElementPerformAction(element, kAXPressAction as CFString)
        _ = AXUIElementSetMessagingTimeout(element, perElementTimeoutSeconds)

        switch status {
        case .success:
            guard before.valid else {
                pressStateTracker.set(false)
                return AXPressResult(outcome: .pressed, axStateChanged: false)
            }
            var after = snapshotPressableState(element, axRole: axRole)
            if before.valid && before.hasObservableState && after == before {
                // Allow brief 12 ms settle for async AppKit/Chromium toggles before final state check.
                usleep(12_000)
                after = snapshotPressableState(element, axRole: axRole)
            }
            let changed = didPressableStateChange(before: before, after: after)
            pressStateTracker.set(changed)
            return AXPressResult(outcome: .pressed, axStateChanged: changed)
        case .cannotComplete:
            pressStateTracker.set(false)
            return AXPressResult(outcome: .uncertain, axStateChanged: false)
        default:
            pressStateTracker.set(false)
            return AXPressResult(outcome: .notEligible, axStateChanged: false)
        }
    }

    // MARK: - Foreground Window & Element Inspection

    private static func resolveFocusedWindow(
        systemWide: AXUIElement,
        deadline: TimeInterval
    ) -> FocusedWindowContext? {
        guard ProcessInfo.processInfo.systemUptime < deadline else { return nil }

        var appRef: CFTypeRef?
        var appElement: AXUIElement?
        if AXUIElementCopyAttributeValue(
            systemWide,
            kAXFocusedApplicationAttribute as CFString,
            &appRef
        ) == .success {
            appElement = cfAXElement(appRef)
        }
        // Fallback for macOS Spaces/fullscreen transitions where systemWide
        // kAXFocusedApplicationAttribute briefly returns nil.
        if appElement == nil,
           let front = NSWorkspace.shared.frontmostApplication,
           !front.isTerminated,
           front.processIdentifier != ProcessInfo.processInfo.processIdentifier
        {
            appElement = AXUIElementCreateApplication(front.processIdentifier)
        }
        guard let appElement else {
            return nil
        }

        let ownerPid = elementPid(appElement)
        guard ownerPid > 0,
              ownerPid != ProcessInfo.processInfo.processIdentifier,
              AXUIElementSetMessagingTimeout(appElement, perElementTimeoutSeconds) == .success
        else {
            return nil
        }

        guard ProcessInfo.processInfo.systemUptime < deadline else { return nil }

        let appAttrs: [CFString] = [
            kAXFrontmostAttribute as CFString,
            kAXHiddenAttribute as CFString,
            kAXFocusedWindowAttribute as CFString,
            kAXMainWindowAttribute as CFString,
        ]
        var appValuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(appElement, appAttrs as CFArray, [], &appValuesRef) == .success,
              let appValues = appValuesRef
        else {
            return nil
        }

        guard cfBool(cfArrayElement(appValues, at: 0)) == true,
              cfBool(cfArrayElement(appValues, at: 1)) != true
        else {
            return nil
        }

        guard let winElement = cfAXElement(cfArrayElement(appValues, at: 2))
            ?? cfAXElement(cfArrayElement(appValues, at: 3))
        else {
            return nil
        }

        guard elementPid(winElement) == ownerPid,
              AXUIElementSetMessagingTimeout(winElement, perElementTimeoutSeconds) == .success,
              ProcessInfo.processInfo.systemUptime < deadline
        else {
            return nil
        }

        let winAttrs: [CFString] = [
            kAXRoleAttribute as CFString,
            kAXSubroleAttribute as CFString,
            kAXMinimizedAttribute as CFString,
            kAXPositionAttribute as CFString,
            kAXSizeAttribute as CFString,
        ]
        var winValuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(winElement, winAttrs as CFArray, [], &winValuesRef) == .success,
              let winValues = winValuesRef
        else {
            return nil
        }

        guard let winRole = cfString(cfArrayElement(winValues, at: 0)),
              (winRole == "AXWindow" || winRole == "AXSheet" || winRole == "AXDialog" || winRole == "AXPopover"),
              cfBool(cfArrayElement(winValues, at: 2)) != true,
              let origin = unboxCGPoint(cfArrayElement(winValues, at: 3)),
              let size = unboxCGSize(cfArrayElement(winValues, at: 4))
        else {
            return nil
        }

        let winSubrole = cfString(cfArrayElement(winValues, at: 1))
        let winLayer = layerForAXRole(winRole, subrole: winSubrole)

        return FocusedWindowContext(
            ownerPid: ownerPid,
            appElement: appElement,
            window: winElement,
            windowRect: CGRect(origin: origin, size: size),
            windowLayer: winLayer
        )
    }

    private static func isStillFocused(
        _ expected: FocusedWindowContext,
        systemWide: AXUIElement,
        deadline: TimeInterval
    ) -> Bool {
        guard let latest = resolveFocusedWindow(systemWide: systemWide, deadline: deadline) else {
            return false
        }
        return latest.ownerPid == expected.ownerPid
            && CFEqual(latest.window, expected.window)
            && latest.windowRect == expected.windowRect
    }

    private static func firstNonEmptyText(_ candidates: String?...) -> String {
        for raw in candidates {
            if let s = raw?.trimmingCharacters(in: .whitespacesAndNewlines), !s.isEmpty {
                return s
            }
        }
        return ""
    }

    private static func inspectElement(
        _ element: AXUIElement,
        context: FocusedWindowContext,
        systemWide: AXUIElement,
        displayBounds: CGRect,
        deadline: TimeInterval,
        inheritedLayer: String?,
        inheritedDialogText: String?,
        onDialogTextDiscovered: ((String) -> Void)?,
        enqueue: ((AXUIElement, String?, String?) -> Void)?,
        windows: [WindowListEntry]? = nil,
        stats: ScanRejectStats? = nil
    ) -> ScannedControl? {
        guard ProcessInfo.processInfo.systemUptime < deadline,
              elementPid(element) == context.ownerPid,
              AXUIElementSetMessagingTimeout(element, perElementTimeoutSeconds) == .success
        else {
            return nil
        }

        let baseAttrs: [CFString] = [
            kAXRoleAttribute as CFString,
            kAXSubroleAttribute as CFString,
            kAXHiddenAttribute as CFString,
            kAXEnabledAttribute as CFString,
        ]
        var baseValuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(element, baseAttrs as CFArray, [], &baseValuesRef) == .success,
              let baseValues = baseValuesRef
        else {
            return nil
        }

        guard let axRole = cfString(cfArrayElement(baseValues, at: 0)) else { return nil }
        let subrole = cfString(cfArrayElement(baseValues, at: 1))
        let hidden = cfBool(cfArrayElement(baseValues, at: 2))
        let enabled = cfBool(cfArrayElement(baseValues, at: 3))

        // Never inspect or descend into hidden, disabled, or secure password fields.
        if hidden == true
            || enabled == false
            || axRole == "AXSecureTextField"
            || subrole == "AXSecureTextField"
        {
            return nil
        }

        // Upgrade overlay layer when descending into a nested menu/popover/sheet/dialog
        // (including web ARIA `AXApplicationDialog` / `AXApplicationAlertDialog`).
        let selfLayer = layerForAXRole(axRole, subrole: subrole)
        let effectiveLayer = selfLayer ?? inheritedLayer

        if containerRoles.contains(axRole) || selfLayer != nil {
            var effectiveDialogText = inheritedDialogText
            if (selfLayer == "sheet" || selfLayer == "dialog"), effectiveDialogText == nil {
                effectiveDialogText = extractDialogText(
                    from: element,
                    ownerPid: context.ownerPid,
                    deadline: deadline
                )
                if let dt = effectiveDialogText {
                    onDialogTextDiscovered?(dt)
                }
            }
            enqueue?(element, effectiveLayer, effectiveDialogText)
            return nil
        }

        guard let mappedRole = interactiveRoles[axRole] else {
            stats?.rejectedRole += 1
            return nil
        }
        // Require enabled == true for controls (allowing AXLink when AXEnabled is omitted).
        if enabled != true && axRole != "AXLink" {
            return nil
        }

        guard ProcessInfo.processInfo.systemUptime < deadline else { return nil }

        // NEVER read kAXValueAttribute; only request structural geometry and public labels.
        let detailAttrs: [CFString] = [
            kAXWindowAttribute as CFString,
            kAXPositionAttribute as CFString,
            kAXSizeAttribute as CFString,
            kAXTitleAttribute as CFString,
            kAXDescriptionAttribute as CFString,
            kAXPlaceholderValueAttribute as CFString,
        ]
        var detailValuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(element, detailAttrs as CFArray, [], &detailValuesRef) == .success,
              let detailValues = detailValuesRef
        else {
            return nil
        }

        let parentWindow = cfAXElement(cfArrayElement(detailValues, at: 0))
        if effectiveLayer != nil {
            // Controls inside open menus/popovers/sheets/dialogs may belong to a floating
            // overlay window (or have no parent AXWindow for menus) owned by the active app.
            if let parentWindow, elementPid(parentWindow) != context.ownerPid {
                stats?.rejectedWin += 1
                return nil
            }
        } else if let parentWindow {
            // Allow controls whose parentWindow belongs to the active app (some Chrome/AppKit
            // toolbar & AXWebArea children omit kAXWindowAttribute or report a sheet/subwindow).
            if elementPid(parentWindow) != context.ownerPid {
                stats?.rejectedWin += 1
                return nil
            }
        }

        guard let origin = unboxCGPoint(cfArrayElement(detailValues, at: 1)),
              let size = unboxCGSize(cfArrayElement(detailValues, at: 2)),
              size.width >= 3.0,
              size.height >= 3.0
        else {
            stats?.rejectedBounds += 1
            return nil
        }

        let box = CGRect(origin: origin, size: size)
        // Regular controls must lie inside the active window bounds (4 pt slack for AppKit/Chrome borders).
        if effectiveLayer == nil {
            guard box.minX >= context.windowRect.minX - 4.0,
                  box.maxX <= context.windowRect.maxX + 4.0,
                  box.minY >= context.windowRect.minY - 4.0,
                  box.maxY <= context.windowRect.maxY + 4.0
            else {
                stats?.rejectedBounds += 1
                return nil
            }
        }

        let title = cfString(cfArrayElement(detailValues, at: 3))
        let description = cfString(cfArrayElement(detailValues, at: 4))
        let placeholder = textFieldRoles.contains(axRole)
            ? cfString(cfArrayElement(detailValues, at: 5))
            : nil
        // Non-empty fallback (Chrome/AppKit frequently return "" for AXTitle while storing the real label in AXDescription).
        var rawLabel = firstNonEmptyText(title, description, placeholder)
        if rawLabel.isEmpty && (axRole == "AXLink" || axRole == "AXButton" || axRole == "AXMenuItem") {
            if let kids = copyChildren(element, attribute: kAXChildrenAttribute as CFString, maxCount: 2) {
                for kid in kids {
                    _ = AXUIElementSetMessagingTimeout(kid, perElementTimeoutSeconds)
                    var kTitleRef: CFTypeRef?
                    if AXUIElementCopyAttributeValue(kid, kAXTitleAttribute as CFString, &kTitleRef) == .success,
                       let kt = cfString(kTitleRef), !kt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                        rawLabel = kt
                        break
                    }
                    var kDescRef: CFTypeRef?
                    if AXUIElementCopyAttributeValue(kid, kAXDescriptionAttribute as CFString, &kDescRef) == .success,
                       let kd = cfString(kDescRef), !kd.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                        rawLabel = kd
                        break
                    }
                }
            }
        }
        let label = cleanName(rawLabel)
        guard !label.isEmpty else {
            stats?.rejectedLabel += 1
            return nil
        }

        let center = CGPoint(x: box.midX, y: box.midY)
        guard displayBounds.contains(center) else {
            stats?.rejectedBounds += 1
            return nil
        }

        // App-scoped AX hit testing using window-list Z-order (layers 0..<25, 0.06 s timeout).
        guard ProcessInfo.processInfo.systemUptime < deadline,
              hitControl(element, at: center, ownerPid: context.ownerPid, windows: windows, stats: stats)
        else {
            stats?.rejectedHit += 1
            return nil
        }

        let normX = Int((((center.x - displayBounds.minX) / displayBounds.width) * 1000.0).rounded())
        let normY = Int((((center.y - displayBounds.minY) / displayBounds.height) * 1000.0).rounded())
        guard (0...1000).contains(normX), (0...1000).contains(normY) else {
            return nil
        }
        let normW = min(max(Int(((box.width / displayBounds.width) * 1000.0).rounded()), 1), 1000)
        let normH = min(max(Int(((box.height / displayBounds.height) * 1000.0).rounded()), 1), 1000)

        let canonicalRole: String
        if subrole == "AXSwitch" {
            canonicalRole = "switch"
        } else if subrole == "AXTabButton" {
            canonicalRole = "tab"
        } else {
            canonicalRole = mappedRole
        }

        return ScannedControl(
            role: canonicalRole,
            axRole: axRole,
            name: label,
            frame: box,
            normalizedX: normX,
            normalizedY: normY,
            normalizedW: normW,
            normalizedH: normH,
            layer: effectiveLayer,
            dialogText: (effectiveLayer == "sheet" || effectiveLayer == "dialog") ? inheritedDialogText : nil
        )
    }

    struct WindowListEntry: Sendable, Equatable {
        let pid: pid_t
        let layer: Int
        let bounds: CGRect
    }

    static let systemChromeOwnerNames: Set<String> = [
        "Window Server",
        "WindowManager",
        "Dock",
        "ControlCenter",
        "Control Center",
        "SystemUIServer",
        "Wallpaper",
        "ScreenSaverEngine",
    ]

    static let systemChromeBundleIds: Set<String> = [
        "com.apple.controlcenter",
        "com.apple.dock",
        "com.apple.systemuiserver",
        "com.apple.WindowManager",
        "com.apple.wallpaper.agent",
        "com.apple.ScreenSaver.Engine",
        "com.apple.ScreenSaver.Engine.legacyScreenSaver",
        "com.apple.loginwindow",
    ]

    static func isSystemChromeWindow(ownerName: String?, bundleId: String?) -> Bool {
        if let ownerName, systemChromeOwnerNames.contains(ownerName) {
            return true
        }
        if let bundleId, systemChromeBundleIds.contains(bundleId) {
            return true
        }
        return false
    }

    static func activeDisplayBoundsList() -> [CGRect] {
        var count: UInt32 = 0
        guard CGGetActiveDisplayList(0, nil, &count) == .success, count > 0 else {
            let main = CGDisplayBounds(CGMainDisplayID())
            return main.isEmpty ? [] : [main]
        }
        var ids = [CGDirectDisplayID](repeating: 0, count: Int(count))
        guard CGGetActiveDisplayList(count, &ids, &count) == .success else {
            let main = CGDisplayBounds(CGMainDisplayID())
            return main.isEmpty ? [] : [main]
        }
        return ids.prefix(Int(count)).map { CGDisplayBounds($0) }.filter { !$0.isEmpty }
    }

    /// Returns `true` when `bounds` covers at least 90% of any active display's area
    /// (used to skip display-spanning click-through overlays at `layer >= 20` while keeping
    /// menus, popovers, and status-bar extras like `com.apple.Passwords.MenuBarExtra`).
    static func isDisplaySpanningOverlay(
        bounds: CGRect,
        displayBoundsList: [CGRect]
    ) -> Bool {
        for display in displayBoundsList {
            let displayArea = display.width * display.height
            guard displayArea > 0 else { continue }
            let overlap = bounds.intersection(display)
            guard !overlap.isNull && !overlap.isEmpty else { continue }
            if (overlap.width * overlap.height) >= (displayArea * 0.90) {
                return true
            }
        }
        return false
    }

    /// Captures visible on-screen windows (including layers > 0 for menus/popovers/sheets) in
    /// front-to-back Z-order, excluding our own app, system chrome, and non-denylisted
    /// display-spanning backdrop overlays at `layer >= 20`.
    static func snapshotOnScreenWindows() -> [WindowListEntry] {
        let selfPid = ProcessInfo.processInfo.processIdentifier
        guard let infoList = CGWindowListCopyWindowInfo(
            [.optionOnScreenOnly, .excludeDesktopElements],
            kCGNullWindowID
        ) as? [[String: Any]] else {
            return []
        }
        return parseOnScreenWindows(infoList, excludingPid: selfPid)
    }

    static func parseOnScreenWindows(
        _ infoList: [[String: Any]],
        excludingPid selfPid: pid_t,
        displayBoundsList: [CGRect]? = nil,
        bundleIdForPid: (pid_t) -> String? = { pid in
            NSRunningApplication(processIdentifier: pid)?.bundleIdentifier
        }
    ) -> [WindowListEntry] {
        let displays = displayBoundsList ?? AXControlScanner.activeDisplayBoundsList()
        var pidBundleCache: [pid_t: String?] = [:]
        var result: [WindowListEntry] = []
        result.reserveCapacity(infoList.count)
        for info in infoList {
            guard let layer = (info[kCGWindowLayer as String] as? NSNumber)?.intValue,
                  layer >= 0,
                  let ownerPid = (info[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value,
                  ownerPid > 0,
                  ownerPid != selfPid,
                  let boundsDict = info[kCGWindowBounds as String] as? [String: Any],
                  let bounds = CGRect(dictionaryRepresentation: boundsDict as CFDictionary),
                  bounds.width >= 1,
                  bounds.height >= 1
            else {
                continue
            }
            let ownerName = info[kCGWindowOwnerName as String] as? String
            let bundleId: String?
            if let cached = pidBundleCache[ownerPid] {
                bundleId = cached
            } else {
                let resolved = bundleIdForPid(ownerPid)
                pidBundleCache[ownerPid] = resolved
                bundleId = resolved
            }
            if isSystemChromeWindow(ownerName: ownerName, bundleId: bundleId) {
                continue
            }
            let alpha = (info[kCGWindowAlpha as String] as? NSNumber)?.doubleValue ?? 1.0
            guard alpha > 0.01 else { continue }
            // Keep non-display-spanning app popovers/menus at layer >= 20 (e.g. Passwords
            // MenuBarExtra at layer >= 25, pop-up menus at layer 101) and any denylisted vault,
            // while skipping display-spanning click-through backdrop overlays at layer >= 20.
            if layer >= 20 {
                let isOwnerDenylisted = bundleId.map { InputInjector.denylistedBundleIds.contains($0) } ?? false
                if !isOwnerDenylisted && isDisplaySpanningOverlay(bounds: bounds, displayBoundsList: displays) {
                    continue
                }
            }
            result.append(WindowListEntry(pid: ownerPid, layer: layer, bounds: bounds))
        }
        return result
    }

    static func resolveTopmostWindowPid(
        at point: CGPoint,
        in windows: [WindowListEntry]? = nil
    ) -> pid_t? {
        let entries = windows ?? snapshotOnScreenWindows()
        for entry in entries where entry.bounds.contains(point) {
            return entry.pid
        }
        return nil
    }

    private static func hitControl(
        _ element: AXUIElement,
        at point: CGPoint,
        ownerPid: pid_t,
        windows: [WindowListEntry]? = nil,
        stats: ScanRejectStats? = nil
    ) -> Bool {
        // Resolve topmost window PID at (x, y) across all non-chrome layers (>= 0)
        // and query AXUIElementCopyElementAtPosition on that app element with a 0.06 s timeout.
        guard let topPid = resolveTopmostWindowPid(at: point, in: windows),
              topPid == ownerPid
        else {
            if let stats, stats.sampleTopApp.isEmpty {
                if let tp = resolveTopmostWindowPid(at: point, in: windows) {
                    stats.sampleTopApp = "\(resolvedAppName(for: tp))(\(tp))"
                } else {
                    stats.sampleTopApp = "none"
                }
            }
            return false
        }
        let appEl = AXUIElementCreateApplication(topPid)
        guard AXUIElementSetMessagingTimeout(appEl, hitTestTimeoutSeconds) == .success else {
            return false
        }
        var topRef: AXUIElement?
        let status = AXUIElementCopyElementAtPosition(
            appEl,
            Float(point.x),
            Float(point.y),
            &topRef
        )
        guard status == .success, let top = topRef else { return false }
        if CFEqual(element, top) { return true }
        // Walk up to 4 ancestor levels (Chrome AXLink -> AXHeading -> AXGroup -> AXStaticText
        // and AppKit NSButton -> AXStaticText/AXImage).
        var cur = top
        for _ in 0..<4 {
            guard elementPid(cur) == ownerPid,
                  AXUIElementSetMessagingTimeout(cur, perElementTimeoutSeconds) == .success
            else {
                return false
            }
            var parentRef: CFTypeRef?
            guard AXUIElementCopyAttributeValue(cur, kAXParentAttribute as CFString, &parentRef) == .success,
                  let parent = cfAXElement(parentRef),
                  elementPid(parent) == ownerPid
            else {
                return false
            }
            if CFEqual(element, parent) { return true }
            cur = parent
        }
        return false
    }

    private static func supportsAXPress(_ element: AXUIElement) -> Bool {
        var actionsRef: CFArray?
        guard AXUIElementCopyActionNames(element, &actionsRef) == .success,
              let actions = actionsRef
        else {
            return false
        }
        let count = CFArrayGetCount(actions)
        guard count > 0, count <= 64 else { return false }
        for i in 0..<count {
            if let actionName = cfString(cfArrayElement(actions, at: i)),
               actionName == (kAXPressAction as String)
            {
                return true
            }
        }
        return false
    }

    private static func isDenylisted(pid: pid_t) -> Bool {
        guard let bundleId = NSRunningApplication(processIdentifier: pid)?.bundleIdentifier else {
            return false
        }
        return InputInjector.denylistedBundleIds.contains(bundleId)
    }

    private static func resolvedDisplayBounds(for displayId: CGDirectDisplayID?) -> CGRect {
        let targetID = displayId ?? CGMainDisplayID()
        let rawBounds = CGDisplayBounds(targetID)
        return rawBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawBounds
    }

    // MARK: - Low-Level CF/AX Helpers

    private static func elementPid(_ element: AXUIElement) -> pid_t {
        var pid: pid_t = 0
        guard AXUIElementGetPid(element, &pid) == .success else { return 0 }
        return pid
    }

    private static func copyChildren(
        _ element: AXUIElement,
        attribute: CFString,
        maxCount: Int
    ) -> [AXUIElement]? {
        guard maxCount > 0 else { return nil }
        var valuesRef: CFArray?
        let status = AXUIElementCopyAttributeValues(element, attribute, 0, maxCount, &valuesRef)
        guard status == .success, let array = valuesRef else { return nil }
        let count = min(maxCount, CFArrayGetCount(array))
        guard count > 0 else { return nil }
        var children: [AXUIElement] = []
        children.reserveCapacity(count)
        for i in 0..<count {
            if let child = cfAXElement(cfArrayElement(array, at: i)) {
                children.append(child)
            }
        }
        return children.isEmpty ? nil : children
    }

    private static func copyStringAttribute(_ element: AXUIElement, _ attr: CFString) -> String? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, attr, &value) == .success else { return nil }
        return cfString(value)
    }

    private static func cfArrayElement(_ array: CFArray, at index: Int) -> CFTypeRef? {
        guard index >= 0, index < CFArrayGetCount(array),
              let ptr = CFArrayGetValueAtIndex(array, index)
        else {
            return nil
        }
        return Unmanaged<AnyObject>.fromOpaque(ptr).takeUnretainedValue()
    }

    private static func cfAXElement(_ raw: CFTypeRef?) -> AXUIElement? {
        guard let raw, CFGetTypeID(raw) == AXUIElementGetTypeID() else { return nil }
        return unsafeBitCast(raw, to: AXUIElement.self)
    }

    private static func cfString(_ raw: CFTypeRef?) -> String? {
        guard let raw,
              CFGetTypeID(raw) == CFStringGetTypeID(),
              let str = raw as? String,
              !str.isEmpty
        else {
            return nil
        }
        return str
    }

    private static func cfBool(_ raw: CFTypeRef?) -> Bool? {
        guard let raw, CFGetTypeID(raw) == CFBooleanGetTypeID() else { return nil }
        let b = unsafeBitCast(raw, to: CFBoolean.self)
        return CFBooleanGetValue(b)
    }

    private static func unboxCGPoint(_ raw: CFTypeRef?) -> CGPoint? {
        guard let raw, CFGetTypeID(raw) == AXValueGetTypeID() else { return nil }
        let axVal = unsafeBitCast(raw, to: AXValue.self)
        guard AXValueGetType(axVal) == .cgPoint else { return nil }
        var pt = CGPoint.zero
        guard AXValueGetValue(axVal, .cgPoint, &pt),
              pt.x.isFinite, pt.y.isFinite
        else {
            return nil
        }
        return pt
    }

    private static func unboxCGSize(_ raw: CFTypeRef?) -> CGSize? {
        guard let raw, CFGetTypeID(raw) == AXValueGetTypeID() else { return nil }
        let axVal = unsafeBitCast(raw, to: AXValue.self)
        guard AXValueGetType(axVal) == .cgSize else { return nil }
        var size = CGSize.zero
        guard AXValueGetValue(axVal, .cgSize, &size),
              size.width.isFinite, size.height.isFinite,
              size.width > 0, size.height > 0
        else {
            return nil
        }
        return size
    }

    // MARK: - Query Normalization & Matching Helpers

    private static func normalizeText(_ raw: String) -> String {
        raw
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .components(separatedBy: .whitespacesAndNewlines)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
            .lowercased()
    }

    private static func stripLeadingThe(_ text: String) -> String {
        guard text.hasPrefix("the ") else { return text }
        let trimmed = String(text.dropFirst(4)).trimmingCharacters(in: .whitespaces)
        return trimmed.isEmpty ? text : trimmed
    }

    private static func stripTrailingControlSuffix(_ text: String) -> String {
        for suffix in controlSuffixes where text.hasSuffix(suffix) {
            let trimmed = String(text.dropLast(suffix.count)).trimmingCharacters(in: .whitespaces)
            if !trimmed.isEmpty {
                return trimmed
            }
        }
        return text
    }

    private static func containsWholeWord(_ needle: String, in haystack: String) -> Bool {
        let isWordChar: (Character) -> Bool = { ch in
            ch.unicodeScalars.contains { CharacterSet.alphanumerics.contains($0) || $0 == "_" }
        }
        var searchStart = haystack.startIndex
        while searchStart < haystack.endIndex,
              let range = haystack.range(
                  of: needle,
                  options: [.caseInsensitive, .diacriticInsensitive],
                  range: searchStart..<haystack.endIndex
              )
        {
            let leftOK = range.lowerBound == haystack.startIndex
                || !isWordChar(haystack[haystack.index(before: range.lowerBound)])
            let rightOK = range.upperBound == haystack.endIndex
                || !isWordChar(haystack[range.upperBound])
            if leftOK && rightOK {
                return true
            }
            searchStart = range.upperBound
        }
        return false
    }

    private static func quadrantLabel(x: Int, y: Int) -> String {
        let v = y < 333 ? "top" : (y < 667 ? "middle" : "bottom")
        let h = x < 333 ? "left" : (x < 667 ? "center" : "right")
        return "\(v)-\(h)"
    }

    // MARK: - Sanitized Browser AXURL Host & Notification Center Banner Rect

    static func isBrowserBundleId(_ bundleId: String?) -> Bool {
        guard let bundleId, !bundleId.isEmpty else { return false }
        let lower = bundleId.lowercased()
        return browserBundlePrefixes.contains(where: { lower.hasPrefix($0) })
    }

    /// Reads ONLY the sanitized hostname (never path, query, fragment, userinfo,
    /// or secrets) from the frontmost browser's `AXDocument` / top-level `AXWebArea` `AXURL`.
    /// Uses scoped `0.04 s` per-element AX timeouts (never mutating `systemWide`) and
    /// never reads `AXValue`.
    static func readFrontmostBrowserHost() -> String? {
        guard AXIsProcessTrusted() else { return nil }
        let deadline = ProcessInfo.processInfo.systemUptime + 0.05
        let systemWide = AXUIElementCreateSystemWide()
        guard let active = resolveFocusedWindow(systemWide: systemWide, deadline: deadline) else {
            return nil
        }
        guard !isDenylisted(pid: active.ownerPid) else { return nil }
        let bundleId = NSRunningApplication(processIdentifier: active.ownerPid)?.bundleIdentifier
        guard isBrowserBundleId(bundleId) else { return nil }

        // Fast path: many browsers expose the page URL directly on AXWindow's AXDocument.
        if let rawDoc = copyURLStringAttribute(active.window, kAXDocumentAttribute as CFString),
           let host = sanitizeHost(from: rawDoc)
        {
            return host
        }

        // Bounded shallow BFS (max 48 nodes, <= 50 ms) for top-level AXWebArea's AXURL.
        var queue: [AXUIElement] = [active.window]
        queue.reserveCapacity(48)
        var idx = 0
        while idx < queue.count, ProcessInfo.processInfo.systemUptime < deadline {
            let node = queue[idx]
            idx += 1
            guard elementPid(node) == active.ownerPid,
                  AXUIElementSetMessagingTimeout(node, perElementTimeoutSeconds) == .success
            else {
                continue
            }
            guard let role = copyStringAttribute(node, kAXRoleAttribute as CFString) else {
                continue
            }
            if role == "AXSecureTextField" {
                continue
            }
            if role == "AXWebArea" {
                if let rawURL = copyURLStringAttribute(node, "AXURL" as CFString),
                   let host = sanitizeHost(from: rawURL)
                {
                    return host
                }
                continue
            }
            guard browserTraversalRoles.contains(role) else { continue }
            let room = 48 - queue.count
            if room > 0,
               let children = copyChildren(node, attribute: kAXVisibleChildrenAttribute as CFString, maxCount: room)
                ?? copyChildren(node, attribute: kAXChildrenAttribute as CFString, maxCount: room)
            {
                queue.append(contentsOf: children.prefix(room))
            }
        }
        return nil
    }

    /// Extracts ONLY a clean ASCII hostname (`a-z`, `0-9`, `.`, `-`) from an HTTP(S) URL.
    /// Never returns path, query, fragment, port, userinfo, IP/digit-run tokens, or secrets.
    static func sanitizeHost(from rawURL: String) -> String? {
        let trimmed = rawURL.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty,
              let components = URLComponents(string: trimmed),
              let scheme = components.scheme?.lowercased(),
              (scheme == "http" || scheme == "https"),
              let rawHost = components.host?.lowercased(),
              !rawHost.isEmpty,
              rawHost.count <= maxLabelLength,
              rawHost.contains("."),
              !rawHost.hasPrefix("."),
              !rawHost.hasSuffix("."),
              !rawHost.contains("..")
        else {
            return nil
        }
        for scalar in rawHost.unicodeScalars {
            let v = scalar.value
            let isLowerAlpha = (v >= 97 && v <= 122)
            let isDigit = (v >= 48 && v <= 57)
            if !(isLowerAlpha || isDigit || v == 46 || v == 45) {
                return nil
            }
        }
        let cleaned = cleanName(rawHost)
        return cleaned.isEmpty ? nil : cleaned
    }

    /// Inspects `com.apple.notificationcenterui` windows to detect a visible macOS
    /// notification banner occlusion rectangle on `displayId`'s `0..1000` grid.
    /// PRIVACY: NEVER reads notification body, title, subtitle, sender, `AXStaticText`, or `AXValue`.
    static func inspectNotificationCenterBanner(
        displayId: CGDirectDisplayID? = nil
    ) -> NotificationBannerState? {
        guard AXIsProcessTrusted() else { return nil }
        guard let ncApp = NSRunningApplication.runningApplications(
            withBundleIdentifier: notificationCenterBundleId
        ).first(where: { !$0.isTerminated && $0.processIdentifier > 0 }) else {
            return nil
        }
        let displayBounds = resolvedDisplayBounds(for: displayId)
        guard displayBounds.width > 0, displayBounds.height > 0 else { return nil }

        let ncElement = AXUIElementCreateApplication(ncApp.processIdentifier)
        guard AXUIElementSetMessagingTimeout(ncElement, perElementTimeoutSeconds) == .success else {
            return nil
        }
        guard let windows = copyChildren(ncElement, attribute: kAXWindowsAttribute as CFString, maxCount: 4) else {
            return nil
        }

        for win in windows {
            guard elementPid(win) == ncApp.processIdentifier,
                  AXUIElementSetMessagingTimeout(win, perElementTimeoutSeconds) == .success
            else {
                continue
            }
            let attrs: [CFString] = [
                kAXRoleAttribute as CFString,
                kAXPositionAttribute as CFString,
                kAXSizeAttribute as CFString,
            ]
            var valuesRef: CFArray?
            guard AXUIElementCopyMultipleAttributeValues(win, attrs as CFArray, [], &valuesRef) == .success,
                  let values = valuesRef,
                  cfString(cfArrayElement(values, at: 0)) == "AXWindow",
                  let origin = unboxCGPoint(cfArrayElement(values, at: 1)),
                  let size = unboxCGSize(cfArrayElement(values, at: 2)),
                  size.width >= 40.0,
                  size.height >= 20.0,
                  size.width <= displayBounds.width * 0.75,
                  size.height <= displayBounds.height * 0.5
            else {
                continue
            }
            let rect = CGRect(origin: origin, size: size)
            let clipped = rect.intersection(displayBounds)
            guard !clipped.isNull, clipped.width >= 20.0, clipped.height >= 16.0 else {
                continue
            }
            let nx = min(max(Int((((clipped.minX - displayBounds.minX) / displayBounds.width) * 1000.0).rounded()), 0), 1000)
            let ny = min(max(Int((((clipped.minY - displayBounds.minY) / displayBounds.height) * 1000.0).rounded()), 0), 1000)
            let nw = min(max(Int(((clipped.width / displayBounds.width) * 1000.0).rounded()), 1), 1000)
            let nh = min(max(Int(((clipped.height / displayBounds.height) * 1000.0).rounded()), 1), 1000)
            return NotificationBannerState(
                present: true,
                sourceApp: "NotificationCenter",
                x: nx,
                y: ny,
                w: nw,
                h: nh
            )
        }
        return nil
    }

    private static func copyURLStringAttribute(_ element: AXUIElement, _ attr: CFString) -> String? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, attr, &value) == .success, let raw = value else {
            return nil
        }
        if CFGetTypeID(raw) == CFStringGetTypeID(), let str = raw as? String, !str.isEmpty {
            return str
        }
        if CFGetTypeID(raw) == CFURLGetTypeID(), let url = raw as? URL {
            return url.absoluteString
        }
        return nil
    }
}

/// Push-driven + debounced background monitor that tracks the frontmost window's
/// interactive AX controls off the main thread and emits a compact snapshot
/// (up to 32 controls) ONLY when the SHA-256 digest changes.
///
/// Uses a dedicated background `CFRunLoop` thread running an `AXObserver` attached
/// to the frontmost app (re-attached on `NSWorkspace.didActivateApplicationNotification`,
/// NEVER mutating `systemWide` timeout, scoped `0.04 s` timeout on the app element):
/// - `50 ms` fast-path debounce for `AXSheetCreated` / `AXAnnouncementRequested`
/// - `200 ms` trailing coalesce for `AXWindowCreated` / `AXFocusedWindowChanged`
/// - Triggers `onUrgentUIEvent` so `ScreenCaptureEngine.requestImmediateFrame()`
///   delivers a synchronized frame + AX delta to the server.
/// - Keeps a slow `10 s` fallback timer ONLY when `AXObserver` fails to attach.
final class AXControlsSnapshotMonitor: @unchecked Sendable {
    static let fastDebounceSeconds: TimeInterval = 0.05
    static let coalesceDebounceSeconds: TimeInterval = 0.20
    static let debounceSeconds: TimeInterval = 0.40
    static let screenChangeMinIntervalSeconds: TimeInterval = 1.5
    static let fallbackCheckIntervalSeconds: TimeInterval = 10.0

    private static let observedNotifications: [String] = [
        kAXSheetCreatedNotification as String,
        "AXMenuOpened",
        kAXWindowCreatedNotification as String,
        kAXFocusedWindowChangedNotification as String,
        kAXAnnouncementRequestedNotification as String,
    ]

    private static let fastNotifications: Set<String> = [
        kAXSheetCreatedNotification as String,
        "AXMenuOpened",
        kAXAnnouncementRequestedNotification as String,
    ]

    private final class WeakMonitorBox {
        weak var monitor: AXControlsSnapshotMonitor?
        init(_ monitor: AXControlsSnapshotMonitor) {
            self.monitor = monitor
        }
    }

    private static let registryLock = NSLock()
    private static var nextRegistryToken: UInt = 1
    private static var registry: [UInt: WeakMonitorBox] = [:]

    private static func registerMonitor(_ monitor: AXControlsSnapshotMonitor) -> UInt {
        registryLock.lock()
        defer { registryLock.unlock() }
        let token = nextRegistryToken
        nextRegistryToken &+= 1
        if nextRegistryToken == 0 { nextRegistryToken = 1 }
        registry[token] = WeakMonitorBox(monitor)
        return token
    }

    private static func unregisterMonitor(token: UInt) {
        registryLock.lock()
        registry.removeValue(forKey: token)
        registryLock.unlock()
    }

    private static func lookupMonitor(token: UInt) -> AXControlsSnapshotMonitor? {
        registryLock.lock()
        let monitor = registry[token]?.monitor
        registryLock.unlock()
        return monitor
    }

    private static let axObserverCallback: AXObserverCallback = { _, _, notification, refcon in
        guard let refcon else { return }
        let token = UInt(bitPattern: refcon)
        guard let monitor = AXControlsSnapshotMonitor.lookupMonitor(token: token) else { return }
        let notifName = notification as String
        monitor.handleAXPushNotification(notifName)
    }

    private static let ncObserverCallback: AXObserverCallback = { _, _, _, refcon in
        guard let refcon else { return }
        let token = UInt(bitPattern: refcon)
        guard let monitor = AXControlsSnapshotMonitor.lookupMonitor(token: token) else { return }
        monitor.handleNotificationCenterPush()
    }

    private static let ncObservedNotifications: [String] = [
        kAXWindowCreatedNotification as String,
        kAXUIElementDestroyedNotification as String,
    ]

    var displayIDProvider: (@Sendable () -> CGDirectDisplayID?)?
    var captureRegionProvider: (@Sendable () -> CGRect?)?
    var onSnapshotChanged: (@Sendable (AXControlScanner.AXControlsSnapshot) -> Void)?
    var onScanDiagnostic: (@Sendable (String) -> Void)?
    var onUrgentUIEvent: (@Sendable () -> Void)?
    var onNotificationBannerChanged: (@Sendable (AXControlScanner.NotificationBannerState) -> Void)?
    var onBrowserHostChanged: (@Sendable (_ appName: String, _ bundleId: String, _ urlHost: String) -> Void)?

    private let queue = DispatchQueue(label: "com.google.adk.computer-use.mac.axsnapshot", qos: .utility)
    private let stateLock = NSLock()
    private var _isEnabled: Bool = false

    // Accessed exclusively on `queue`.
    private var enabled: Bool = false
    private var lastSentDigest: String?
    private var lastSentTime: TimeInterval = 0
    private var lastDiagSummary: String?
    private var lastScanTime: TimeInterval = 0
    private var pendingWorkItem: DispatchWorkItem?
    private var pendingScanDeadline: TimeInterval = 0
    private var pendingRequestsFrame: Bool = false
    private var ncPendingWorkItem: DispatchWorkItem?
    private var lastBannerState: AXControlScanner.NotificationBannerState?
    private var lastBrowserHostKey: String?
    private var fallbackTimer: DispatchSourceTimer?
    private var workspaceObserver: NSObjectProtocol?
    private var observerAttached: Bool = false

    // Background CFRunLoop thread state for AXObserver (protected by observerLock).
    private let observerLock = NSLock()
    private var registryToken: UInt = 0
    private var observerThread: Thread?
    private var observerRunLoop: CFRunLoop?
    private var activeObserver: AXObserver?
    private var activeObserverSource: CFRunLoopSource?
    private var activeObservedPid: pid_t = 0
    private var ncObserver: AXObserver?
    private var ncObserverSource: CFRunLoopSource?
    private var ncObservedPid: pid_t = 0
    private var observerGeneration: UInt64 = 0

    deinit {
        pendingWorkItem?.cancel()
        ncPendingWorkItem?.cancel()
        if let obs = workspaceObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(obs)
        }
        fallbackTimer?.cancel()
        stopObserverThread()
    }

    func setEnabled(_ enabled: Bool) {
        stateLock.lock()
        _isEnabled = enabled
        stateLock.unlock()

        queue.async { [weak self] in
            guard let self else { return }
            if self.enabled == enabled { return }
            self.enabled = enabled
            if enabled {
                self.startObserverThread()
                self.installObserversLocked()
                self.attachObserverToFrontmostAppLocked()
                self.attachNotificationCenterObserverLocked()
                self.scheduleScanLocked(delay: Self.coalesceDebounceSeconds, requestFrame: false)
                self.scheduleNotificationCenterCheckLocked(delay: Self.coalesceDebounceSeconds)
            } else {
                self.pendingWorkItem?.cancel()
                self.pendingWorkItem = nil
                self.pendingScanDeadline = 0
                self.ncPendingWorkItem?.cancel()
                self.ncPendingWorkItem = nil
                self.pendingRequestsFrame = false
                self.removeObserversLocked()
                self.stopObserverThread()
                self.observerAttached = false
                self.lastSentDigest = nil
                self.lastSentTime = 0
                self.lastBannerState = nil
                self.lastBrowserHostKey = nil
            }
        }
    }

    func resetDigestAndRefresh(immediate: Bool = false) {
        queue.async { [weak self] in
            guard let self else { return }
            self.lastSentDigest = nil
            self.lastSentTime = 0
            self.lastBannerState = nil
            self.lastBrowserHostKey = nil
            if self.enabled {
                let delay = immediate ? 0.0 : Self.coalesceDebounceSeconds
                self.attachObserverToFrontmostAppLocked()
                self.attachNotificationCenterObserverLocked()
                self.scheduleScanLocked(delay: delay, requestFrame: false)
                self.scheduleNotificationCenterCheckLocked(delay: delay)
            }
        }
    }

    func scheduleRefresh(fromScreenChange: Bool) {
        stateLock.lock()
        let active = _isEnabled
        stateLock.unlock()
        guard active else { return }

        queue.async { [weak self] in
            guard let self, self.enabled else { return }
            if fromScreenChange {
                // Never cancel an already-pending AX scan (e.g. an urgent 50 ms sheet/menu push
                // scan) or starve refreshes during continuous screen motion/animations.
                if self.pendingWorkItem != nil {
                    return
                }
                let now = ProcessInfo.processInfo.systemUptime
                if (now - self.lastScanTime) < Self.screenChangeMinIntervalSeconds {
                    return
                }
            }
            self.scheduleScanLocked(
                delay: fromScreenChange ? Self.debounceSeconds : Self.coalesceDebounceSeconds,
                requestFrame: false
            )
        }
    }

    static func shouldReplacePendingScan(
        existingDeadline: TimeInterval?,
        newDeadline: TimeInterval
    ) -> Bool {
        guard let existingDeadline else { return true }
        return newDeadline < existingDeadline
    }

    func stop() {
        setEnabled(false)
    }

    // MARK: - Push AXObserver Handling

    private func handleAXPushNotification(_ notification: String) {
        let isFast = Self.fastNotifications.contains(notification)
        let delay = isFast ? Self.fastDebounceSeconds : Self.coalesceDebounceSeconds
        queue.async { [weak self] in
            guard let self, self.enabled else { return }
            self.scheduleScanLocked(delay: delay, requestFrame: true)
        }
    }

    private func handleNotificationCenterPush() {
        queue.async { [weak self] in
            guard let self, self.enabled else { return }
            self.scheduleNotificationCenterCheckLocked(delay: Self.coalesceDebounceSeconds)
        }
    }

    private func startObserverThread() {
        observerLock.lock()
        if observerThread != nil {
            observerLock.unlock()
            return
        }
        observerGeneration &+= 1
        let gen = observerGeneration
        let token = Self.registerMonitor(self)
        registryToken = token

        let ready = DispatchSemaphore(value: 0)
        let thread = Thread { [weak self] in
            let rl = CFRunLoopGetCurrent()
            let shouldRun: Bool = {
                guard let self else { return false }
                self.observerLock.lock()
                defer { self.observerLock.unlock() }
                guard self.observerGeneration == gen else { return false }
                self.observerRunLoop = rl
                return true
            }()
            guard shouldRun else {
                ready.signal()
                return
            }
            // Attach a dummy keep-alive timer so the run loop stays alive while waiting for observers.
            let keepAlive = CFRunLoopTimerCreateWithHandler(
                kCFAllocatorDefault,
                CFAbsoluteTimeGetCurrent() + 3600.0,
                3600.0,
                0,
                0
            ) { _ in }
            if let keepAlive {
                CFRunLoopAddTimer(rl, keepAlive, .defaultMode)
            }
            ready.signal()
            CFRunLoopRun()
            if let keepAlive {
                CFRunLoopRemoveTimer(rl, keepAlive, .defaultMode)
            }
        }
        thread.name = "com.google.adk.computer-use.mac.axobserver"
        thread.qualityOfService = .utility
        observerThread = thread
        observerLock.unlock()

        thread.start()
        _ = ready.wait(timeout: .now() + 0.5)
    }

    private func stopObserverThread() {
        observerLock.lock()
        observerGeneration &+= 1
        let rl = observerRunLoop
        let oldObserver = activeObserver
        let oldSource = activeObserverSource
        let oldNCObserver = ncObserver
        let oldNCSource = ncObserverSource
        let token = registryToken
        observerRunLoop = nil
        observerThread = nil
        activeObserver = nil
        activeObserverSource = nil
        activeObservedPid = 0
        ncObserver = nil
        ncObserverSource = nil
        ncObservedPid = 0
        registryToken = 0
        observerLock.unlock()

        if token != 0 {
            Self.unregisterMonitor(token: token)
        }
        if let rl {
            CFRunLoopPerformBlock(rl, CFRunLoopMode.defaultMode.rawValue) {
                if let oldSource {
                    CFRunLoopRemoveSource(rl, oldSource, .defaultMode)
                }
                if let oldNCSource {
                    CFRunLoopRemoveSource(rl, oldNCSource, .defaultMode)
                }
                _ = oldObserver
                _ = oldNCObserver
                CFRunLoopStop(rl)
            }
            CFRunLoopWakeUp(rl)
        }
    }

    private func attachNotificationCenterObserverLocked() {
        guard AXIsProcessTrusted() else { return }
        guard let ncApp = NSRunningApplication.runningApplications(
            withBundleIdentifier: "com.apple.notificationcenterui"
        ).first(where: { !$0.isTerminated && $0.processIdentifier > 0 }) else {
            return
        }
        let pid = ncApp.processIdentifier

        observerLock.lock()
        let alreadyAttached = (ncObservedPid == pid && ncObserver != nil)
        let rl = observerRunLoop
        let token = registryToken
        observerLock.unlock()
        if alreadyAttached { return }
        guard let rl, token != 0 else { return }

        var created: AXObserver?
        guard AXObserverCreate(pid, Self.ncObserverCallback, &created) == .success,
              let observer = created
        else {
            return
        }
        let ncElement = AXUIElementCreateApplication(pid)
        AXUIElementSetMessagingTimeout(ncElement, AXControlScanner.perElementTimeoutSeconds)
        let refcon = UnsafeMutableRawPointer(bitPattern: token)

        var added = 0
        for notif in Self.ncObservedNotifications {
            let err = AXObserverAddNotification(observer, ncElement, notif as CFString, refcon)
            if err == .success || err == .notificationAlreadyRegistered {
                added += 1
            }
        }
        guard added > 0 else { return }

        let newSource = AXObserverGetRunLoopSource(observer)
        observerLock.lock()
        let prevObs = ncObserver
        let prevSrc = ncObserverSource
        ncObserver = observer
        ncObserverSource = newSource
        ncObservedPid = pid
        observerLock.unlock()

        CFRunLoopPerformBlock(rl, CFRunLoopMode.defaultMode.rawValue) {
            if let prevSrc {
                CFRunLoopRemoveSource(rl, prevSrc, .defaultMode)
            }
            _ = prevObs
            CFRunLoopAddSource(rl, newSource, .defaultMode)
        }
        CFRunLoopWakeUp(rl)
    }

    private func scheduleNotificationCenterCheckLocked(delay: TimeInterval) {
        ncPendingWorkItem?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self, self.enabled else { return }
            self.ncPendingWorkItem = nil
            let displayID = self.displayIDProvider?()
            let detected = AXControlScanner.inspectNotificationCenterBanner(displayId: displayID)
            let state = detected ?? AXControlScanner.NotificationBannerState(
                present: false,
                sourceApp: "NotificationCenter",
                x: 0,
                y: 0,
                w: 0,
                h: 0
            )
            if self.lastBannerState == nil && !state.present {
                self.lastBannerState = state
                return
            }
            guard self.lastBannerState != state else { return }
            self.lastBannerState = state
            self.onNotificationBannerChanged?(state)
        }
        ncPendingWorkItem = work
        queue.asyncAfter(deadline: .now() + delay, execute: work)
    }

    private func attachObserverToFrontmostAppLocked() {
        guard AXIsProcessTrusted() else {
            observerAttached = false
            return
        }
        let ownPid = ProcessInfo.processInfo.processIdentifier
        guard let front = NSWorkspace.shared.frontmostApplication,
              !front.isTerminated,
              front.processIdentifier > 0
        else {
            return
        }
        let pid = front.processIdentifier
        if pid == ownPid {
            // Keep existing observer intact when ComputerUse's own HUD briefly activates.
            return
        }
        if let bundleId = front.bundleIdentifier,
           InputInjector.denylistedBundleIds.contains(bundleId)
        {
            detachActiveObserver()
            observerAttached = false
            return
        }

        observerLock.lock()
        let alreadyAttached = (activeObservedPid == pid && activeObserver != nil)
        let rl = observerRunLoop
        let token = registryToken
        observerLock.unlock()
        if alreadyAttached {
            observerAttached = true
            return
        }
        guard let rl, token != 0 else {
            observerAttached = false
            return
        }

        var createdObserver: AXObserver?
        guard AXObserverCreate(pid, Self.axObserverCallback, &createdObserver) == .success,
              let observer = createdObserver
        else {
            detachActiveObserver()
            observerAttached = false
            return
        }

        let appElement = AXUIElementCreateApplication(pid)
        AXUIElementSetMessagingTimeout(appElement, AXControlScanner.perElementTimeoutSeconds)
        let refcon = UnsafeMutableRawPointer(bitPattern: token)

        var addedCount = 0
        for notif in Self.observedNotifications {
            let err = AXObserverAddNotification(observer, appElement, notif as CFString, refcon)
            if err == .success || err == .notificationAlreadyRegistered {
                addedCount += 1
            }
        }

        guard addedCount > 0 else {
            detachActiveObserver()
            observerAttached = false
            return
        }

        let newSource = AXObserverGetRunLoopSource(observer)

        observerLock.lock()
        let prevObserver = activeObserver
        let prevSource = activeObserverSource
        activeObserver = observer
        activeObserverSource = newSource
        activeObservedPid = pid
        observerLock.unlock()

        CFRunLoopPerformBlock(rl, CFRunLoopMode.defaultMode.rawValue) {
            if let prevSource {
                CFRunLoopRemoveSource(rl, prevSource, .defaultMode)
            }
            _ = prevObserver
            CFRunLoopAddSource(rl, newSource, .defaultMode)
        }
        CFRunLoopWakeUp(rl)
        observerAttached = true
    }

    private func detachActiveObserver() {
        observerLock.lock()
        let rl = observerRunLoop
        let prevObserver = activeObserver
        let prevSource = activeObserverSource
        activeObserver = nil
        activeObserverSource = nil
        activeObservedPid = 0
        observerLock.unlock()

        guard let rl, let prevSource else { return }
        CFRunLoopPerformBlock(rl, CFRunLoopMode.defaultMode.rawValue) {
            CFRunLoopRemoveSource(rl, prevSource, .defaultMode)
            _ = prevObserver
        }
        CFRunLoopWakeUp(rl)
    }

    // MARK: - Internal Scheduling (queue-isolated)

    private func installObserversLocked() {
        if workspaceObserver == nil {
            workspaceObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.didActivateApplicationNotification,
                object: nil,
                queue: nil
            ) { [weak self] _ in
                self?.queue.async { [weak self] in
                    guard let self, self.enabled else { return }
                    self.attachObserverToFrontmostAppLocked()
                    self.scheduleScanLocked(delay: Self.coalesceDebounceSeconds, requestFrame: true)
                }
            }
        }
        if fallbackTimer == nil {
            // Slow 10 s safety fallback ONLY active when AXObserver fails to attach for an app.
            let timer = DispatchSource.makeTimerSource(queue: queue)
            timer.schedule(
                deadline: .now() + Self.fallbackCheckIntervalSeconds,
                repeating: Self.fallbackCheckIntervalSeconds,
                leeway: .seconds(1)
            )
            timer.setEventHandler { [weak self] in
                guard let self, self.enabled else { return }
                guard !self.observerAttached else { return }
                let now = ProcessInfo.processInfo.systemUptime
                if self.pendingWorkItem == nil,
                   (now - self.lastScanTime) >= Self.fallbackCheckIntervalSeconds * 0.8
                {
                    self.performScanLocked()
                }
            }
            timer.resume()
            fallbackTimer = timer
        }
    }

    private func removeObserversLocked() {
        if let obs = workspaceObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(obs)
            workspaceObserver = nil
        }
        if let timer = fallbackTimer {
            timer.cancel()
            fallbackTimer = nil
        }
    }

    private func scheduleScanLocked(delay: TimeInterval, requestFrame: Bool) {
        if requestFrame {
            pendingRequestsFrame = true
        }
        let clampedDelay = max(0.0, delay)
        let targetDeadline = ProcessInfo.processInfo.systemUptime + clampedDelay
        if pendingWorkItem != nil,
           !Self.shouldReplacePendingScan(existingDeadline: pendingScanDeadline, newDeadline: targetDeadline)
        {
            return
        }
        pendingWorkItem?.cancel()
        pendingScanDeadline = targetDeadline
        let work = DispatchWorkItem { [weak self] in
            guard let self, self.enabled else { return }
            self.pendingWorkItem = nil
            self.pendingScanDeadline = 0
            let shouldRequestFrame = self.pendingRequestsFrame
            self.pendingRequestsFrame = false
            self.performScanLocked()
            if shouldRequestFrame {
                self.onUrgentUIEvent?()
            }
        }
        pendingWorkItem = work
        queue.asyncAfter(deadline: .now() + clampedDelay, execute: work)
    }

    private func performScanLocked() {
        guard enabled else { return }
        lastScanTime = ProcessInfo.processInfo.systemUptime
        let displayID = displayIDProvider?()
        let captureRegion = captureRegionProvider?()
        if let snapshot = AXControlScanner.scanForegroundSnapshot(
            displayId: displayID,
            captureRegion: captureRegion
        ) {
            // Log diagnostics only on app switch or 0 <-> >0 control transitions (not every DOM repaint).
            let hasControls = !snapshot.controls.isEmpty
            let diagKey = "ok app=\(snapshot.app) has=\(hasControls)"
            if diagKey != lastDiagSummary {
                lastDiagSummary = diagKey
                onScanDiagnostic?("ok app=\(snapshot.app) controls=\(snapshot.controls.count) \(snapshot.statsSummary)")
            }
            if snapshot.digest != lastSentDigest || (lastScanTime - lastSentTime) >= 10.0 {
                lastSentDigest = snapshot.digest
                lastSentTime = lastScanTime
                onSnapshotChanged?(snapshot)
            }
        } else {
            let frontName = NSWorkspace.shared.frontmostApplication?.localizedName ?? "none"
            let diag = "nil front=\(frontName) trusted=\(AXIsProcessTrusted())"
            if diag != lastDiagSummary {
                lastDiagSummary = diag
                onScanDiagnostic?(diag)
            }
        }

        // Check sanitized browser host changes (host ONLY, never path/query).
        if let front = NSWorkspace.shared.frontmostApplication,
           !front.isTerminated,
           front.processIdentifier != ProcessInfo.processInfo.processIdentifier,
           let bundleId = front.bundleIdentifier,
           AXControlScanner.isBrowserBundleId(bundleId),
           let host = AXControlScanner.readFrontmostBrowserHost()
        {
            let key = "\(bundleId)|\(host)"
            if key != lastBrowserHostKey {
                lastBrowserHostKey = key
                let appName = front.localizedName ?? bundleId
                onBrowserHostChanged?(appName, bundleId, host)
            }
        }
    }
}
