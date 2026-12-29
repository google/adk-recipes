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
import Carbon
import CoreGraphics
import Foundation

/// Background Accessibility & per-PID event execution (opt-in via `ADK_COMPUTER_USE_BG_AX=1`).
///
/// Acts directly on a target application's Accessibility tree or posts keyboard events
/// directly to a target PID without moving the user's cursor or stealing focus:
/// - Scoped `0.15 s` per-element / per-app AX messaging timeout (NEVER mutating
///   `AXUIElementCreateSystemWide()`).
/// - Strictly refuses `AXSecureTextField`, active macOS Secure Event Input, self-targeting,
///   and denylisted password/keychain applications.
/// - Performs a bounded `<= 200 ms` read-back check after AX text writes so apps that
///   silently ignore AX writes (e.g., Chromium/Electron surfaces) cleanly return `false`
///   and let the caller fall back to `CGEvent`.
enum BackgroundAXExecutor {
    /// Scoped per-element / per-app AX messaging timeout (seconds).
    static let axMessagingTimeoutSeconds: Float = 0.15
    /// Hard wall-clock ceiling for post-write AX read-back verification (200 ms).
    static let readBackBudgetSeconds: TimeInterval = 0.20
    /// Polling cadence during bounded AX read-back verification (15 ms).
    private static let readBackPollIntervalMicroseconds: useconds_t = 15_000
    /// Upper bound on document length copied via `kAXValueAttribute` during read-back.
    private static let maxFullValueReadChars: Int = 8_192

    static let userDefaultsEnabledKey = "adk_computer_use.background_ax"

    private final class EnabledStateBox: @unchecked Sendable {
        private let lock = NSLock()
        private var overrideValue: Bool?

        init() {
            if !BackgroundAXExecutor.hasEnvironmentOverride,
               let stored = UserDefaults.standard.object(forKey: BackgroundAXExecutor.userDefaultsEnabledKey) as? Bool
            {
                self.overrideValue = stored
            }
        }

        func getOverride() -> Bool? {
            lock.lock()
            defer { lock.unlock() }
            return overrideValue
        }

        func setOverride(_ value: Bool) {
            lock.lock()
            overrideValue = value
            lock.unlock()
        }
    }

    private final class BackgroundTargetBox: @unchecked Sendable {
        private let lock = NSLock()
        private var targetPid: pid_t?

        func get() -> pid_t? {
            lock.lock()
            defer { lock.unlock() }
            return targetPid
        }

        func set(_ pid: pid_t?) {
            lock.lock()
            targetPid = pid
            lock.unlock()
        }
    }

    private static let enabledState = EnabledStateBox()
    private static let backgroundTargetState = BackgroundTargetBox()

    /// Records the PID of the most recent successful background pointer target so
    /// subsequent `type_text` / `press_key` actions route to that app instead of
    /// typing into the user's unrelated frontmost application.
    static func recordBackgroundTargetPid(_ pid: pid_t) {
        guard pid > 0, pid != ProcessInfo.processInfo.processIdentifier else {
            backgroundTargetState.set(nil)
            return
        }
        backgroundTargetState.set(pid)
    }

    static func clearBackgroundTargetPid() {
        backgroundTargetState.set(nil)
    }

    /// Returns the last background-clicked PID if background AX is enabled and the
    /// process is still running and allowed; clears stale/exited/denylisted targets.
    static func currentBackgroundTargetPid() -> pid_t? {
        guard isEnabled, let pid = backgroundTargetState.get() else {
            return nil
        }
        guard isAllowedTargetPid(pid) else {
            backgroundTargetState.set(nil)
            return nil
        }
        return pid
    }

    /// Pure target selector for background keyboard routing (exposed for unit tests).
    static func resolveKeyboardTargetPid(
        backgroundPid: pid_t?,
        frontmostPid: pid_t?,
        isAllowed: (pid_t) -> Bool
    ) -> (pid: pid_t, isBackgroundTarget: Bool)? {
        if let bg = backgroundPid, isAllowed(bg) {
            return (bg, true)
        }
        if let front = frontmostPid, isAllowed(front) {
            return (front, false)
        }
        return nil
    }

    /// Returns `true` when `ADK_COMPUTER_USE_BG_AX` is explicitly set in the process environment.
    static var hasEnvironmentOverride: Bool {
        guard let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_BG_AX"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
        else {
            return false
        }
        return !raw.isEmpty
    }

    /// Opt-in environment flag (`ADK_COMPUTER_USE_BG_AX=1`) enabling background AX/PID execution.
    static var isEnabledByEnvironment: Bool {
        guard let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_BG_AX"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        else {
            return false
        }
        return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
    }

    /// Runtime-toggleable background AX/PID execution setting (persisted in
    /// `UserDefaults.standard` with `ADK_COMPUTER_USE_BG_AX` env-var fallback).
    static var isEnabled: Bool {
        if let override = enabledState.getOverride() {
            return override
        }
        return isEnabledByEnvironment
    }

    static func setEnabled(_ enabled: Bool, persist: Bool = true) {
        enabledState.setOverride(enabled)
        if !enabled {
            clearBackgroundTargetPid()
        }
        if persist {
            UserDefaults.standard.set(enabled, forKey: userDefaultsEnabledKey)
        }
    }

    /// Returns the focused `AXUIElement` inside the target process using a scoped `0.15 s`
    /// application element timeout (never mutating `AXUIElementCreateSystemWide()`).
    static func focusedElement(for pid: pid_t) -> AXUIElement? {
        guard isAllowedTargetPid(pid) else { return nil }

        let appElement = AXUIElementCreateApplication(pid)
        AXUIElementSetMessagingTimeout(appElement, axMessagingTimeoutSeconds)

        var focusedRef: CFTypeRef?
        let status = AXUIElementCopyAttributeValue(
            appElement,
            kAXFocusedUIElementAttribute as CFString,
            &focusedRef
        )
        guard status == .success,
              let raw = focusedRef,
              CFGetTypeID(raw) == AXUIElementGetTypeID()
        else {
            return nil
        }

        let element = unsafeBitCast(raw, to: AXUIElement.self)
        AXUIElementSetMessagingTimeout(element, axMessagingTimeoutSeconds)
        return element
    }

    enum AXTextInsertOutcome: String, Equatable, Sendable {
        case inserted
        case notSupported
        case uncertain
    }

    /// Maps an `AXUIElementSetAttributeValue` status and read-back verification result
    /// into a 3-state outcome mirroring `AXPressOutcome` / `AXSelectedTextInsertOutcome`.
    /// Callers fall back to `CGEvent` ONLY on `.notSupported` (unsupported attribute or
    /// read-back explicitly confirmed the control ignored the write) and NEVER double-type
    /// on `.uncertain` (e.g. `.cannotComplete` timeout or unreadable post-write state).
    static func classifyAXWriteResult(
        setStatus: AXError,
        verifiedChanged: Bool,
        confirmedUnchanged: Bool
    ) -> AXTextInsertOutcome {
        switch setStatus {
        case .success:
            if verifiedChanged {
                return .inserted
            }
            return confirmedUnchanged ? .notSupported : .uncertain
        case .attributeUnsupported, .actionUnsupported, .notImplemented, .noValue,
             .illegalArgument, .invalidUIElement, .apiDisabled:
            return .notSupported
        case .cannotComplete, .failure:
            return .uncertain
        default:
            return .uncertain
        }
    }

    /// Types `text` directly into `element` via Accessibility (`kAXSelectedTextAttribute`,
    /// falling back to `kAXValueAttribute`) without moving the cursor or stealing focus.
    ///
    /// - Enforces a scoped `0.15 s` timeout on `element` (never `systemWide`).
    /// - Refuses `AXSecureTextField`, Secure Event Input, self PID, and denylisted apps.
    /// - Returns a 3-state `AXTextInsertOutcome` so callers fall back to `CGEvent` ONLY on
    ///   `.notSupported` (e.g. Chromium/Electron confirming unchanged value) and never
    ///   double-type on `.uncertain` (e.g. `.cannotComplete` timeout or unreadable read-back).
    static func typeTextViaAX(_ text: String, pid: pid_t, element: AXUIElement) -> AXTextInsertOutcome {
        guard !text.isEmpty else { return .notSupported }
        guard isAllowedTargetPid(pid) else { return .notSupported }
        guard !IsSecureEventInputEnabled() else { return .notSupported }

        // Scope AX IPC timeout strictly to this element (NEVER systemWide).
        AXUIElementSetMessagingTimeout(element, axMessagingTimeoutSeconds)

        // Verify element ownership when reported by AX.
        var elementPid: pid_t = 0
        if AXUIElementGetPid(element, &elementPid) == .success, elementPid > 0 {
            guard elementPid == pid, isAllowedTargetPid(elementPid) else {
                return .notSupported
            }
        }

        // Refuse password / secure fields unconditionally.
        let role = copyStringAttribute(element, kAXRoleAttribute as CFString)
        let subrole = copyStringAttribute(element, kAXSubroleAttribute as CFString)
        if role == "AXSecureTextField" || subrole == "AXSecureTextField" {
            return .notSupported
        }

        let utf16Count = text.utf16.count
        let beforeCount = copyIntAttribute(element, kAXNumberOfCharactersAttribute as CFString)
        let beforeRange = copySelectedRange(element)
        let canReadFullValue = (beforeCount == nil) || ((beforeCount ?? 0) <= maxFullValueReadChars)
        let beforeValue: String? = canReadFullValue
            ? copyStringAttribute(element, kAXValueAttribute as CFString)
            : nil

        let overallDeadline = ProcessInfo.processInfo.systemUptime + readBackBudgetSeconds

        // Strategy 1: `kAXSelectedTextAttribute` inserts at caret / replaces current selection
        // cleanly without overwriting surrounding text.
        if isAttributeSettable(element, kAXSelectedTextAttribute as CFString) {
            let setStatus = AXUIElementSetAttributeValue(
                element,
                kAXSelectedTextAttribute as CFString,
                text as CFString
            )
            if setStatus == .success {
                let selectedTextDeadline = min(
                    overallDeadline,
                    ProcessInfo.processInfo.systemUptime + (readBackBudgetSeconds * 0.6)
                )
                if verifySelectedTextWrite(
                    element: element,
                    insertedText: text,
                    insertedUTF16Count: utf16Count,
                    beforeCount: beforeCount,
                    beforeRange: beforeRange,
                    beforeValue: beforeValue,
                    canReadFullValue: canReadFullValue,
                    deadline: selectedTextDeadline
                ) {
                    return .inserted
                }
                let confirmedUnchanged = isElementConfirmedUnchanged(
                    element: element,
                    beforeCount: beforeCount,
                    beforeValue: beforeValue,
                    canReadFullValue: canReadFullValue
                )
                let outcome = classifyAXWriteResult(
                    setStatus: setStatus,
                    verifiedChanged: false,
                    confirmedUnchanged: confirmedUnchanged
                )
                if outcome == .uncertain {
                    return .uncertain
                }
            } else {
                let outcome = classifyAXWriteResult(
                    setStatus: setStatus,
                    verifiedChanged: false,
                    confirmedUnchanged: false
                )
                if outcome == .uncertain {
                    return .uncertain
                }
            }
        }

        // Strategy 2: `kAXValueAttribute` for controls that don't expose or honor
        // `kAXSelectedTextAttribute`, strictly bounded within the remaining 200 ms budget.
        guard ProcessInfo.processInfo.systemUptime < overallDeadline,
              isAttributeSettable(element, kAXValueAttribute as CFString),
              let desiredValue = computeDesiredValue(
                  insertedText: text,
                  beforeValue: beforeValue,
                  beforeCount: beforeCount,
                  beforeRange: beforeRange
              )
        else {
            return .notSupported
        }

        let valueStatus = AXUIElementSetAttributeValue(
            element,
            kAXValueAttribute as CFString,
            desiredValue as CFString
        )
        guard valueStatus == .success else {
            return classifyAXWriteResult(
                setStatus: valueStatus,
                verifiedChanged: false,
                confirmedUnchanged: false
            )
        }

        if verifyValueWrite(
            element: element,
            desiredValue: desiredValue,
            insertedText: text,
            beforeValue: beforeValue,
            deadline: overallDeadline
        ) {
            advanceCaretIfPossible(
                element: element,
                beforeRange: beforeRange,
                beforeValue: beforeValue,
                insertedUTF16Count: utf16Count,
                desiredValueUTF16Count: desiredValue.utf16.count
            )
            return .inserted
        }

        let confirmedUnchanged = isElementConfirmedUnchanged(
            element: element,
            beforeCount: beforeCount,
            beforeValue: beforeValue,
            canReadFullValue: canReadFullValue
        )
        return classifyAXWriteResult(
            setStatus: valueStatus,
            verifiedChanged: false,
            confirmedUnchanged: confirmedUnchanged
        )
    }

    /// Returns `true` only when post-write AX read-back succeeded and explicitly matched
    /// the pre-write text/character count (e.g. Chromium/Electron silently ignoring AX writes).
    private static func isElementConfirmedUnchanged(
        element: AXUIElement,
        beforeCount: Int?,
        beforeValue: String?,
        canReadFullValue: Bool
    ) -> Bool {
        if canReadFullValue,
           let beforeValue,
           let afterValue = copyStringAttribute(element, kAXValueAttribute as CFString)
        {
            return afterValue == beforeValue
        }
        if let beforeCount,
           let afterCount = copyIntAttribute(element, kAXNumberOfCharactersAttribute as CFString)
        {
            return afterCount == beforeCount
        }
        return false
    }

    /// Posts a keyDown + keyUp pair directly to `pid` via `CGEvent.postToPid(_:)` without
    /// moving the user's cursor or stealing window focus.
    ///
    /// Active only when `ADK_COMPUTER_USE_BG_AX=1` (`BackgroundAXExecutor.isEnabled == true`).
    /// Returns `false` when disabled, blocked by safety guards, or for HID media sentinel keys
    /// so the caller falls back to standard foreground event posting.
    static func postKeyToPid(
        _ keyCode: CGKeyCode,
        flags: CGEventFlags = [],
        pid: pid_t
    ) -> Bool {
        guard isEnabled else { return false }
        guard isAllowedTargetPid(pid) else { return false }
        guard !IsSecureEventInputEnabled() else { return false }
        // Only real macOS virtual keycodes (0..127); HID media keys stay on the system tap.
        guard keyCode <= 0x7F else { return false }

        guard let source = CGEventSource(stateID: .privateState) else {
            return false
        }
        source.localEventsSuppressionInterval = 0.0

        guard let down = CGEvent(keyboardEventSource: source, virtualKey: keyCode, keyDown: true),
              let up = CGEvent(keyboardEventSource: source, virtualKey: keyCode, keyDown: false)
        else {
            return false
        }

        if !flags.isEmpty {
            down.flags = flags
            up.flags = flags
        }

        down.setIntegerValueField(.eventSourceUserData, value: InputInjector.computerUseEventTag)
        up.setIntegerValueField(.eventSourceUserData, value: InputInjector.computerUseEventTag)

        var postedUp = false
        down.postToPid(pid)
        defer {
            if !postedUp {
                up.postToPid(pid)
            }
        }
        usleep(6_000)
        up.postToPid(pid)
        postedUp = true
        return true
    }

    /// Posts a UTF-16 Unicode chunk directly to `pid` via `CGEvent.postToPid(_:)` so
    /// background typing into apps that ignore AX text writes still targets the clicked
    /// background process instead of leaking keystrokes into the user's frontmost app.
    static func postUnicodeChunkToPid(
        _ chunk: [UniChar],
        pid: pid_t
    ) -> Bool {
        guard isEnabled else { return false }
        guard !chunk.isEmpty else { return false }
        guard isAllowedTargetPid(pid) else { return false }
        guard !IsSecureEventInputEnabled() else { return false }

        guard let source = CGEventSource(stateID: .privateState) else {
            return false
        }
        source.localEventsSuppressionInterval = 0.0

        guard let down = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: true),
              let up = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: false)
        else {
            return false
        }

        down.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
        up.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
        down.setIntegerValueField(.eventSourceUserData, value: InputInjector.computerUseEventTag)
        up.setIntegerValueField(.eventSourceUserData, value: InputInjector.computerUseEventTag)

        var postedUp = false
        down.postToPid(pid)
        defer {
            if !postedUp {
                up.postToPid(pid)
            }
        }
        up.postToPid(pid)
        postedUp = true
        return true
    }

    /// Private CoreGraphics window-routing fields stamped on `CGEvent.postToPid(_:)`
    /// pointer events so Cocoa/AppKit routes background clicks/drags/scrolls to the exact
    /// target window without moving the physical cursor or stealing focus.
    private static let cgEventWindowUnderMouseField = CGEventField(rawValue: 91)
    private static let cgEventWindowUnderMouseHandlerField = CGEventField(rawValue: 92)
    /// Maximum ancestor hops when searching for an enclosing `AXScrollArea` / scrollbar.
    private static let maxScrollAncestorDepth = 12
    /// Normal app windows (0), floating palettes (3), modal panels (8), and sheets (< 20).
    static let maxBackgroundPanelLayer = 19

    /// Resolves the topmost on-screen app/panel `CGWindowID` at `point` (verifying against
    /// `pid` when supplied) via `CGWindowListCopyWindowInfo` (0 extra permissions, ~0.2 ms).
    /// Skips system chrome and non-denylisted display-spanning overlays at `layer >= 20`,
    /// and fails closed (returns `nil`) if the topmost real window belongs to a
    /// different/denylisted app or sits at a menu/popover layer (`>= 20`).
    static func resolveWindowAt(
        point: CGPoint,
        pid: pid_t? = nil
    ) -> (pid: pid_t, windowID: CGWindowID, bounds: CGRect)? {
        let selfPid = ProcessInfo.processInfo.processIdentifier
        guard let infoList = CGWindowListCopyWindowInfo(
            [.optionOnScreenOnly, .excludeDesktopElements],
            kCGNullWindowID
        ) as? [[String: Any]] else {
            return nil
        }

        return parseTopmostWindowAt(
            point: point,
            in: infoList,
            excludingPid: selfPid,
            expectedPid: pid,
            isAllowedPid: isAllowedTargetPid
        )
    }

    /// Pure topmost window resolver over a `CGWindowListCopyWindowInfo` snapshot (exposed for tests).
    static func parseTopmostWindowAt(
        point: CGPoint,
        in infoList: [[String: Any]],
        excludingPid selfPid: pid_t,
        expectedPid: pid_t? = nil,
        displayBoundsList: [CGRect]? = nil,
        bundleIdForPid: (pid_t) -> String? = { pid in
            NSRunningApplication(processIdentifier: pid)?.bundleIdentifier
        },
        isAllowedPid: (pid_t) -> Bool
    ) -> (pid: pid_t, windowID: CGWindowID, bounds: CGRect)? {
        let displays = displayBoundsList ?? AXControlScanner.activeDisplayBoundsList()
        var pidBundleCache: [pid_t: String?] = [:]
        for info in infoList {
            guard let layer = (info[kCGWindowLayer as String] as? NSNumber)?.intValue,
                  layer >= 0,
                  let ownerPid = (info[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value,
                  ownerPid > 0,
                  ownerPid != selfPid,
                  let boundsDict = info[kCGWindowBounds as String] as? [String: Any],
                  let bounds = CGRect(dictionaryRepresentation: boundsDict as CFDictionary),
                  bounds.width >= 1,
                  bounds.height >= 1,
                  bounds.contains(point)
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
            if AXControlScanner.isSystemChromeWindow(ownerName: ownerName, bundleId: bundleId) {
                continue
            }
            let alpha = (info[kCGWindowAlpha as String] as? NSNumber)?.doubleValue ?? 1.0
            guard alpha > 0.01 else { continue }

            // Skip non-denylisted display-spanning click-through overlays at layer >= 20
            // (matching AXControlScanner.parseOnScreenWindows).
            if layer >= 20 {
                let isOwnerDenylisted = bundleId.map { InputInjector.denylistedBundleIds.contains($0) } ?? false
                if !isOwnerDenylisted && AXControlScanner.isDisplaySpanningOverlay(bounds: bounds, displayBoundsList: displays) {
                    continue
                }
            }

            // We found the topmost visible non-chrome window covering `point`.
            // Never fall through to a window underneath if this window fails layer, PID, or denylist checks.
            guard layer <= maxBackgroundPanelLayer,
                  let windowNum = (info[kCGWindowNumber as String] as? NSNumber)?.uint32Value,
                  windowNum > 0
            else {
                return nil
            }
            if let expectedPid, ownerPid != expectedPid {
                return nil
            }
            guard isAllowedPid(ownerPid) else {
                return nil
            }
            return (pid: ownerPid, windowID: CGWindowID(windowNum), bounds: bounds)
        }
        return nil
    }

    /// Posts a background mouse click (single/double/triple, left or right) directly to
    /// `pid` via `CGEvent.postToPid(_:)`, resolving the target app's layer-0 `CGWindowID`
    /// at `point` via `CGWindowListCopyWindowInfo` and stamping `CGEventField(rawValue: 91)`
    /// and `92`.
    ///
    /// Active only when `BackgroundAXExecutor.isEnabled == true`. Returns `false` when
    /// disabled, blocked by safety guards, or no layer-0 window for `pid` covers `point`
    /// so the caller cleanly falls back to standard foreground `CGEvent` posting.
    static func postMouseToPid(
        pid: pid_t,
        point: CGPoint,
        button: MouseButtonKind = .left,
        clickCount: Int = 1,
        modifiers: CGEventFlags = [],
        windowID: CGWindowID? = nil
    ) -> Bool {
        guard isEnabled else { return false }
        guard isAllowedTargetPid(pid) else { return false }
        guard !IsSecureEventInputEnabled() else { return false }

        let resolvedWindowID: CGWindowID
        if let windowID, windowID > 0 {
            resolvedWindowID = windowID
        } else if let hit = resolveWindowAt(point: point, pid: pid) {
            resolvedWindowID = hit.windowID
        } else {
            return false
        }

        guard let source = CGEventSource(stateID: .privateState) else {
            return false
        }
        source.localEventsSuppressionInterval = 0.0

        let downType: CGEventType = (button == .right) ? .rightMouseDown : .leftMouseDown
        let upType: CGEventType = (button == .right) ? .rightMouseUp : .leftMouseUp
        let cgButton: CGMouseButton = (button == .right) ? .right : .left
        let clicks = max(1, min(clickCount, 3))

        for clickIndex in 1...clicks {
            guard let down = CGEvent(
                mouseEventSource: source,
                mouseType: downType,
                mouseCursorPosition: point,
                mouseButton: cgButton
            ),
                  let up = CGEvent(
                mouseEventSource: source,
                mouseType: upType,
                mouseCursorPosition: point,
                mouseButton: cgButton
            )
            else {
                return false
            }

            down.setIntegerValueField(.mouseEventClickState, value: Int64(clickIndex))
            up.setIntegerValueField(.mouseEventClickState, value: Int64(clickIndex))
            stampBackgroundMouseFields(down, windowID: resolvedWindowID, modifiers: modifiers)
            stampBackgroundMouseFields(up, windowID: resolvedWindowID, modifiers: modifiers)

            var postedUp = false
            down.postToPid(pid)
            defer {
                if !postedUp {
                    up.postToPid(pid)
                }
            }
            usleep(8_000)
            up.postToPid(pid)
            postedUp = true
            if clickIndex < clicks {
                usleep(15_000)
            }
        }
        recordBackgroundTargetPid(pid)
        return true
    }

    /// Posts a background left-button drag directly to `pid` via `CGEvent.postToPid(_:)`
    /// with `CGEventField(rawValue: 91)` and `92` stamped on every event and guaranteed
    /// mouse-up release on exit.
    static func postDragToPid(
        pid: pid_t,
        from start: CGPoint,
        to end: CGPoint,
        steps: Int = 12,
        windowID: CGWindowID? = nil
    ) -> Bool {
        guard isEnabled else { return false }
        guard isAllowedTargetPid(pid) else { return false }
        guard !IsSecureEventInputEnabled() else { return false }

        let resolvedWindowID: CGWindowID
        if let windowID, windowID > 0 {
            resolvedWindowID = windowID
        } else if let hit = resolveWindowAt(point: start, pid: pid) {
            resolvedWindowID = hit.windowID
        } else {
            return false
        }

        guard let source = CGEventSource(stateID: .privateState) else {
            return false
        }
        source.localEventsSuppressionInterval = 0.0

        guard let down = CGEvent(
            mouseEventSource: source,
            mouseType: .leftMouseDown,
            mouseCursorPosition: start,
            mouseButton: .left
        ),
              let up = CGEvent(
            mouseEventSource: source,
            mouseType: .leftMouseUp,
            mouseCursorPosition: end,
            mouseButton: .left
        )
        else {
            return false
        }

        stampBackgroundMouseFields(down, windowID: resolvedWindowID, modifiers: [])
        stampBackgroundMouseFields(up, windowID: resolvedWindowID, modifiers: [])

        var postedUp = false
        down.postToPid(pid)
        defer {
            if !postedUp {
                up.postToPid(pid)
            }
        }
        usleep(12_000)

        let totalSteps = max(2, min(steps, 24))
        for step in 1...totalSteps {
            let t = CGFloat(step) / CGFloat(totalSteps)
            let pt = CGPoint(
                x: start.x + (end.x - start.x) * t,
                y: start.y + (end.y - start.y) * t
            )
            if let dragged = CGEvent(
                mouseEventSource: source,
                mouseType: .leftMouseDragged,
                mouseCursorPosition: pt,
                mouseButton: .left
            ) {
                stampBackgroundMouseFields(dragged, windowID: resolvedWindowID, modifiers: [])
                dragged.postToPid(pid)
            }
            usleep(6_000)
        }

        up.postToPid(pid)
        postedUp = true
        recordBackgroundTargetPid(pid)
        return true
    }

    /// Posts a background scroll wheel event directly to `pid` via `CGEvent.postToPid(_:)`
    /// stamped with `CGEventField(rawValue: 91)` and `92`.
    static func postScrollToPid(
        pid: pid_t,
        point: CGPoint,
        deltaX: Int,
        deltaY: Int,
        windowID: CGWindowID? = nil
    ) -> Bool {
        guard isEnabled else { return false }
        guard deltaX != 0 || deltaY != 0 else { return false }
        guard isAllowedTargetPid(pid) else { return false }
        guard !IsSecureEventInputEnabled() else { return false }

        let resolvedWindowID: CGWindowID
        if let windowID, windowID > 0 {
            resolvedWindowID = windowID
        } else if let hit = resolveWindowAt(point: point, pid: pid) {
            resolvedWindowID = hit.windowID
        } else {
            return false
        }

        guard let source = CGEventSource(stateID: .privateState) else {
            return false
        }
        source.localEventsSuppressionInterval = 0.0

        guard let scrollEvent = CGEvent(
            scrollWheelEvent2Source: source,
            units: .pixel,
            wheelCount: 2,
            wheel1: Int32(clamping: -deltaY),
            wheel2: Int32(clamping: -deltaX),
            wheel3: 0
        ) else {
            return false
        }
        scrollEvent.location = point
        stampBackgroundMouseFields(scrollEvent, windowID: resolvedWindowID, modifiers: [])
        scrollEvent.postToPid(pid)
        return true
    }

    /// Attempts native Accessibility scrollbar scrolling by updating
    /// `kAXVerticalScrollBarAttribute` / `kAXHorizontalScrollBarAttribute`'s
    /// `kAXValueAttribute` (`0.0...1.0`) directly without moving the user's cursor.
    ///
    /// Uses scoped `0.15 s` per-app/per-element AX timeouts (NEVER `systemWide`) and
    /// verifies read-back change so apps with non-responsive/virtual scrollbars (such as
    /// Chromium/Electron) cleanly return `false` and fall back to synthetic wheel events.
    static func scrollViaAX(
        at point: CGPoint?,
        pid: pid_t? = nil,
        deltaX: Int,
        deltaY: Int
    ) -> Bool {
        guard deltaX != 0 || deltaY != 0 else { return false }
        guard !IsSecureEventInputEnabled() else { return false }

        let targetPid: pid_t
        if let pid {
            targetPid = pid
        } else if let point, let hit = resolveWindowAt(point: point) {
            targetPid = hit.pid
        } else if let frontPid = NSWorkspace.shared.frontmostApplication?.processIdentifier {
            targetPid = frontPid
        } else {
            return false
        }
        guard isAllowedTargetPid(targetPid) else { return false }

        let startElement: AXUIElement?
        if let point {
            let appElement = AXUIElementCreateApplication(targetPid)
            AXUIElementSetMessagingTimeout(appElement, axMessagingTimeoutSeconds)
            var hitElement: AXUIElement?
            if AXUIElementCopyElementAtPosition(
                appElement,
                Float(point.x),
                Float(point.y),
                &hitElement
            ) == .success, let el = hitElement {
                AXUIElementSetMessagingTimeout(el, axMessagingTimeoutSeconds)
                startElement = el
            } else {
                startElement = focusedElement(for: targetPid)
            }
        } else {
            startElement = focusedElement(for: targetPid)
        }
        guard let root = startElement else { return false }

        var movedAny = false

        if deltaY != 0,
           let (scrollArea, vBar) = findEnclosingScrollBar(
               startingAt: root,
               attribute: kAXVerticalScrollBarAttribute as CFString
           )
        {
            let areaHeight = copySizeAttribute(scrollArea)?.height ?? 600.0
            if adjustScrollBar(vBar, pixelDelta: deltaY, viewportExtent: areaHeight) {
                movedAny = true
            }
        }

        if deltaX != 0,
           let (scrollArea, hBar) = findEnclosingScrollBar(
               startingAt: root,
               attribute: kAXHorizontalScrollBarAttribute as CFString
           )
        {
            let areaWidth = copySizeAttribute(scrollArea)?.width ?? 800.0
            if adjustScrollBar(hBar, pixelDelta: deltaX, viewportExtent: areaWidth) {
                movedAny = true
            }
        }

        return movedAny
    }

    private static func stampBackgroundMouseFields(
        _ event: CGEvent,
        windowID: CGWindowID,
        modifiers: CGEventFlags
    ) {
        if !modifiers.isEmpty {
            event.flags = modifiers
        }
        if let f91 = cgEventWindowUnderMouseField {
            event.setIntegerValueField(f91, value: Int64(windowID))
        }
        if let f92 = cgEventWindowUnderMouseHandlerField {
            event.setIntegerValueField(f92, value: Int64(windowID))
        }
        event.setIntegerValueField(.eventSourceUserData, value: InputInjector.computerUseEventTag)
    }

    private static func findEnclosingScrollBar(
        startingAt element: AXUIElement,
        attribute: CFString
    ) -> (scrollArea: AXUIElement, scrollBar: AXUIElement)? {
        var current: AXUIElement? = element
        for _ in 0..<maxScrollAncestorDepth {
            guard let node = current else { break }
            AXUIElementSetMessagingTimeout(node, axMessagingTimeoutSeconds)
            if let bar = copyElementAttribute(node, attribute) {
                AXUIElementSetMessagingTimeout(bar, axMessagingTimeoutSeconds)
                return (node, bar)
            }
            current = copyElementAttribute(node, kAXParentAttribute as CFString)
        }
        return nil
    }

    private static func adjustScrollBar(
        _ scrollBar: AXUIElement,
        pixelDelta: Int,
        viewportExtent: CGFloat
    ) -> Bool {
        AXUIElementSetMessagingTimeout(scrollBar, axMessagingTimeoutSeconds)
        guard isAttributeSettable(scrollBar, kAXValueAttribute as CFString),
              let currentVal = copyDoubleAttribute(scrollBar, kAXValueAttribute as CFString)
        else {
            return false
        }
        // Convert pixel delta into a bounded normalized [0.0, 1.0] scrollbar shift.
        let denominator = max(Double(viewportExtent) * 2.5, 800.0)
        let rawStep = Double(pixelDelta) / denominator
        let clampedStep = max(-0.5, min(0.5, rawStep))
        let targetVal = min(1.0, max(0.0, currentVal + clampedStep))
        guard abs(targetVal - currentVal) >= 0.0005 else {
            return false
        }

        let status = AXUIElementSetAttributeValue(
            scrollBar,
            kAXValueAttribute as CFString,
            NSNumber(value: targetVal)
        )
        guard status == .success else { return false }

        // Bounded read-back confirmation (<= 45 ms) so virtual/Electron scrollbars
        // that ignore AXValue writes fall back cleanly to synthetic wheel events.
        for attempt in 0..<3 {
            if let afterVal = copyDoubleAttribute(scrollBar, kAXValueAttribute as CFString),
               abs(afterVal - currentVal) >= 0.0005
            {
                return true
            }
            if attempt < 2 {
                usleep(15_000)
            }
        }
        return false
    }

    private static func copyElementAttribute(_ element: AXUIElement, _ attr: CFString) -> AXUIElement? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, attr, &value) == .success,
              let raw = value,
              CFGetTypeID(raw) == AXUIElementGetTypeID()
        else {
            return nil
        }
        return unsafeBitCast(raw, to: AXUIElement.self)
    }

    private static func copyDoubleAttribute(_ element: AXUIElement, _ attr: CFString) -> Double? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, attr, &value) == .success,
              let num = value as? NSNumber,
              CFGetTypeID(num) != CFBooleanGetTypeID()
        else {
            return nil
        }
        let d = num.doubleValue
        return d.isFinite ? d : nil
    }

    private static func copySizeAttribute(_ element: AXUIElement) -> CGSize? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, kAXSizeAttribute as CFString, &value) == .success,
              let raw = value,
              CFGetTypeID(raw) == AXValueGetTypeID()
        else {
            return nil
        }
        let axVal = unsafeBitCast(raw, to: AXValue.self)
        var size = CGSize.zero
        guard AXValueGetType(axVal) == .cgSize,
              AXValueGetValue(axVal, .cgSize, &size),
              size.width.isFinite, size.height.isFinite
        else {
            return nil
        }
        return size
    }

    // MARK: - Private Safety & Read-Back Helpers

    private static func isAllowedTargetPid(_ pid: pid_t) -> Bool {
        guard pid > 0 else { return false }
        guard pid != ProcessInfo.processInfo.processIdentifier else { return false }
        guard AXIsProcessTrusted() else { return false }
        guard let app = NSRunningApplication(processIdentifier: pid), !app.isTerminated else {
            return false
        }
        if let bundleId = app.bundleIdentifier,
           InputInjector.denylistedBundleIds.contains(bundleId)
        {
            return false
        }
        return true
    }

    private static func verifySelectedTextWrite(
        element: AXUIElement,
        insertedText: String,
        insertedUTF16Count: Int,
        beforeCount: Int?,
        beforeRange: CFRange?,
        beforeValue: String?,
        canReadFullValue: Bool,
        deadline: TimeInterval
    ) -> Bool {
        let expectedCount: Int? = beforeCount.map { count in
            max(0, count - (beforeRange?.length ?? 0) + insertedUTF16Count)
        }

        while true {
            // 1. Exact range check via parameterized string read (fastest & accurate even when
            //    replacing a selection of identical length).
            if let beforeRange, beforeRange.location >= 0 {
                if let rangeSlice = copyStringForRange(
                    element,
                    location: beforeRange.location,
                    length: insertedUTF16Count
                ), rangeSlice == insertedText {
                    if let expectedCount,
                       let afterCount = copyIntAttribute(element, kAXNumberOfCharactersAttribute as CFString)
                    {
                        if afterCount == expectedCount {
                            return true
                        }
                    } else {
                        return true
                    }
                }
            }

            // 2. Character count delta check when count strictly changed.
            if let beforeCount,
               let expectedCount,
               expectedCount != beforeCount,
               let afterCount = copyIntAttribute(element, kAXNumberOfCharactersAttribute as CFString),
               afterCount == expectedCount
            {
                return true
            }

            // 3. Bounded full-value read-back check.
            if canReadFullValue,
               let afterValue = copyStringAttribute(element, kAXValueAttribute as CFString),
               afterValue != beforeValue,
               afterValue.contains(insertedText)
            {
                return true
            }

            let remaining = deadline - ProcessInfo.processInfo.systemUptime
            if remaining <= 0 {
                return false
            }
            let sleepUs = min(
                readBackPollIntervalMicroseconds,
                useconds_t(max(1_000, Int(remaining * 1_000_000.0)))
            )
            usleep(sleepUs)
        }
    }

    private static func verifyValueWrite(
        element: AXUIElement,
        desiredValue: String,
        insertedText: String,
        beforeValue: String?,
        deadline: TimeInterval
    ) -> Bool {
        while true {
            if let afterValue = copyStringAttribute(element, kAXValueAttribute as CFString) {
                if afterValue == desiredValue {
                    return true
                }
                if afterValue != beforeValue, afterValue.contains(insertedText) {
                    return true
                }
            }

            let remaining = deadline - ProcessInfo.processInfo.systemUptime
            if remaining <= 0 {
                return false
            }
            let sleepUs = min(
                readBackPollIntervalMicroseconds,
                useconds_t(max(1_000, Int(remaining * 1_000_000.0)))
            )
            usleep(sleepUs)
        }
    }

    private static func computeDesiredValue(
        insertedText: String,
        beforeValue: String?,
        beforeCount: Int?,
        beforeRange: CFRange?
    ) -> String? {
        if let beforeValue {
            let utf16 = Array(beforeValue.utf16)
            if let range = beforeRange,
               range.location >= 0,
               range.length >= 0,
               range.location <= utf16.count
            {
                let start = range.location
                let end = min(utf16.count, range.location + range.length)
                var merged: [UInt16] = []
                merged.reserveCapacity(utf16.count - (end - start) + insertedText.utf16.count)
                merged.append(contentsOf: utf16[0..<start])
                merged.append(contentsOf: insertedText.utf16)
                merged.append(contentsOf: utf16[end..<utf16.count])
                return String(decoding: merged, as: UTF16.self)
            }
            return beforeValue + insertedText
        }

        // Only replace an unreadable value when the field is known to be empty.
        if (beforeCount ?? 0) == 0 {
            return insertedText
        }
        return nil
    }

    private static func advanceCaretIfPossible(
        element: AXUIElement,
        beforeRange: CFRange?,
        beforeValue: String?,
        insertedUTF16Count: Int,
        desiredValueUTF16Count: Int
    ) {
        guard isAttributeSettable(element, kAXSelectedTextRangeAttribute as CFString) else {
            return
        }
        let targetLocation: Int
        if let beforeRange, beforeRange.location >= 0 {
            targetLocation = min(desiredValueUTF16Count, beforeRange.location + insertedUTF16Count)
        } else if let beforeValue {
            targetLocation = min(desiredValueUTF16Count, beforeValue.utf16.count + insertedUTF16Count)
        } else {
            targetLocation = desiredValueUTF16Count
        }
        var newRange = CFRange(location: targetLocation, length: 0)
        if let rangeVal = AXValueCreate(.cfRange, &newRange) {
            _ = AXUIElementSetAttributeValue(
                element,
                kAXSelectedTextRangeAttribute as CFString,
                rangeVal
            )
        }
    }

    private static func isAttributeSettable(_ element: AXUIElement, _ attr: CFString) -> Bool {
        var settable: DarwinBoolean = false
        guard AXUIElementIsAttributeSettable(element, attr, &settable) == .success else {
            return false
        }
        return settable.boolValue
    }

    private static func copyStringAttribute(_ element: AXUIElement, _ attr: CFString) -> String? {
        var value: CFTypeRef?
        let err = AXUIElementCopyAttributeValue(element, attr, &value)
        guard err == .success, let str = value as? String else {
            return nil
        }
        return str
    }

    private static func copyIntAttribute(_ element: AXUIElement, _ attr: CFString) -> Int? {
        var value: CFTypeRef?
        let err = AXUIElementCopyAttributeValue(element, attr, &value)
        guard err == .success, let num = value as? NSNumber else {
            return nil
        }
        return num.intValue
    }

    private static func copySelectedRange(_ element: AXUIElement) -> CFRange? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(
            element,
            kAXSelectedTextRangeAttribute as CFString,
            &value
        ) == .success,
              let raw = value,
              CFGetTypeID(raw) == AXValueGetTypeID()
        else {
            return nil
        }
        let axVal = unsafeBitCast(raw, to: AXValue.self)
        var range = CFRange(location: 0, length: 0)
        guard AXValueGetType(axVal) == .cfRange,
              AXValueGetValue(axVal, .cfRange, &range)
        else {
            return nil
        }
        return range
    }

    private static func copyStringForRange(
        _ element: AXUIElement,
        location: Int,
        length: Int
    ) -> String? {
        guard location >= 0, length > 0 else { return nil }
        var range = CFRange(location: location, length: length)
        guard let rangeVal = AXValueCreate(.cfRange, &range) else { return nil }
        var result: CFTypeRef?
        let status = AXUIElementCopyParameterizedAttributeValue(
            element,
            kAXStringForRangeParameterizedAttribute as CFString,
            rangeVal,
            &result
        )
        guard status == .success, let str = result as? String else {
            return nil
        }
        return str
    }
}
