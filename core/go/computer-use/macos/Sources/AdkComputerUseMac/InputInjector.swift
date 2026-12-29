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

enum MotionPace: String, Codable, Sendable {
    case deliberate
    case balanced
    case fast

    var durationSeconds: TimeInterval {
        switch self {
        case .deliberate: return 0.45
        case .balanced: return 0.07
        case .fast: return 0.012
        }
    }

    /// Typing cadence delay between UTF-16 chunks, keeping pointer motion and
    /// typing speed governed 1:1 by ActionSpeed (>= 1.5ms in fast mode so apps
    /// process Unicode chunks reliably).
    var typingChunkDelayNanoseconds: UInt64 {
        switch self {
        case .deliberate: return 35_000_000
        case .balanced: return 10_000_000
        case .fast: return 1_500_000
        }
    }
}

typealias ActionSpeed = MotionPace

struct NormalizedRegion: Sendable {
    let x: Double
    let y: Double
    let width: Double
    let height: Double
    let scale: Double
}

struct ClipCaptureResult: Sendable {
    let mode: String
    let clipPath: String
    let clipB64: String?
}

enum MouseButtonKind: String, Codable, Sendable {
    case left
    case right
}

struct AXElementInfo: Codable, Equatable, Sendable {
    let role: String?
    let subrole: String?
    let title: String?
    let appName: String?
    let appBundleId: String?
    let windowTitle: String?
    let isSecureField: Bool
    let dialogText: String?
    let layer: String?
    let paneContext: String?

    init(
        role: String?,
        subrole: String?,
        title: String?,
        appName: String?,
        appBundleId: String?,
        windowTitle: String?,
        isSecureField: Bool,
        dialogText: String? = nil,
        layer: String? = nil,
        paneContext: String? = nil
    ) {
        self.role = role
        self.subrole = subrole
        self.title = title
        self.appName = appName
        self.appBundleId = appBundleId
        self.windowTitle = windowTitle
        self.isSecureField = isSecureField
        self.dialogText = dialogText
        self.layer = layer
        self.paneContext = paneContext
    }

    var focusedApp: String? {
        if let appName, !appName.isEmpty {
            return appName
        }
        return appBundleId
    }

    var targetLabel: String? {
        title
    }

    enum CodingKeys: String, CodingKey {
        case role
        case subrole
        case title
        case appName = "app_name"
        case appBundleId = "app_bundle_id"
        case windowTitle = "window_title"
        case isSecureField = "is_secure_field"
        case dialogText = "dialog_text"
        case layer
        case paneContext = "pane_context"
    }
}

enum InputInjectionError: Error, LocalizedError, Sendable {
    case accessibilityNotGranted
    case screenLocked
    case secureInputActive
    case targetInsideComputerUseWindow
    case secureTextFieldBlocked
    case denylistedApplication(String)
    case staleTarget(expected: String, actual: String, distance: Int)
    case abortedByUser(String)
    case heldForComposerTimeout
    case perAppInjectionDenied(String)
    case eventCreationFailed
    case appNotFound(String)
    case invalidURL(String)

    var errorDescription: String? {
        switch self {
        case .accessibilityNotGranted:
            return "Accessibility permission is required before ADK Computer Use can send input."
        case .screenLocked:
            return "Screen is locked; all desktop actions are refused."
        case .secureInputActive:
            return "macOS Secure Event Input is active; keyboard actions are paused."
        case .targetInsideComputerUseWindow:
            return "Refused synthetic input targeting an ADK Computer Use window."
        case .secureTextFieldBlocked:
            return "Refused typing into a secure password field (AXSecureTextField)."
        case .denylistedApplication(let bundleId):
            return "Refused action targeting protected application (\(bundleId))."
        case .staleTarget(let expected, let actual, let distance):
            return "Target visual hash changed before commit (expected \(expected), got \(actual), hamming=\(distance))."
        case .abortedByUser(let reason):
            return "Action aborted: \(reason)."
        case .heldForComposerTimeout:
            return "Typing held while HUD composer was focused and timed out."
        case .perAppInjectionDenied(let bundleId):
            return "macOS denied synthetic input injection to \(bundleId). Check per-app Automation/Accessibility permissions in System Settings."
        case .eventCreationFailed:
            return "Failed to construct CoreGraphics synthetic input event."
        case .appNotFound(let name):
            return "Could not find application '\(name)'."
        case .invalidURL(let raw):
            return "Refused unsafe or invalid URL '\(raw)' (only http and https with a non-empty host are allowed)."
        }
    }
}

final class InputInjector: @unchecked Sendable {
    /// ASCII "ADKC" tag stamped on every synthetic CGEvent's eventSourceUserData.
    static let computerUseEventTag: Int64 = 0x41444B43
    /// Sentinel CGKeyCodes (outside 0..127 virtual keycodes) for macOS HID media/volume keys.
    static let mediaPlayPauseKeyCode: CGKeyCode = 0xFF10
    static let mediaVolumeUpKeyCode: CGKeyCode = 0xFF11
    static let mediaVolumeDownKeyCode: CGKeyCode = 0xFF12
    static let mediaVolumeMuteKeyCode: CGKeyCode = 0xFF13
    static let mediaNextTrackKeyCode: CGKeyCode = 0xFF14
    static let mediaPrevTrackKeyCode: CGKeyCode = 0xFF15

    private static let nxKeyTypeSoundUp: Int = 0
    private static let nxKeyTypeSoundDown: Int = 1
    private static let nxKeyTypeMute: Int = 7
    private static let nxKeyTypePlay: Int = 16
    private static let nxKeyTypeNext: Int = 17
    private static let nxKeyTypePrevious: Int = 18

    private static func nxMediaKeyType(for keyCode: CGKeyCode) -> Int? {
        switch keyCode {
        case mediaPlayPauseKeyCode: return nxKeyTypePlay
        case mediaVolumeUpKeyCode: return nxKeyTypeSoundUp
        case mediaVolumeDownKeyCode: return nxKeyTypeSoundDown
        case mediaVolumeMuteKeyCode: return nxKeyTypeMute
        case mediaNextTrackKeyCode: return nxKeyTypeNext
        case mediaPrevTrackKeyCode: return nxKeyTypePrevious
        default: return nil
        }
    }
    static let maxUnicodeChunkUTF16 = 20
    static let defaultMaxDHashDistance = 8

    private static let textAXRoles: Set<String> = [
        "AXTextArea",
        "AXTextField",
        "AXComboBox",
    ]

    private static let axSelectedTextRoles: Set<String> = [
        "AXTextField",
        "AXTextArea",
        "AXComboBox",
    ]

    private static let axSelectedTextExcludedPrefixes: [String] = [
        "com.google.chrome",
        "org.chromium.",
        "com.microsoft.edgemac",
        "com.brave.browser",
        "company.thebrowser.browser",
        "com.vivaldi.vivaldi",
        "com.operasoftware.opera",
        "org.mozilla.",
        "app.zen-browser.",
        "com.apple.terminal",
        "com.googlecode.iterm2",
        "dev.warp.",
        "com.mitchellh.ghostty",
        "net.kovidgoyal.kitty",
        "org.alacritty",
        "com.github.wez.wezterm",
        "co.zeit.hyper",
        "com.microsoft.vscode",
        "com.todesktop.",
        "com.tinyspeck.slackmacgap",
        "com.hnc.discord",
        "notion.id",
        "com.figma.desktop",
        "md.obsidian",
        "com.electron.",
        "com.github.atom",
    ]

    private static let axSelectedTextExcludedSubstrings: [String] = [
        "chromium",
        "chrome",
        "electron",
        "firefox",
        "terminal",
        "iterm",
        "alacritty",
        "kitty",
        "wezterm",
        "ghostty",
    ]

    static let denylistedBundleIds: Set<String> = [
        "com.apple.keychainaccess",
        "com.apple.Passwords",
        "com.apple.Passwords.MenuBarExtra",
        "com.agilebits.onepassword7",
        "com.1password.1password",
        "com.bitwarden.desktop",
        "com.lastpass.LastPass",
        "com.lastpass.lastpassmacdesktop",
        "com.dashlane.Dashlane",
        "com.dashlane.dashlanephonefinal",
        "com.nordsec.nordpass",
        "com.nordpass.safari.app.password.manager",
        "com.keepersecurity.passwordmanager",
        "com.callpod.keepermac.lite",
        "org.keepassxc.keepassxc",
        "me.proton.pass.electron",
        "in.sinew.Enpass-Desktop",
    ]

    private static let systemSettingsBundleIds: Set<String> = [
        "com.apple.systempreferences",
        "com.apple.SystemSettings",
    ]

    private static let privacyPaneKeywords: [String] = [
        "privacy",
        "security",
        "accessibility",
        "screen recording",
        "screen & system audio",
        "microphone",
        "camera",
        "passwords",
        "touch id",
        "login",
        "users & groups",
        "filevault",
        "full disk access",
        "input monitoring",
        "profiles",
        "device management",
    ]

    private static let genericSystemSettingsTitles: Set<String> = [
        "system settings",
        "system preferences",
    ]

    private static let systemSettingsAXTimeoutSeconds: Float = 0.04

    var isBlockedTargetPoint: (@Sendable (CGPoint) -> Bool)?
    var withHudParkedIfNeeded: (@Sendable ([CGPoint], @escaping @Sendable () async throws -> Void) async throws -> Void)?
    var isComposerFocused: (@Sendable () -> Bool)?
    var isScreenLocked: (@Sendable () -> Bool)?
    var isSecureInputEnabled: (@Sendable () -> Bool)?
    var shouldAbortAction: (@Sendable () -> String?)?
    var onAgentPointerMoved: (@Sendable (CGPoint) -> Void)?
    var onBurstStateChanged: (@Sendable (Bool) -> Void)?
    var onPerAppDenialDetected: (@Sendable (String) -> Void)?

    private let screenCapture: ScreenCaptureEngine
    private let heldMouseLock = NSLock()
    private var heldMouseButtons: Set<MouseButtonKind> = []

    init(screenCapture: ScreenCaptureEngine) {
        self.screenCapture = screenCapture
    }

    private func markMouseButtonHeld(_ button: MouseButtonKind) {
        heldMouseLock.lock()
        heldMouseButtons.insert(button)
        heldMouseLock.unlock()
    }

    private func clearMouseButtonHeld(_ button: MouseButtonKind) {
        heldMouseLock.lock()
        heldMouseButtons.remove(button)
        heldMouseLock.unlock()
    }

    /// Synchronously releases any synthetic mouse button still held down (e.g. during app quit).
    func releaseHeldMouseButtons() {
        heldMouseLock.lock()
        let held = heldMouseButtons
        heldMouseButtons.removeAll()
        heldMouseLock.unlock()
        guard !held.isEmpty else { return }
        let pos = CGEvent(source: nil)?.location ?? .zero
        let source = CGEventSource(stateID: .hidSystemState)
        for button in held {
            let upType: CGEventType = (button == .right) ? .rightMouseUp : .leftMouseUp
            let cgButton: CGMouseButton = (button == .right) ? .right : .left
            if let up = CGEvent(
                mouseEventSource: source,
                mouseType: upType,
                mouseCursorPosition: pos,
                mouseButton: cgButton
            ) {
                tagAndPost(up)
            }
        }
    }

    // MARK: - Accessibility Inspection & Denylist

    // Scoped per-app / per-window / per-element AX messaging timeout (0.05–0.08 s).
    // NEVER call AXUIElementSetMessagingTimeout on AXUIElementCreateSystemWide(),
    // which mutates the global process-wide AX messaging timeout.
    static let axMessagingTimeoutSeconds: Float = 0.06

    private static func copyFocusedUIElement() -> AXUIElement? {
        let systemWide = AXUIElementCreateSystemWide()
        var appRef: CFTypeRef?
        let appStatus = AXUIElementCopyAttributeValue(
            systemWide,
            kAXFocusedApplicationAttribute as CFString,
            &appRef
        )
        if appStatus == .cannotComplete {
            return nil
        }
        if appStatus == .success,
           let rawApp = appRef,
           CFGetTypeID(rawApp) == AXUIElementGetTypeID()
        {
            let appElement = unsafeBitCast(rawApp, to: AXUIElement.self)
            AXUIElementSetMessagingTimeout(appElement, Self.axMessagingTimeoutSeconds)
            var focusedRef: CFTypeRef?
            let focusedStatus = AXUIElementCopyAttributeValue(
                appElement,
                kAXFocusedUIElementAttribute as CFString,
                &focusedRef
            )
            if focusedStatus == .success,
               let raw = focusedRef,
               CFGetTypeID(raw) == AXUIElementGetTypeID()
            {
                return unsafeBitCast(raw, to: AXUIElement.self)
            }
            // When the app-scoped AX query times out (.cannotComplete) or fails, never fall
            // back to AXUIElementCreateSystemWide() which bypasses the 60 ms timeout (~6 s stall).
            return nil
        }

        if let frontPid = NSWorkspace.shared.frontmostApplication?.processIdentifier,
           frontPid > 0,
           frontPid != ProcessInfo.processInfo.processIdentifier
        {
            let appElement = AXUIElementCreateApplication(frontPid)
            AXUIElementSetMessagingTimeout(appElement, Self.axMessagingTimeoutSeconds)
            var focusedRef: CFTypeRef?
            let focusedStatus = AXUIElementCopyAttributeValue(
                appElement,
                kAXFocusedUIElementAttribute as CFString,
                &focusedRef
            )
            if focusedStatus == .success,
               let raw = focusedRef,
               CFGetTypeID(raw) == AXUIElementGetTypeID()
            {
                return unsafeBitCast(raw, to: AXUIElement.self)
            }
        }
        return nil
    }

    func inspectAXElement(at cgPoint: CGPoint) -> AXElementInfo {
        let targetPid = AXControlScanner.resolveTopmostWindowPid(at: cgPoint)
        if let pid = targetPid {
            let appElement = AXUIElementCreateApplication(pid)
            AXUIElementSetMessagingTimeout(appElement, Self.axMessagingTimeoutSeconds)
            var elementRef: AXUIElement?
            let status = AXUIElementCopyElementAtPosition(
                appElement,
                Float(cgPoint.x),
                Float(cgPoint.y),
                &elementRef
            )
            if status == .success, let element = elementRef {
                return Self.extractInfo(from: element)
            }
            // Do not fall back to AXUIElementCreateSystemWide() on .cannotComplete or timeout.
        }

        let targetApp = targetPid.flatMap { NSRunningApplication(processIdentifier: $0) }
            ?? NSWorkspace.shared.frontmostApplication
        let bundleId = targetApp?.bundleIdentifier
        var winTitle: String?
        var paneContext: String?
        if let bundleId, Self.systemSettingsBundleIds.contains(bundleId), let pid = targetApp?.processIdentifier {
            let inspected = Self.inspectSystemSettingsPaneContext(pid: pid, windowElement: nil, targetElement: nil)
            winTitle = inspected.windowTitle
            paneContext = inspected.paneContext
        }
        return AXElementInfo(
            role: nil,
            subrole: nil,
            title: nil,
            appName: targetApp?.localizedName,
            appBundleId: bundleId,
            windowTitle: winTitle,
            isSecureField: false,
            paneContext: paneContext
        )
    }

    func inspectFocusedAXElement() -> AXElementInfo? {
        guard let element = Self.copyFocusedUIElement() else {
            return nil
        }
        return Self.extractInfo(from: element)
    }

    /// Returns the focused AX element for a specific PID (used by background_ax
    /// preflight) or falls back to that application's metadata without ever mutating
    /// `AXUIElementCreateSystemWide()`.
    func inspectSummary(for pid: pid_t) -> AXElementInfo {
        if pid > 0, pid != ProcessInfo.processInfo.processIdentifier {
            let appElement = AXUIElementCreateApplication(pid)
            AXUIElementSetMessagingTimeout(appElement, Self.axMessagingTimeoutSeconds)
            var focusedRef: CFTypeRef?
            if AXUIElementCopyAttributeValue(
                appElement,
                kAXFocusedUIElementAttribute as CFString,
                &focusedRef
            ) == .success,
               let raw = focusedRef,
               CFGetTypeID(raw) == AXUIElementGetTypeID()
            {
                let focusedEl = unsafeBitCast(raw, to: AXUIElement.self)
                return Self.extractInfo(from: focusedEl)
            }
        }
        let targetApp = NSRunningApplication(processIdentifier: pid)
        let bundleId = targetApp?.bundleIdentifier
        var winTitle: String?
        var paneContext: String?
        if let bundleId, Self.systemSettingsBundleIds.contains(bundleId), pid > 0 {
            let inspected = Self.inspectSystemSettingsPaneContext(pid: pid, windowElement: nil, targetElement: nil)
            winTitle = inspected.windowTitle
            paneContext = inspected.paneContext
        }
        return AXElementInfo(
            role: nil,
            subrole: nil,
            title: nil,
            appName: targetApp?.localizedName,
            appBundleId: bundleId,
            windowTitle: winTitle,
            isSecureField: false,
            paneContext: paneContext
        )
    }

    /// Returns the focused AX element when readable, falling back to frontmost
    /// application metadata so server-side denylist and Return-in-chat checks
    /// always know the active app.
    func inspectFrontmostSummary() -> AXElementInfo {
        if let focused = inspectFocusedAXElement() {
            return focused
        }
        let front = NSWorkspace.shared.frontmostApplication
        let bundleId = front?.bundleIdentifier
        var winTitle: String?
        var paneContext: String?
        if let bundleId, Self.systemSettingsBundleIds.contains(bundleId), let pid = front?.processIdentifier {
            let inspected = Self.inspectSystemSettingsPaneContext(pid: pid, windowElement: nil, targetElement: nil)
            winTitle = inspected.windowTitle
            paneContext = inspected.paneContext
        }
        return AXElementInfo(
            role: nil,
            subrole: nil,
            title: nil,
            appName: front?.localizedName,
            appBundleId: bundleId,
            windowTitle: winTitle,
            isSecureField: false,
            paneContext: paneContext
        )
    }

    private static func extractInfo(from element: AXUIElement) -> AXElementInfo {
        AXUIElementSetMessagingTimeout(element, Self.axMessagingTimeoutSeconds)

        let attrs: [CFString] = [
            kAXRoleAttribute as CFString,
            kAXSubroleAttribute as CFString,
            kAXTitleAttribute as CFString,
            kAXDescriptionAttribute as CFString,
            kAXHelpAttribute as CFString,
            kAXPlaceholderValueAttribute as CFString,
            kAXNumberOfCharactersAttribute as CFString,
            kAXWindowAttribute as CFString,
        ]

        var role: String?
        var subrole: String?
        var title: String?
        var desc: String?
        var help: String?
        var placeholder: String?
        var numChars: Int?
        var windowRef: CFTypeRef?

        var valuesRef: CFArray?
        if AXUIElementCopyMultipleAttributeValues(element, attrs as CFArray, [], &valuesRef) == .success,
           let values = valuesRef
        {
            role = cfArrayString(values, at: 0)
            subrole = cfArrayString(values, at: 1)
            title = cfArrayString(values, at: 2)
            desc = cfArrayString(values, at: 3)
            help = cfArrayString(values, at: 4)
            placeholder = cfArrayString(values, at: 5)
            numChars = cfArrayInt(values, at: 6)
            windowRef = cfArrayElement(values, at: 7)
        } else {
            role = copyStringAttribute(element, kAXRoleAttribute as CFString)
            subrole = copyStringAttribute(element, kAXSubroleAttribute as CFString)
            title = copyStringAttribute(element, kAXTitleAttribute as CFString)
            desc = copyStringAttribute(element, kAXDescriptionAttribute as CFString)
            help = copyStringAttribute(element, kAXHelpAttribute as CFString)
            placeholder = copyStringAttribute(element, kAXPlaceholderValueAttribute as CFString)
            numChars = copyIntAttribute(element, kAXNumberOfCharactersAttribute as CFString)
            var singleWin: CFTypeRef?
            if AXUIElementCopyAttributeValue(element, kAXWindowAttribute as CFString, &singleWin) == .success {
                windowRef = singleWin
            }
        }

        let isSecure = (role == "AXSecureTextField") || (subrole == "AXSecureTextField")

        var label = title ?? desc ?? help ?? placeholder
        if label == nil, !isSecure {
            if let role, textAXRoles.contains(role) {
                // Bound document reads to 120 chars via parameterized range IPC instead of copying full AXValue.
                let readLen = min(numChars ?? 120, 120)
                if readLen > 0 {
                    label = copyBoundedTextRange(element, maxChars: readLen)
                }
            } else if let val = copyStringAttribute(element, kAXValueAttribute as CFString) {
                label = String(val.prefix(120))
            }
        }

        var pid: pid_t = 0
        AXUIElementGetPid(element, &pid)
        let runningApp = pid > 0
            ? NSRunningApplication(processIdentifier: pid)
            : NSWorkspace.shared.frontmostApplication
        let appName = runningApp?.localizedName ?? NSWorkspace.shared.frontmostApplication?.localizedName
        let bundleId = runningApp?.bundleIdentifier ?? NSWorkspace.shared.frontmostApplication?.bundleIdentifier

        var windowTitle: String?
        var resolvedWinElement: AXUIElement?
        if let rawWin = windowRef,
           CFGetTypeID(rawWin) == AXUIElementGetTypeID()
        {
            let winElement = unsafeBitCast(rawWin, to: AXUIElement.self)
            AXUIElementSetMessagingTimeout(winElement, Self.axMessagingTimeoutSeconds)
            resolvedWinElement = winElement
            windowTitle = copyStringAttribute(winElement, kAXTitleAttribute as CFString)
        }

        var paneContext: String?
        if let bundleId, systemSettingsBundleIds.contains(bundleId) {
            let inspected = inspectSystemSettingsPaneContext(
                pid: pid > 0 ? pid : (runningApp?.processIdentifier ?? 0),
                windowElement: resolvedWinElement,
                targetElement: element
            )
            if (windowTitle?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ?? true),
               let fallbackWin = inspected.windowTitle
            {
                windowTitle = fallbackWin
            }
            if (label?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ?? true),
               let childLabel = inspected.elementLabel
            {
                label = childLabel
            }
            paneContext = inspected.paneContext
        }

        let (enclosingLayer, dialogText) = extractEnclosingLayerAndDialogText(
            from: element,
            isSecureElement: isSecure
        )

        return AXElementInfo(
            role: role,
            subrole: subrole,
            title: label,
            appName: appName,
            appBundleId: bundleId,
            windowTitle: windowTitle,
            isSecureField: isSecure,
            dialogText: dialogText,
            layer: enclosingLayer,
            paneContext: paneContext
        )
    }

    /// Inspects macOS System Settings (`com.apple.systempreferences`) with scoped 40 ms
    /// per-element timeouts (NEVER `systemWide`) to determine the active pane heading and
    /// clicked SwiftUI control label without crawling unselected sidebar rows.
    private static func inspectSystemSettingsPaneContext(
        pid: pid_t,
        windowElement: AXUIElement?,
        targetElement: AXUIElement?
    ) -> (windowTitle: String?, elementLabel: String?, paneContext: String?) {
        var winEl = windowElement
        if winEl == nil, let targetElement {
            var cursor: AXUIElement? = targetElement
            for _ in 0..<8 {
                guard let node = cursor else { break }
                AXUIElementSetMessagingTimeout(node, Self.systemSettingsAXTimeoutSeconds)
                if copyStringAttribute(node, kAXRoleAttribute as CFString) == "AXWindow" {
                    winEl = node
                    break
                }
                cursor = copyElementAttribute(node, kAXParentAttribute as CFString)
            }
        }
        if winEl == nil, pid > 0 {
            let appEl = AXUIElementCreateApplication(pid)
            AXUIElementSetMessagingTimeout(appEl, Self.systemSettingsAXTimeoutSeconds)
            winEl = copyElementAttribute(appEl, kAXFocusedWindowAttribute as CFString)
                ?? copyElementAttribute(appEl, kAXMainWindowAttribute as CFString)
        }

        var parts: [String] = []
        var seen = Set<String>()
        func addPart(_ raw: String?) {
            guard let raw else { return }
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty, trimmed.count <= 120 else { return }
            let key = trimmed.lowercased()
            if seen.insert(key).inserted {
                parts.append(trimmed)
            }
        }

        // 1. Inspect clicked SwiftUI row/cell/group children (depth <= 2, max 8 nodes) so
        //    clicking a sidebar row like "Battery" or "Privacy & Security" captures its text
        //    without crawling sibling sidebar rows.
        var elementLabel: String?
        if let targetElement {
            var queue: [(AXUIElement, Int)] = [(targetElement, 0)]
            var visited = 0
            while !queue.isEmpty && visited < 8 {
                let (node, depth) = queue.removeFirst()
                visited += 1
                AXUIElementSetMessagingTimeout(node, Self.systemSettingsAXTimeoutSeconds)
                let role = copyStringAttribute(node, kAXRoleAttribute as CFString)
                let subrole = copyStringAttribute(node, kAXSubroleAttribute as CFString)
                if role == "AXSecureTextField" || subrole == "AXSecureTextField" {
                    continue
                }
                for attr in [
                    kAXTitleAttribute as CFString,
                    kAXDescriptionAttribute as CFString,
                    kAXValueAttribute as CFString,
                ] {
                    if let s = copyStringAttribute(node, attr) {
                        let trimmed = s.trimmingCharacters(in: .whitespacesAndNewlines)
                        if !trimmed.isEmpty {
                            if elementLabel == nil {
                                elementLabel = String(trimmed.prefix(120))
                            }
                            addPart(trimmed)
                            break
                        }
                    }
                }
                if depth < 2 {
                    for child in copyChildrenAttribute(node).prefix(6) {
                        queue.append((child, depth + 1))
                    }
                }
            }
        }

        // 2. Inspect the System Settings AXWindow title, toolbar, and top-level non-sidebar
        //    headings/static texts (explicitly skipping AXOutline/AXTable/AXList so unselected
        //    sidebar items like "Privacy & Security" never pollute non-privacy panes).
        var resolvedWinTitle: String?
        if let winEl {
            AXUIElementSetMessagingTimeout(winEl, Self.systemSettingsAXTimeoutSeconds)
            if let wt = copyStringAttribute(winEl, kAXTitleAttribute as CFString) {
                let trimmed = wt.trimmingCharacters(in: .whitespacesAndNewlines)
                if !trimmed.isEmpty {
                    resolvedWinTitle = trimmed
                    addPart(trimmed)
                }
            }

            var headingRoots: [AXUIElement] = []
            if let toolbar = copyElementAttribute(winEl, "AXToolbar" as CFString) {
                headingRoots.append(toolbar)
            }
            for child in copyChildrenAttribute(winEl).prefix(12) {
                headingRoots.append(child)
            }

            let skipContainerRoles: Set<String> = ["AXOutline", "AXTable", "AXList", "AXMenu", "AXMenuBar"]
            var queue: [(AXUIElement, Int)] = headingRoots.map { ($0, 0) }
            var visited = 0
            while !queue.isEmpty && visited < 32 {
                let (node, depth) = queue.removeFirst()
                visited += 1
                AXUIElementSetMessagingTimeout(node, Self.systemSettingsAXTimeoutSeconds)
                let role = copyStringAttribute(node, kAXRoleAttribute as CFString) ?? ""
                if skipContainerRoles.contains(role) || role == "AXSecureTextField" {
                    continue
                }
                if role == "AXHeading" || role == "AXStaticText" || role == "AXToolbar" {
                    if let s = copyStringAttribute(node, kAXTitleAttribute as CFString)
                        ?? copyStringAttribute(node, kAXValueAttribute as CFString)
                        ?? copyStringAttribute(node, kAXDescriptionAttribute as CFString)
                    {
                        addPart(s)
                    }
                }
                if depth < 3 {
                    for child in copyChildrenAttribute(node).prefix(8) {
                        queue.append((child, depth + 1))
                    }
                }
            }
        }

        let paneContext = parts.isEmpty ? nil : parts.joined(separator: " | ")
        return (resolvedWinTitle, elementLabel, paneContext)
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

    private static func copyChildrenAttribute(_ element: AXUIElement) -> [AXUIElement] {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, kAXChildrenAttribute as CFString, &value) == .success,
              let arr = value as? [AXUIElement]
        else {
            return []
        }
        return arr
    }

    private static let maxDialogTextChars = 200
    private static let maxEnclosingLayerHops = 10

    /// Walks up enclosing AX ancestors (scoped per-element timeout, NEVER `systemWide`)
    /// to detect overlay layers (`menu`/`popover`/`sheet`/`dialog`) and collect capped
    /// (`<= 200` chars) non-secure static dialog text from enclosing `AXSheet`/`AXDialog`
    /// surfaces so the server hard-deny floor can gate destructive confirmation buttons.
    private static func extractEnclosingLayerAndDialogText(
        from element: AXUIElement,
        isSecureElement: Bool
    ) -> (layer: String?, dialogText: String?) {
        var current: AXUIElement? = element
        var detectedLayer: String?
        var dialogContainer: AXUIElement?

        for _ in 0..<maxEnclosingLayerHops {
            guard let node = current else { break }
            AXUIElementSetMessagingTimeout(node, Self.axMessagingTimeoutSeconds)
            let nodeRole = copyStringAttribute(node, kAXRoleAttribute as CFString)
            let nodeSubrole = copyStringAttribute(node, kAXSubroleAttribute as CFString)

            if nodeRole == "AXSecureTextField" || nodeSubrole == "AXSecureTextField" {
                return (detectedLayer, nil)
            }

            if detectedLayer == nil {
                if nodeRole == "AXMenu" || nodeRole == "AXMenuItem" {
                    detectedLayer = "menu"
                } else if nodeRole == "AXPopover" {
                    detectedLayer = "popover"
                } else if nodeRole == "AXSheet" {
                    detectedLayer = "sheet"
                    dialogContainer = node
                } else if nodeSubrole == "AXDialog"
                    || nodeSubrole == "AXSystemDialog"
                    || nodeRole == "AXDialog"
                    || nodeSubrole == "AXApplicationDialog"
                    || nodeSubrole == "AXApplicationAlertDialog"
                {
                    detectedLayer = "dialog"
                    dialogContainer = node
                }
            } else if dialogContainer == nil {
                if nodeRole == "AXSheet"
                    || nodeSubrole == "AXDialog"
                    || nodeSubrole == "AXSystemDialog"
                    || nodeRole == "AXDialog"
                    || nodeSubrole == "AXApplicationDialog"
                    || nodeSubrole == "AXApplicationAlertDialog"
                {
                    dialogContainer = node
                }
            }

            if dialogContainer != nil {
                break
            }

            var parentRef: CFTypeRef?
            guard AXUIElementCopyAttributeValue(node, kAXParentAttribute as CFString, &parentRef) == .success,
                  let rawParent = parentRef,
                  CFGetTypeID(rawParent) == AXUIElementGetTypeID()
            else {
                break
            }
            current = unsafeBitCast(rawParent, to: AXUIElement.self)
        }

        guard !isSecureElement, let container = dialogContainer else {
            return (detectedLayer, nil)
        }
        let text = collectStaticTextFromDialog(container, maxChars: maxDialogTextChars)
        return (detectedLayer, text)
    }

    private static func collectStaticTextFromDialog(_ root: AXUIElement, maxChars: Int) -> String? {
        var queue: [AXUIElement] = [root]
        var cursor = 0
        var visited = 0
        let maxNodes = 48
        var chunks: [String] = []
        var totalLen = 0

        while cursor < queue.count, visited < maxNodes, totalLen < maxChars {
            let node = queue[cursor]
            cursor += 1
            visited += 1
            AXUIElementSetMessagingTimeout(node, Self.axMessagingTimeoutSeconds)

            let role = copyStringAttribute(node, kAXRoleAttribute as CFString)
            let subrole = copyStringAttribute(node, kAXSubroleAttribute as CFString)
            // Never read or descend into secure/password fields.
            if role == "AXSecureTextField" || subrole == "AXSecureTextField" {
                continue
            }

            if role == "AXStaticText" {
                let candidate = copyStringAttribute(node, kAXValueAttribute as CFString)
                    ?? copyStringAttribute(node, kAXTitleAttribute as CFString)
                    ?? copyStringAttribute(node, kAXDescriptionAttribute as CFString)
                if let candidate {
                    let cleaned = candidate
                        .components(separatedBy: .whitespacesAndNewlines)
                        .filter { !$0.isEmpty }
                        .joined(separator: " ")
                    if !cleaned.isEmpty, !chunks.contains(cleaned) {
                        chunks.append(cleaned)
                        totalLen += cleaned.count + 1
                    }
                }
                continue
            }

            // Skip editable text fields so user-typed secrets/drafts are never scraped as dialog text.
            if let role, textAXRoles.contains(role) {
                continue
            }

            var childrenRef: CFTypeRef?
            if AXUIElementCopyAttributeValue(node, kAXChildrenAttribute as CFString, &childrenRef) == .success,
               let rawChildren = childrenRef as? [Any]
            {
                for rawChild in rawChildren.prefix(24) {
                    let cfObj = rawChild as CFTypeRef
                    if CFGetTypeID(cfObj) == AXUIElementGetTypeID() {
                        queue.append(unsafeBitCast(cfObj, to: AXUIElement.self))
                    }
                }
            }
        }

        guard !chunks.isEmpty else { return nil }
        let joined = chunks.joined(separator: " ")
        if joined.count > maxChars {
            return String(joined.prefix(maxChars))
        }
        return joined
    }

    private static func cfArrayElement(_ array: CFArray, at index: Int) -> CFTypeRef? {
        guard index >= 0, index < CFArrayGetCount(array),
              let ptr = CFArrayGetValueAtIndex(array, index)
        else {
            return nil
        }
        return Unmanaged<AnyObject>.fromOpaque(ptr).takeUnretainedValue()
    }

    private static func cfArrayString(_ array: CFArray, at index: Int) -> String? {
        guard let raw = cfArrayElement(array, at: index),
              CFGetTypeID(raw) == CFStringGetTypeID(),
              let str = raw as? String,
              !str.isEmpty
        else {
            return nil
        }
        return str
    }

    private static func cfArrayInt(_ array: CFArray, at index: Int) -> Int? {
        guard let raw = cfArrayElement(array, at: index),
              CFGetTypeID(raw) == CFNumberGetTypeID(),
              let num = raw as? NSNumber
        else {
            return nil
        }
        return num.intValue
    }

    private static func copyBoundedTextRange(_ element: AXUIElement, maxChars: Int) -> String? {
        var range = CFRange(location: 0, length: maxChars)
        guard let rangeVal = AXValueCreate(.cfRange, &range) else { return nil }
        var result: CFTypeRef?
        let status = AXUIElementCopyParameterizedAttributeValue(
            element,
            kAXStringForRangeParameterizedAttribute as CFString,
            rangeVal,
            &result
        )
        guard status == .success, let str = result as? String, !str.isEmpty else {
            return nil
        }
        return String(str.prefix(maxChars))
    }

    private static func copyStringAttribute(_ element: AXUIElement, _ attr: CFString) -> String? {
        var value: CFTypeRef?
        let err = AXUIElementCopyAttributeValue(element, attr, &value)
        guard err == .success, let str = value as? String, !str.isEmpty else {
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

    private static func copySelectedRangeLength(_ element: AXUIElement) -> Int? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, kAXSelectedTextRangeAttribute as CFString, &value) == .success,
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
        return range.length
    }

    private static func isExcludedFromAXSelectedText(bundleId: String?) -> Bool {
        guard let bundleId, !bundleId.isEmpty else { return true }
        let lower = bundleId.lowercased()
        if axSelectedTextExcludedPrefixes.contains(where: { lower.hasPrefix($0) }) {
            return true
        }
        if axSelectedTextExcludedSubstrings.contains(where: { lower.contains($0) }) {
            return true
        }
        return false
    }

    enum AXSelectedTextInsertOutcome: String, Equatable, Sendable {
        case inserted
        case notSupported
        case uncertain
    }

    /// Maps an `AXUIElementSetAttributeValue(kAXSelectedTextAttribute)` status and
    /// post-write character-count observation into a 3-state outcome mirroring `AXPressOutcome`.
    /// Callers fall back to HID keystrokes ONLY on `.notSupported` so queued/slow AX writes
    /// (`.cannotComplete` or `.success` with stale count reads) never double-type long text.
    static func classifyAXSelectedTextSetResult(
        setStatus: AXError,
        countChanged: Bool
    ) -> AXSelectedTextInsertOutcome {
        switch setStatus {
        case .success:
            return countChanged ? .inserted : .uncertain
        case .attributeUnsupported, .actionUnsupported, .notImplemented, .noValue,
             .illegalArgument, .invalidUIElement, .apiDisabled:
            return .notSupported
        case .cannotComplete, .failure:
            return .uncertain
        default:
            return .uncertain
        }
    }

    /// Attempts an instant native `AXSelectedText` insertion for long plain text in Cocoa text controls,
    /// returning `.inserted`, `.notSupported`, or `.uncertain` so callers never double-type on
    /// ambiguous/timed-out AX writes.
    private static func tryAXSelectedTextInsert(_ text: String, utf16Count: Int) -> AXSelectedTextInsertOutcome {
        guard let el = copyFocusedUIElement() else {
            return .notSupported
        }
        AXUIElementSetMessagingTimeout(el, Self.axMessagingTimeoutSeconds)

        let attrs: [CFString] = [
            kAXRoleAttribute as CFString,
            kAXSubroleAttribute as CFString,
            kAXNumberOfCharactersAttribute as CFString,
        ]
        var valuesRef: CFArray?
        guard AXUIElementCopyMultipleAttributeValues(el, attrs as CFArray, [], &valuesRef) == .success,
              let values = valuesRef,
              let role = cfArrayString(values, at: 0),
              axSelectedTextRoles.contains(role),
              cfArrayString(values, at: 1) != "AXSecureTextField",
              let beforeCount = cfArrayInt(values, at: 2)
        else {
            return .notSupported
        }

        var pid: pid_t = 0
        AXUIElementGetPid(el, &pid)
        let bundleId = (pid > 0 ? NSRunningApplication(processIdentifier: pid)?.bundleIdentifier : nil)
            ?? NSWorkspace.shared.frontmostApplication?.bundleIdentifier
        guard !isExcludedFromAXSelectedText(bundleId: bundleId) else {
            return .notSupported
        }

        // Skip fast path if a selection of identical length would make the post-write char delta 0.
        let selectedLen = copySelectedRangeLength(el) ?? 0
        guard selectedLen != utf16Count else {
            return .notSupported
        }

        var isSettable: DarwinBoolean = false
        guard AXUIElementIsAttributeSettable(
            el,
            kAXSelectedTextAttribute as CFString,
            &isSettable
        ) == .success,
              isSettable.boolValue
        else {
            return .notSupported
        }

        let setStatus = AXUIElementSetAttributeValue(
            el,
            kAXSelectedTextAttribute as CFString,
            text as CFString
        )
        guard setStatus == .success else {
            return classifyAXSelectedTextSetResult(setStatus: setStatus, countChanged: false)
        }

        // Poll briefly (up to 50 ms) for async AX tree updates to confirm insertion.
        for attempt in 0..<5 {
            if let afterCount = copyIntAttribute(el, kAXNumberOfCharactersAttribute as CFString),
               afterCount != beforeCount
            {
                return classifyAXSelectedTextSetResult(setStatus: setStatus, countChanged: true)
            }
            if attempt < 4 {
                usleep(10_000)
            }
        }
        return classifyAXSelectedTextSetResult(setStatus: setStatus, countChanged: false)
    }

    static func denylistedReason(for info: AXElementInfo) -> String? {
        guard let bundleId = info.appBundleId else { return nil }
        if denylistedBundleIds.contains(bundleId) {
            return bundleId
        }
        if systemSettingsBundleIds.contains(bundleId) {
            let meaningfulParts = [info.windowTitle, info.title, info.paneContext, info.dialogText]
                .compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { part in
                    !part.isEmpty && !genericSystemSettingsTitles.contains(part.lowercased())
                }
            let combined = meaningfulParts.joined(separator: " ").lowercased()
            if combined.isEmpty || privacyPaneKeywords.contains(where: { combined.contains($0) }) {
                return "\(bundleId) (privacy pane)"
            }
        }
        return nil
    }

    // MARK: - Anti-Stale Verification

    func verifyTargetNotStale(
        normalizedX: Double,
        normalizedY: Double,
        displayId: CGDirectDisplayID?,
        expectedDHash: String?,
        maxHammingDistance: Int = InputInjector.defaultMaxDHashDistance
    ) async throws {
        guard let expectedHex = expectedDHash, !expectedHex.isEmpty,
              let expectedVal = ScreenCaptureEngine.parseDHashHex(expectedHex)
        else {
            return
        }
        let actualHex = try await screenCapture.captureCropDHash(
            normalizedX: normalizedX,
            normalizedY: normalizedY,
            displayId: displayId,
            sizePx: 128
        )
        guard let actualVal = ScreenCaptureEngine.parseDHashHex(actualHex) else { return }
        let dist = ScreenCaptureEngine.hammingDistance(expectedVal, actualVal)
        if dist > maxHammingDistance {
            throw InputInjectionError.staleTarget(
                expected: expectedHex,
                actual: actualHex,
                distance: dist
            )
        }
    }

    // MARK: - Pointer Actions

    /// Maps normalized action coordinates into global CoreGraphics points, automatically
    /// routing through `screenCapture.activeCaptureRegion` when single-app private capture
    /// is active.
    func resolveCGPoint(
        x: Double,
        y: Double,
        coordScale: Double,
        displayId: CGDirectDisplayID?
    ) -> (point: CGPoint, normX: Double, normY: Double) {
        let activeRegion = screenCapture.activeCaptureRegion
        if coordScale > 0 {
            let nx = x / coordScale
            let ny = y / coordScale
            let pt = DisplayGeometry.normalizedToCGPoint(
                normalizedX: nx,
                normalizedY: ny,
                displayID: displayId,
                captureRegion: activeRegion
            )
            return (pt, nx, ny)
        } else {
            let bounds = DisplayGeometry.effectiveBounds(
                displayID: displayId,
                captureRegion: activeRegion
            )
            let nx = (x - bounds.minX) / max(1.0, bounds.width)
            let ny = (y - bounds.minY) / max(1.0, bounds.height)
            return (CGPoint(x: x, y: y), nx, ny)
        }
    }

    @discardableResult
    func moveCursor(to target: CGPoint, pace: MotionPace = .balanced) async throws -> AXElementInfo {
        try await runWithHudPark(targets: [target]) {
            let preflightInfo = try self.preflightPointerAction(at: target)
            return try await self.withSyntheticBurst {
                let source = try self.makeEventSource()
                let moved = try await self.animateBezierMove(to: target, pace: pace, drag: false, source: source)
                return moved ? self.inspectAXElement(at: target) : preflightInfo
            }
        }
    }

    /// Attempts a mouse-free, zero-animation `AXPress` activation for plain left clicks
    /// on Z-order-verified native pressable controls (`<10 ms`), after running full
    /// safety preflights (Accessibility, Screen Lock, Abort, ComputerUse window check,
    /// and Denylist including System Settings privacy panes).
    /// Returns 4-state `(outcome, axInfo)`: callers fall back to `CGEvent` click ONLY
    /// when `outcome == .notEligible` (never double-clicking on `.uncertain` and never
    /// falling back to a stale coordinate click on `.drifted`).
    func tryFastAXPress(
        at target: CGPoint,
        normalizedX: Double,
        normalizedY: Double,
        displayId: CGDirectDisplayID?
    ) throws -> (outcome: AXControlScanner.AXPressOutcome, axInfo: AXElementInfo?, axStateChanged: Bool) {
        try preflightCommon()
        if isBlockedTargetPoint?(target) == true {
            // Fall back to `click(at:)` so HUD auto-park / safety-gate handling applies.
            return (.notEligible, nil, false)
        }
        let info = inspectAXElement(at: target)
        if let denied = Self.denylistedReason(for: info) {
            throw InputInjectionError.denylistedApplication(denied)
        }
        // Resolve the topmost PID BEFORE pressing so closing a modal/dialog during the press
        // never records the unrelated app exposed behind it.
        let targetPidBeforePress: pid_t? = BackgroundAXExecutor.isEnabled
            ? AXControlScanner.resolveTopmostWindowPid(at: target)
            : nil
        let pressResult = AXControlScanner.tryAXPressWithState(
            atNormalizedX: normalizedX * 1000.0,
            y: normalizedY * 1000.0,
            displayId: displayId,
            coordScale: 1000.0,
            captureRegion: screenCapture.activeCaptureRegion
        )
        switch pressResult.outcome {
        case .pressed:
            if let pressedPid = targetPidBeforePress {
                BackgroundAXExecutor.recordBackgroundTargetPid(pressedPid)
            }
            return (pressResult.outcome, info, pressResult.axStateChanged)
        case .uncertain, .drifted:
            return (pressResult.outcome, info, pressResult.axStateChanged)
        case .notEligible:
            // Return already-inspected AX info so CGEvent fallback skips duplicate AX IPC.
            return (.notEligible, info, false)
        }
    }

    @discardableResult
    func click(
        at target: CGPoint,
        button: MouseButtonKind = .left,
        count: Int = 1,
        modifiers: CGEventFlags = [],
        pace: MotionPace = .balanced,
        preinspectedAXInfo: AXElementInfo? = nil
    ) async throws -> AXElementInfo {
        try await runWithHudPark(targets: [target]) {
            let preflightInfo = try self.preflightPointerAction(at: target, preinspectedAXInfo: preinspectedAXInfo)
            let preflightPid = AXControlScanner.resolveTopmostWindowPid(at: target)
            return try await self.withSyntheticBurst {
                if BackgroundAXExecutor.isEnabled,
                   let hit = BackgroundAXExecutor.resolveWindowAt(point: target, pid: preflightPid),
                   BackgroundAXExecutor.postMouseToPid(
                       pid: hit.pid,
                       point: target,
                       button: button,
                       clickCount: count,
                       modifiers: modifiers,
                       windowID: hit.windowID
                   )
                {
                    return preflightInfo
                }
                BackgroundAXExecutor.clearBackgroundTargetPid()

                let source = try self.makeEventSource()
                let moved = try await self.animateBezierMove(to: target, pace: pace, drag: false, source: source)

                let axInfo: AXElementInfo
                if moved {
                    axInfo = self.inspectAXElement(at: target)
                    if let denied = Self.denylistedReason(for: axInfo) {
                        throw InputInjectionError.denylistedApplication(denied)
                    }
                } else {
                    axInfo = preflightInfo
                }

                let downType: CGEventType = (button == .right) ? .rightMouseDown : .leftMouseDown
                let upType: CGEventType = (button == .right) ? .rightMouseUp : .leftMouseUp
                let cgButton: CGMouseButton = (button == .right) ? .right : .left
                let clicks = max(1, min(count, 3))

                for clickIndex in 1...clicks {
                    try self.checkAbort()
                    guard let down = CGEvent(
                        mouseEventSource: source,
                        mouseType: downType,
                        mouseCursorPosition: target,
                        mouseButton: cgButton
                    ),
                          let up = CGEvent(
                        mouseEventSource: source,
                        mouseType: upType,
                        mouseCursorPosition: target,
                        mouseButton: cgButton
                    )
                    else {
                        let bundle = axInfo.appBundleId ?? "target application"
                        self.onPerAppDenialDetected?(bundle)
                        throw InputInjectionError.perAppInjectionDenied(bundle)
                    }

                    down.setIntegerValueField(.mouseEventClickState, value: Int64(clickIndex))
                    up.setIntegerValueField(.mouseEventClickState, value: Int64(clickIndex))
                    if !modifiers.isEmpty {
                        down.flags = modifiers
                        up.flags = modifiers
                    }
                    var postedUp = false
                    self.markMouseButtonHeld(button)
                    self.tagAndPost(down)
                    defer {
                        if !postedUp {
                            self.tagAndPost(up)
                            self.clearMouseButtonHeld(button)
                        }
                    }
                    let downUpDelayMs = (pace == .fast) ? 6 : 8
                    try await Task.sleep(for: .milliseconds(downUpDelayMs), tolerance: .zero)
                    self.tagAndPost(up)
                    self.clearMouseButtonHeld(button)
                    postedUp = true
                    if clickIndex < clicks {
                        let interClickDelayMs = (clicks >= 3) ? 18 : ((pace == .fast) ? 12 : 15)
                        try await Task.sleep(for: .milliseconds(interClickDelayMs), tolerance: .zero)
                    }
                }
                return axInfo
            }
        }
    }

    func drag(from start: CGPoint, to end: CGPoint, pace: MotionPace = .deliberate) async throws {
        try await runWithHudPark(targets: [start, end]) {
            try self.preflightPointerAction(at: start)
            try self.preflightPointerAction(at: end)
            let startPid = AXControlScanner.resolveTopmostWindowPid(at: start)

            try await self.withSyntheticBurst {
                if BackgroundAXExecutor.isEnabled,
                   let hit = BackgroundAXExecutor.resolveWindowAt(point: start, pid: startPid),
                   BackgroundAXExecutor.postDragToPid(
                       pid: hit.pid,
                       from: start,
                       to: end,
                       windowID: hit.windowID
                   )
                {
                    return
                }
                BackgroundAXExecutor.clearBackgroundTargetPid()

                let source = try self.makeEventSource()
                let approachPace: MotionPace = (pace == .fast) ? .fast : .balanced
                try await self.animateBezierMove(to: start, pace: approachPace, drag: false, source: source)

                guard let down = CGEvent(
                    mouseEventSource: source,
                    mouseType: .leftMouseDown,
                    mouseCursorPosition: start,
                    mouseButton: .left
                ) else {
                    throw InputInjectionError.eventCreationFailed
                }
                var postedUp = false
                self.markMouseButtonHeld(.left)
                self.tagAndPost(down)
                defer {
                    if !postedUp {
                        let releasePos = CGEvent(source: nil)?.location ?? start
                        if let fallbackUp = CGEvent(
                            mouseEventSource: source,
                            mouseType: .leftMouseUp,
                            mouseCursorPosition: releasePos,
                            mouseButton: .left
                        ) {
                            self.tagAndPost(fallbackUp)
                        }
                        self.clearMouseButtonHeld(.left)
                    }
                }
                let preDragDelayMs = (pace == .fast) ? 8 : 20
                try await Task.sleep(for: .milliseconds(preDragDelayMs), tolerance: .zero)

                try await self.animateBezierMove(to: end, pace: pace, drag: true, source: source)

                guard let up = CGEvent(
                    mouseEventSource: source,
                    mouseType: .leftMouseUp,
                    mouseCursorPosition: end,
                    mouseButton: .left
                ) else {
                    throw InputInjectionError.eventCreationFailed
                }
                self.tagAndPost(up)
                self.clearMouseButtonHeld(.left)
                postedUp = true
            }
        }
    }

    func scroll(at target: CGPoint?, deltaX: Int, deltaY: Int, pace: MotionPace = .fast) async throws {
        let targets = target.map { [$0] } ?? []
        try await runWithHudPark(targets: targets) {
            let preflightPid: pid_t?
            if let target {
                try self.preflightPointerAction(at: target)
                preflightPid = AXControlScanner.resolveTopmostWindowPid(at: target)
            } else {
                try self.preflightCommon()
                let bgTargetPid = BackgroundAXExecutor.isEnabled
                    ? BackgroundAXExecutor.currentBackgroundTargetPid()
                    : nil
                let summary = bgTargetPid.map { self.inspectSummary(for: $0) }
                    ?? self.inspectFrontmostSummary()
                if let denied = Self.denylistedReason(for: summary) {
                    throw InputInjectionError.denylistedApplication(denied)
                }
                preflightPid = bgTargetPid
            }

            try await self.withSyntheticBurst {
                // Native macOS scroll views & background mode: try AX scrollbar adjustment
                // (`kAXVerticalScrollBarAttribute` / `kAXHorizontalScrollBarAttribute`) first
                // only when background AX execution is enabled.
                if BackgroundAXExecutor.isEnabled,
                   BackgroundAXExecutor.scrollViaAX(
                       at: target,
                       pid: preflightPid,
                       deltaX: deltaX,
                       deltaY: deltaY
                   )
                {
                    return
                }

                if BackgroundAXExecutor.isEnabled,
                   let target,
                   let hit = BackgroundAXExecutor.resolveWindowAt(point: target, pid: preflightPid),
                   BackgroundAXExecutor.postScrollToPid(
                       pid: hit.pid,
                       point: target,
                       deltaX: deltaX,
                       deltaY: deltaY,
                       windowID: hit.windowID
                   )
                {
                    return
                }

                let source = try self.makeEventSource()
                if let target {
                    try await self.animateBezierMove(to: target, pace: pace, drag: false, source: source)
                }
                // Negate axes safely (guarding against Int.min overflow) so positive deltaY
                // scrolls down and positive deltaX scrolls right.
                let negY = (deltaY == Int.min) ? Int32.max : Int32(clamping: -deltaY)
                let negX = (deltaX == Int.min) ? Int32.max : Int32(clamping: -deltaX)
                guard let scrollEvent = CGEvent(
                    scrollWheelEvent2Source: source,
                    units: .pixel,
                    wheelCount: 2,
                    wheel1: negY,
                    wheel2: negX,
                    wheel3: 0
                ) else {
                    throw InputInjectionError.eventCreationFailed
                }
                self.tagAndPost(scrollEvent)
            }
        }
    }

    private final class SendableBox<T>: @unchecked Sendable {
        var value: T?
    }

    private func runWithHudPark<T: Sendable>(
        targets: [CGPoint],
        _ body: @escaping @Sendable () async throws -> T
    ) async throws -> T {
        guard !targets.isEmpty, let parker = withHudParkedIfNeeded else {
            return try await body()
        }
        let box = SendableBox<T>()
        try await parker(targets) {
            box.value = try await body()
        }
        guard let value = box.value else {
            throw InputInjectionError.eventCreationFailed
        }
        return value
    }

    // MARK: - Keyboard Actions

    func typeText(
        _ text: String,
        pace: ActionSpeed = .balanced,
        holdTimeoutSeconds: TimeInterval = 15.0
    ) async throws {
        try await waitWhileComposerFocused(timeoutSeconds: holdTimeoutSeconds)
        let bgTargetPid = BackgroundAXExecutor.isEnabled
            ? BackgroundAXExecutor.currentBackgroundTargetPid()
            : nil
        try preflightKeyboardAction(targetPid: bgTargetPid)

        let utf16Units = Array(text.utf16)
        guard !utf16Units.isEmpty else { return }

        let chunkDelayNs = max(pace.typingChunkDelayNanoseconds, 1_500_000)

        try await withSyntheticBurst {
            try checkAbort()
            if BackgroundAXExecutor.isEnabled,
               let targetPid = bgTargetPid ?? NSWorkspace.shared.frontmostApplication?.processIdentifier,
               let focusedEl = BackgroundAXExecutor.focusedElement(for: targetPid)
            {
                switch BackgroundAXExecutor.typeTextViaAX(text, pid: targetPid, element: focusedEl) {
                case .inserted, .uncertain:
                    return
                case .notSupported:
                    break
                }
            }

            // When targeting a background-clicked app, route fallback chunks directly to
            // that PID via `CGEvent.postToPid` so keystrokes never leak into the user's
            // unrelated frontmost application.
            if let targetPid = bgTargetPid {
                var offset = 0
                while offset < utf16Units.count {
                    try checkAbort()
                    if isComposerFocused?() == true {
                        try await waitWhileComposerFocused(timeoutSeconds: holdTimeoutSeconds)
                        try preflightKeyboardAction(targetPid: targetPid)
                    }
                    if isSecureInputEnabled?() == true {
                        throw InputInjectionError.secureInputActive
                    }
                    let unit = utf16Units[offset]
                    if unit == 0x000A || unit == 0x000D || unit == 0x0009 {
                        let vk: CGKeyCode = (unit == 0x0009) ? CGKeyCode(kVK_Tab) : CGKeyCode(kVK_Return)
                        guard BackgroundAXExecutor.postKeyToPid(vk, flags: [], pid: targetPid) else {
                            throw InputInjectionError.eventCreationFailed
                        }
                        if unit == 0x000D && offset + 1 < utf16Units.count && utf16Units[offset + 1] == 0x000A {
                            offset += 2
                        } else {
                            offset += 1
                        }
                        if offset < utf16Units.count {
                            try await Task.sleep(nanoseconds: chunkDelayNs)
                        }
                        continue
                    }

                    let maxEnd = min(offset + Self.maxUnicodeChunkUTF16, utf16Units.count)
                    var end = offset
                    while end < maxEnd {
                        let u = utf16Units[end]
                        if u == 0x000A || u == 0x000D || u == 0x0009 {
                            break
                        }
                        end += 1
                    }
                    if end < utf16Units.count && end > offset && UTF16.isLeadSurrogate(utf16Units[end - 1]) {
                        if end - offset > 1 {
                            end -= 1
                        } else if end + 1 <= utf16Units.count {
                            end += 1
                        }
                    }
                    let chunk = Array(utf16Units[offset..<end])
                    guard BackgroundAXExecutor.postUnicodeChunkToPid(chunk, pid: targetPid) else {
                        throw InputInjectionError.eventCreationFailed
                    }
                    offset = end
                    if offset < utf16Units.count {
                        try await Task.sleep(nanoseconds: chunkDelayNs)
                    }
                }
                return
            }

            if pace != .deliberate,
               utf16Units.count >= 40,
               !utf16Units.contains(where: { $0 == 0x000A || $0 == 0x000D || $0 == 0x0009 })
            {
                switch Self.tryAXSelectedTextInsert(text, utf16Count: utf16Units.count) {
                case .inserted, .uncertain:
                    return
                case .notSupported:
                    break
                }
            }

            let source = try makeEventSource()
            var offset = 0
            while offset < utf16Units.count {
                try checkAbort()
                if isComposerFocused?() == true {
                    try await waitWhileComposerFocused(timeoutSeconds: holdTimeoutSeconds)
                    try preflightKeyboardAction()
                }
                if isSecureInputEnabled?() == true {
                    throw InputInjectionError.secureInputActive
                }

                let unit = utf16Units[offset]
                // Dispatch newlines and tabs as real virtual key events so apps/terminals handle them natively.
                if unit == 0x000A || unit == 0x000D || unit == 0x0009 {
                    let vk: CGKeyCode = (unit == 0x0009) ? CGKeyCode(kVK_Tab) : CGKeyCode(kVK_Return)
                    guard let down = CGEvent(keyboardEventSource: source, virtualKey: vk, keyDown: true),
                          let up = CGEvent(keyboardEventSource: source, virtualKey: vk, keyDown: false)
                    else {
                        let bundle = NSWorkspace.shared.frontmostApplication?.bundleIdentifier ?? "frontmost app"
                        onPerAppDenialDetected?(bundle)
                        throw InputInjectionError.perAppInjectionDenied(bundle)
                    }
                    var postedUp = false
                    tagAndPost(down)
                    defer {
                        if !postedUp {
                            tagAndPost(up)
                        }
                    }
                    tagAndPost(up)
                    postedUp = true

                    if unit == 0x000D && offset + 1 < utf16Units.count && utf16Units[offset + 1] == 0x000A {
                        offset += 2
                    } else {
                        offset += 1
                    }
                    if offset < utf16Units.count {
                        try await Task.sleep(nanoseconds: chunkDelayNs)
                    }
                    continue
                }

                let maxEnd = min(offset + Self.maxUnicodeChunkUTF16, utf16Units.count)
                var end = offset
                while end < maxEnd {
                    let u = utf16Units[end]
                    if u == 0x000A || u == 0x000D || u == 0x0009 {
                        break
                    }
                    end += 1
                }
                // Never split a UTF-16 surrogate pair across chunk boundaries.
                if end < utf16Units.count && end > offset && UTF16.isLeadSurrogate(utf16Units[end - 1]) {
                    if end - offset > 1 {
                        end -= 1
                    } else if end + 1 <= utf16Units.count {
                        end += 1
                    }
                }
                let chunk = Array(utf16Units[offset..<end])

                guard let down = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: true),
                      let up = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: false)
                else {
                    let bundle = NSWorkspace.shared.frontmostApplication?.bundleIdentifier ?? "frontmost app"
                    onPerAppDenialDetected?(bundle)
                    throw InputInjectionError.perAppInjectionDenied(bundle)
                }

                down.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
                up.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
                var postedUp = false
                tagAndPost(down)
                defer {
                    if !postedUp {
                        tagAndPost(up)
                    }
                }
                tagAndPost(up)
                postedUp = true

                offset = end
                if offset < utf16Units.count {
                    try await Task.sleep(nanoseconds: chunkDelayNs)
                }
            }
        }
    }

    func pressKeyCombo(
        keyCode: CGKeyCode,
        modifiers: CGEventFlags = [],
        holdTimeoutSeconds: TimeInterval = 15.0
    ) async throws {
        try await waitWhileComposerFocused(timeoutSeconds: holdTimeoutSeconds)
        let bgTargetPid = BackgroundAXExecutor.isEnabled
            ? BackgroundAXExecutor.currentBackgroundTargetPid()
            : nil
        try preflightKeyboardAction(targetPid: bgTargetPid)

        if let nxKeyType = Self.nxMediaKeyType(for: keyCode) {
            try await withSyntheticBurst {
                guard let down = NSEvent.otherEvent(
                    with: .systemDefined,
                    location: .zero,
                    modifierFlags: NSEvent.ModifierFlags(rawValue: 0xa00),
                    timestamp: 0,
                    windowNumber: 0,
                    context: nil,
                    subtype: 8,
                    data1: (nxKeyType << 16) | (0xa << 8),
                    data2: -1
                )?.cgEvent,
                      let up = NSEvent.otherEvent(
                    with: .systemDefined,
                    location: .zero,
                    modifierFlags: NSEvent.ModifierFlags(rawValue: 0xb00),
                    timestamp: 0,
                    windowNumber: 0,
                    context: nil,
                    subtype: 8,
                    data1: (nxKeyType << 16) | (0xb << 8),
                    data2: -1
                )?.cgEvent
                else {
                    throw InputInjectionError.eventCreationFailed
                }
                var postedUp = false
                tagAndPost(down)
                defer {
                    if !postedUp {
                        tagAndPost(up)
                    }
                }
                try await Task.sleep(for: .milliseconds(8), tolerance: .zero)
                tagAndPost(up)
                postedUp = true
            }
            return
        }

        try await withSyntheticBurst {
            if BackgroundAXExecutor.isEnabled,
               let targetPid = bgTargetPid ?? NSWorkspace.shared.frontmostApplication?.processIdentifier
            {
                if BackgroundAXExecutor.postKeyToPid(keyCode, flags: modifiers, pid: targetPid) {
                    return
                }
                if bgTargetPid != nil,
                   targetPid != NSWorkspace.shared.frontmostApplication?.processIdentifier
                {
                    throw InputInjectionError.eventCreationFailed
                }
            }
            let source = try makeEventSource()
            guard let down = CGEvent(keyboardEventSource: source, virtualKey: keyCode, keyDown: true),
                  let up = CGEvent(keyboardEventSource: source, virtualKey: keyCode, keyDown: false)
            else {
                let bundle = NSWorkspace.shared.frontmostApplication?.bundleIdentifier ?? "frontmost app"
                onPerAppDenialDetected?(bundle)
                throw InputInjectionError.perAppInjectionDenied(bundle)
            }
            if !modifiers.isEmpty {
                down.flags.formUnion(modifiers)
                up.flags.formUnion(modifiers)
            }
            var postedUp = false
            tagAndPost(down)
            defer {
                if !postedUp {
                    tagAndPost(up)
                }
            }
            try await Task.sleep(for: .milliseconds(8), tolerance: .zero)
            tagAndPost(up)
            postedUp = true
        }
    }

    // MARK: - App Launching & Clip Capture

    func openApp(bundleId: String?, appName: String?) async throws {
        try preflightCommon()

        if let bundleId, Self.denylistedBundleIds.contains(bundleId) {
            throw InputInjectionError.denylistedApplication(bundleId)
        }

        let appURL: URL?
        if let bundleId, !bundleId.isEmpty {
            appURL = NSWorkspace.shared.urlForApplication(withBundleIdentifier: bundleId)
        } else if let appName, !appName.isEmpty {
            appURL = Self.resolveAppURL(named: appName)
        } else {
            appURL = nil
        }

        guard let resolvedURL = appURL else {
            let requested = bundleId ?? appName ?? "unknown"
            if let appName, !appName.isEmpty {
                let near = AppNameIndex.shared.closestInstalledAppNames(for: appName, limit: 4)
                if !near.isEmpty {
                    throw InputInjectionError.appNotFound("\(requested) (closest installed apps: \(near.joined(separator: ", ")); if it is a web app, use open_url)")
                }
                throw InputInjectionError.appNotFound("\(requested) (not installed as a macOS desktop app; if it is a web app, use open_url)")
            }
            throw InputInjectionError.appNotFound(requested)
        }

        if let resolvedBundle = Bundle(url: resolvedURL)?.bundleIdentifier,
           Self.denylistedBundleIds.contains(resolvedBundle)
        {
            throw InputInjectionError.denylistedApplication(resolvedBundle)
        }

        let config = NSWorkspace.OpenConfiguration()
        config.activates = true
        BackgroundAXExecutor.clearBackgroundTargetPid()
        _ = try await NSWorkspace.shared.openApplication(at: resolvedURL, configuration: config)
    }

    // MARK: - URL Opening & Clip Capture

    static func validatedWebURL(from raw: String) -> URL? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty,
              let components = URLComponents(string: trimmed),
              let scheme = components.scheme?.lowercased(),
              (scheme == "http" || scheme == "https"),
              let host = components.host?.trimmingCharacters(in: .whitespacesAndNewlines),
              !host.isEmpty,
              let url = components.url
        else {
            return nil
        }
        return url
    }

    func openURL(_ rawURL: String) async throws {
        try preflightCommon()
        guard let url = Self.validatedWebURL(from: rawURL) else {
            throw InputInjectionError.invalidURL(rawURL)
        }
        let opened = await MainActor.run {
            NSWorkspace.shared.open(url)
        }
        if !opened {
            throw InputInjectionError.invalidURL(rawURL)
        }
    }

    func captureClip(
        mode: String? = nil,
        displayId: CGDirectDisplayID?,
        region: NormalizedRegion? = nil,
        durationSeconds: Double? = nil
    ) async throws -> ClipCaptureResult {
        try preflightCommon()

        let normalizedMode = mode?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let effectiveMode: String
        if normalizedMode == "recording" {
            effectiveMode = "recording"
        } else if normalizedMode == "region" || (normalizedMode == nil && region != nil) {
            effectiveMode = "region"
        } else if normalizedMode == nil, let dur = durationSeconds, dur >= 1.0 {
            effectiveMode = "recording"
        } else {
            effectiveMode = "screenshot"
        }

        let desktopDir = Self.clipOutputDirectory()
        let stamp = Self.clipTimestampString()

        if effectiveMode == "recording" {
            let clampedDuration = min(max(durationSeconds ?? 3.0, 1.0), 5.0)
            let fps: Int32 = 4
            let stepSeconds = 1.0 / Double(fps)
            let frameCount = max(4, Int((clampedDuration * Double(fps)).rounded()))
            var frames: [CGImage] = []
            frames.reserveCapacity(frameCount)

            for index in 0..<frameCount {
                try checkAbort()
                let tickStart = ProcessInfo.processInfo.systemUptime
                var image = try await screenCapture.latestImageOrCapture(
                    displayId: displayId,
                    maxAgeSeconds: 0.15
                )
                if let region {
                    image = ScreenCaptureEngine.cropNormalized(
                        image,
                        x: region.x,
                        y: region.y,
                        width: region.width,
                        height: region.height,
                        scale: region.scale
                    )
                }
                frames.append(image)

                if index + 1 < frameCount {
                    let spent = ProcessInfo.processInfo.systemUptime - tickStart
                    let remaining = stepSeconds - spent
                    if remaining > 0.005 {
                        try await Task.sleep(nanoseconds: UInt64(remaining * 1_000_000_000))
                    }
                }
            }

            let mp4URL = Self.uniqueFileURL(in: desktopDir, stem: "adk-computer-use-recording-\(stamp)", ext: "mp4")
            let savedURL: URL
            do {
                try await ScreenCaptureEngine.writeMP4(frames: frames, fps: fps, to: mp4URL)
                savedURL = mp4URL
            } catch {
                // Clean fallback to animated PNG if H.264 MP4 export is unavailable.
                let apngURL = Self.uniqueFileURL(in: desktopDir, stem: "adk-computer-use-recording-\(stamp)", ext: "png")
                try ScreenCaptureEngine.writeAnimatedPng(frames: frames, fps: fps, to: apngURL)
                savedURL = apngURL
            }

            let previewB64 = frames.last
                .flatMap { ScreenCaptureEngine.encodeJpegWithinBudget($0, maxBytes: 48 * 1024)?.data }?
                .base64EncodedString()

            return ClipCaptureResult(
                mode: "recording",
                clipPath: savedURL.path,
                clipB64: previewB64
            )
        }

        // Screenshot or normalized 0..1000 region crop.
        var image = try await screenCapture.latestImageOrCapture(displayId: displayId)
        if let region {
            image = ScreenCaptureEngine.cropNormalized(
                image,
                x: region.x,
                y: region.y,
                width: region.width,
                height: region.height,
                scale: region.scale
            )
        }

        guard let pngData = ScreenCaptureEngine.encodePng(image) else {
            throw ScreenCaptureError.clipWriteFailed("PNG encoding failed")
        }

        let pngURL = Self.uniqueFileURL(in: desktopDir, stem: "adk-computer-use-clip-\(stamp)", ext: "png")
        try pngData.write(to: pngURL, options: .atomic)

        let imageForPasteboard = image
        await MainActor.run {
            let pb = NSPasteboard.general
            pb.clearContents()
            let nsImage = NSImage(
                cgImage: imageForPasteboard,
                size: NSSize(width: imageForPasteboard.width, height: imageForPasteboard.height)
            )
            pb.writeObjects([nsImage])
            pb.setData(pngData, forType: .png)
        }

        let compactJpegB64 = ScreenCaptureEngine
            .encodeJpegWithinBudget(image, maxBytes: 48 * 1024)?
            .data
            .base64EncodedString()

        return ClipCaptureResult(
            mode: effectiveMode,
            clipPath: pngURL.path,
            clipB64: compactJpegB64
        )
    }

    private static func clipOutputDirectory() -> URL {
        let desktop = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Desktop", isDirectory: true)
        var isDir: ObjCBool = false
        if FileManager.default.fileExists(atPath: desktop.path, isDirectory: &isDir), isDir.boolValue {
            return desktop
        }
        do {
            try FileManager.default.createDirectory(at: desktop, withIntermediateDirectories: true)
            return desktop
        } catch {
            return FileManager.default.temporaryDirectory
        }
    }

    private static func clipTimestampString() -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.dateFormat = "yyyyMMdd-HHmmss"
        return formatter.string(from: Date())
    }

    private static func uniqueFileURL(in dir: URL, stem: String, ext: String) -> URL {
        let base = dir.appendingPathComponent("\(stem).\(ext)")
        if !FileManager.default.fileExists(atPath: base.path) {
            return base
        }
        let ms = Int64(Date().timeIntervalSince1970 * 1000) % 1000
        return dir.appendingPathComponent("\(stem)-\(String(format: "%03d", ms)).\(ext)")
    }

    // MARK: - Smooth Quadratic Bezier Cursor Motion

    @discardableResult
    private func animateBezierMove(
        to target: CGPoint,
        pace: MotionPace,
        drag: Bool,
        source: CGEventSource
    ) async throws -> Bool {
        let start = CGEvent(source: nil)?.location ?? target
        let dx = target.x - start.x
        let dy = target.y - start.y
        let distance = hypot(dx, dy)

        let eventType: CGEventType = drag ? .leftMouseDragged : .mouseMoved

        // In `.fast` mode (non-drag), perform an instant 1-hop snap with zero pre/post sleep
        // (saving 8 ms wake ticks per move) while preserving `computerUseEventTag` tagging + abort checks.
        // `.balanced` and `.deliberate` always animate the Bezier move even when the ghost cursor is hidden.
        let skipAnimation = !drag && pace == .fast
        if distance < 1.5 || skipAnimation {
            try checkAbort()
            guard let ev = CGEvent(
                mouseEventSource: source,
                mouseType: eventType,
                mouseCursorPosition: target,
                mouseButton: .left
            ) else {
                throw InputInjectionError.eventCreationFailed
            }
            tagAndPost(ev)
            return false
        }

        // Subtle perpendicular arc control point for natural cursor motion.
        let midX = (start.x + target.x) * 0.5
        let midY = (start.y + target.y) * 0.5
        let invDist = 1.0 / max(distance, 1.0)
        let perpX = -dy * invDist
        let perpY = dx * invDist
        let arcOffset = min(72.0, distance * 0.14)
        let control = CGPoint(x: midX + perpX * arcOffset, y: midY + perpY * arcOffset)

        let distanceScale = min(1.0, max(0.35, sqrt(Double(distance) / 600.0)))
        let duration = max(0.008, pace.durationSeconds * distanceScale)
        let t0 = ProcessInfo.processInfo.systemUptime

        while true {
            try checkAbort()
            let remaining = duration - (ProcessInfo.processInfo.systemUptime - t0)
            if remaining > 0 {
                if remaining >= 0.008 {
                    try await Task.sleep(for: .milliseconds(8), tolerance: .zero)
                } else {
                    let remMs = max(1, Int((remaining * 1000.0).rounded(.up)))
                    try await Task.sleep(for: .milliseconds(remMs), tolerance: .zero)
                }
            }
            try checkAbort()
            let t = min(1.0, (ProcessInfo.processInfo.systemUptime - t0) / duration)
            // Smoothstep easing: 3t^2 - 2t^3
            let u = CGFloat(t * t * (3.0 - 2.0 * t))
            let oneMinusU = 1.0 - u
            let x = oneMinusU * oneMinusU * start.x
                + 2.0 * oneMinusU * u * control.x
                + u * u * target.x
            let y = oneMinusU * oneMinusU * start.y
                + 2.0 * oneMinusU * u * control.y
                + u * u * target.y
            let pt = (t >= 1.0) ? target : CGPoint(x: x, y: y)

            guard let moveEvent = CGEvent(
                mouseEventSource: source,
                mouseType: eventType,
                mouseCursorPosition: pt,
                mouseButton: .left
            ) else {
                throw InputInjectionError.eventCreationFailed
            }
            tagAndPost(moveEvent)
            if t >= 1.0 {
                break
            }
        }

        // Detect macOS per-app synthetic input denial if cursor refused to move over a non-trivial span.
        // WindowServer processes `.cghidEventTap` events asynchronously (especially `.leftMouseDragged`),
        // so poll briefly before concluding the event was dropped.
        let cursorMoved = try await Self.verifySyntheticCursorMoved(
            from: start,
            to: target,
            distance: distance,
            drag: drag,
            warpCursor: { [self] pt in
                let err = CGWarpMouseCursorPosition(pt)
                if err == .success {
                    self.onAgentPointerMoved?(pt)
                }
                return err
            },
            sleepMs: { [self] ms in
                try await Task.sleep(for: .milliseconds(ms), tolerance: .zero)
                try self.checkAbort()
            }
        )
        if !cursorMoved {
            let bundle = inspectAXElement(at: target).appBundleId
                ?? NSWorkspace.shared.frontmostApplication?.bundleIdentifier
                ?? "unknown app"
            onPerAppDenialDetected?(bundle)
            throw InputInjectionError.perAppInjectionDenied(bundle)
        }
        return true
    }

    /// Verifies that WindowServer applied a synthetic pointer move over a non-trivial span.
    ///
    /// Returns immediately with zero delay when the first location query already shows motion.
    /// Otherwise polls up to `maxPolls` times (`pollIntervalMs` apart) so asynchronous
    /// `.cghidEventTap` cursor updates (particularly `.leftMouseDragged`, which lag ~5–25 ms)
    /// do not trigger false `.perAppInjectionDenied` errors. For drags where the HID left button
    /// is genuinely down, performs a final `CGWarpMouseCursorPosition` settle check before
    /// concluding denial.
    static func verifySyntheticCursorMoved(
        from start: CGPoint,
        to target: CGPoint,
        distance: CGFloat,
        drag: Bool,
        maxPolls: Int = 4,
        pollIntervalMs: Int = 8,
        readLocation: @Sendable () -> CGPoint? = { CGEvent(source: nil)?.location },
        isLeftButtonDown: @Sendable () -> Bool = { CGEventSource.buttonState(.hidSystemState, button: .left) },
        warpCursor: @Sendable (CGPoint) -> CGError = { CGWarpMouseCursorPosition($0) },
        sleepMs: @Sendable (Int) async throws -> Void = { ms in
            try await Task.sleep(for: .milliseconds(ms), tolerance: .zero)
        }
    ) async throws -> Bool {
        guard distance > 16.0 else { return true }

        func hasCursorMoved(_ loc: CGPoint) -> Bool {
            let movedFromStart = hypot(loc.x - start.x, loc.y - start.y)
            let remainingToTarget = hypot(loc.x - target.x, loc.y - target.y)
            return !(movedFromStart < 2.0 && remainingToTarget > 14.0)
        }

        guard let initial = readLocation() else { return true }
        if hasCursorMoved(initial) {
            return true
        }

        let polls = max(0, maxPolls)
        for _ in 0..<polls {
            try await sleepMs(pollIntervalMs)
            guard let polled = readLocation() else { return true }
            if hasCursorMoved(polled) {
                return true
            }
        }

        if drag && isLeftButtonDown() {
            if warpCursor(target) == .success {
                try await sleepMs(pollIntervalMs)
                if let settled = readLocation(), hasCursorMoved(settled) {
                    return true
                }
            }
        }

        return false
    }

    // MARK: - Preflight & Helpers

    private func preflightCommon() throws {
        guard AXIsProcessTrusted() else {
            throw InputInjectionError.accessibilityNotGranted
        }
        if isScreenLocked?() == true {
            throw InputInjectionError.screenLocked
        }
        try checkAbort()
    }

    @discardableResult
    private func preflightPointerAction(
        at target: CGPoint,
        preinspectedAXInfo: AXElementInfo? = nil
    ) throws -> AXElementInfo {
        try preflightCommon()
        if isBlockedTargetPoint?(target) == true {
            throw InputInjectionError.targetInsideComputerUseWindow
        }
        let info = preinspectedAXInfo ?? inspectAXElement(at: target)
        if let denied = Self.denylistedReason(for: info) {
            throw InputInjectionError.denylistedApplication(denied)
        }
        return info
    }

    private func preflightKeyboardAction(targetPid: pid_t? = nil) throws {
        try preflightCommon()
        if isSecureInputEnabled?() == true {
            throw InputInjectionError.secureInputActive
        }
        let summary = targetPid.map { inspectSummary(for: $0) } ?? inspectFrontmostSummary()
        if summary.isSecureField {
            throw InputInjectionError.secureTextFieldBlocked
        }
        if let denied = Self.denylistedReason(for: summary) {
            throw InputInjectionError.denylistedApplication(denied)
        }
    }

    private func checkAbort() throws {
        if let reason = shouldAbortAction?() {
            throw InputInjectionError.abortedByUser(reason)
        }
    }

    private func waitWhileComposerFocused(timeoutSeconds: TimeInterval) async throws {
        let deadline = ProcessInfo.processInfo.systemUptime + timeoutSeconds
        while isComposerFocused?() == true {
            try checkAbort()
            if ProcessInfo.processInfo.systemUptime >= deadline {
                throw InputInjectionError.heldForComposerTimeout
            }
            try await Task.sleep(nanoseconds: 50_000_000)
        }
    }

    private func makeEventSource() throws -> CGEventSource {
        guard let source = CGEventSource(stateID: .privateState) else {
            throw InputInjectionError.eventCreationFailed
        }
        source.localEventsSuppressionInterval = 0.0
        return source
    }

    private func tagAndPost(_ event: CGEvent) {
        event.setIntegerValueField(.eventSourceUserData, value: Self.computerUseEventTag)
        event.post(tap: .cghidEventTap)
    }

    private func withSyntheticBurst<T>(_ body: () async throws -> T) async throws -> T {
        onBurstStateChanged?(true)
        defer { onBurstStateChanged?(false) }
        return try await body()
    }

    private static func resolveAppURL(named appName: String) -> URL? {
        let trimmed = appName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }

        // Prioritize the localized InfoPlist.strings index (exact bundle ID -> exact canonical
        // identity -> exact localized name -> diacritic-folded localized name) and strictly
        // reject ambiguous collisions instead of guessing.
        switch AppNameIndex.shared.resolve(trimmed) {
        case .matched(let indexed):
            return indexed.url
        case .ambiguous:
            return nil
        case .notFound:
            break
        }

        let baseName = trimmed.lowercased().hasSuffix(".app")
            ? String(trimmed.dropLast(4))
            : trimmed

        // Fallback for running apps installed outside standard /Applications directories
        // (only when unambiguous across running processes).
        let matchingRunning = NSWorkspace.shared.runningApplications.filter { app in
            guard !app.isTerminated, let name = app.localizedName else { return false }
            return name.caseInsensitiveCompare(baseName) == .orderedSame
        }
        let uniqueRunningURLs = Set(matchingRunning.compactMap { $0.bundleURL?.standardizedFileURL })
        if uniqueRunningURLs.count == 1, let onlyURL = uniqueRunningURLs.first {
            return onlyURL
        }

        return nil
    }

    static func eventFlags(for modifiers: [String]?) -> CGEventFlags {
        guard let modifiers else { return [] }
        var flags: CGEventFlags = []
        for raw in modifiers {
            switch raw.lowercased() {
            case "cmd", "command", "meta", "super":
                flags.insert(.maskCommand)
            case "shift":
                flags.insert(.maskShift)
            case "alt", "opt", "option":
                flags.insert(.maskAlternate)
            case "ctrl", "control":
                flags.insert(.maskControl)
            case "fn":
                flags.insert(.maskSecondaryFn)
            default:
                break
            }
        }
        return flags
    }

    /// Parses combo strings like `"cmd+c"`, `"cmd+shift+z"`, and `"cmd++"` cleanly,
    /// resolving printable characters through the active macOS keyboard layout (`UCKeyTranslate`)
    /// so shortcuts work accurately on AZERTY, QWERTZ, ISO, and non-Latin layouts.
    static func parseKeyCombo(
        _ rawKey: String,
        additionalModifiers: CGEventFlags = []
    ) -> (keyCode: CGKeyCode, modifiers: CGEventFlags)? {
        if rawKey == " " {
            return resolveKey(for: "space", modifiers: additionalModifiers)
        }
        let trimmed = rawKey.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }

        var flags = additionalModifiers
        if rawKey.hasSuffix("+ ") {
            let prefix = String(rawKey.dropLast(2))
            let modParts = prefix
                .split(separator: "+")
                .map { $0.trimmingCharacters(in: .whitespaces) }
                .filter { !$0.isEmpty }
            if !modParts.isEmpty {
                flags.formUnion(eventFlags(for: modParts))
                return resolveKey(for: "space", modifiers: flags)
            }
        }
        if trimmed == "+" {
            return resolveKey(for: "+", modifiers: flags)
        }

        if trimmed.hasSuffix("++") {
            let prefix = String(trimmed.dropLast(2))
            let modParts = prefix
                .split(separator: "+")
                .map { $0.trimmingCharacters(in: .whitespaces) }
                .filter { !$0.isEmpty }
            flags.formUnion(eventFlags(for: modParts))
            return resolveKey(for: "+", modifiers: flags)
        }

        if trimmed.contains("+") {
            let parts = trimmed
                .split(separator: "+")
                .map { $0.trimmingCharacters(in: .whitespaces) }
                .filter { !$0.isEmpty }
            if parts.count >= 2, let last = parts.last {
                flags.formUnion(eventFlags(for: Array(parts.dropLast())))
                if let resolved = resolveKey(for: last, modifiers: flags) {
                    return resolved
                }
            }
        }

        return resolveKey(for: trimmed, modifiers: flags)
    }

    private static func layoutCharacter(for keyName: String) -> Character? {
        switch keyName.lowercased() {
        case "=", "equal", "equals": return "="
        case "+", "plus": return "+"
        case "-", "minus", "hyphen": return "-"
        case "[", "leftbracket", "bracketleft": return "["
        case "]", "rightbracket", "bracketright": return "]"
        case "\\", "backslash": return "\\"
        case ";", "semicolon": return ";"
        case "'", "quote", "apostrophe": return "'"
        case ",", "comma": return ","
        case ".", "period", "dot": return "."
        case "/", "slash": return "/"
        case "`", "grave", "backtick", "backquote": return "`"
        default:
            let lower = keyName.lowercased()
            if lower.count == 1, let ch = lower.first, ch.isASCII, (ch.isLetter || ch.isNumber) {
                return ch
            }
            return nil
        }
    }

    private static func resolveKey(
        for name: String,
        modifiers: CGEventFlags
    ) -> (keyCode: CGKeyCode, modifiers: CGEventFlags)? {
        var flags = modifiers
        if let ch = layoutCharacter(for: name),
           let mapping = KeyboardLayout.shared.keyMapping(for: ch)
        {
            let isDigit = ch.isASCII && ch.isNumber
            let isLetter = ch.isASCII && ch.isLetter
            // For punctuation/symbols (e.g. `=` / `+` on ISO/QWERTZ), include the layout's
            // Shift/Option flags so `cmd+=` and `cmd++` resolve accurately. For Cmd+digit on
            // AZERTY (where top-row digits require Shift to type), keep raw Cmd+keyCode.
            if !isLetter && !(isDigit && flags.contains(.maskCommand)) {
                if mapping.needsShift {
                    flags.insert(.maskShift)
                }
                if mapping.needsOption {
                    flags.insert(.maskAlternate)
                }
            }
            return (mapping.keyCode, flags)
        }
        guard let code = keyCode(for: name) else { return nil }
        return (code, flags)
    }

    static func keyCode(for name: String) -> CGKeyCode? {
        if let ch = layoutCharacter(for: name),
           let mapping = KeyboardLayout.shared.keyMapping(for: ch)
        {
            return mapping.keyCode
        }
        switch name.lowercased() {
        case "return", "enter": return CGKeyCode(kVK_Return)
        case "media_play_pause", "play_pause", "playpause", "mediaplaypause": return Self.mediaPlayPauseKeyCode
        case "volume_up", "volumeup", "audiovolumeup", "media_volume_up": return Self.mediaVolumeUpKeyCode
        case "volume_down", "volumedown", "audiovolumedown", "media_volume_down": return Self.mediaVolumeDownKeyCode
        case "volume_mute", "volumemute", "audiovolumemute", "media_mute", "mute": return Self.mediaVolumeMuteKeyCode
        case "media_next_track", "medianexttrack", "next_track", "nexttrack": return Self.mediaNextTrackKeyCode
        case "media_prev_track", "mediaprevtrack", "prev_track", "prevtrack", "previous_track", "mediaprevioustrack": return Self.mediaPrevTrackKeyCode
        case "tab": return CGKeyCode(kVK_Tab)
        case "space", " ": return CGKeyCode(kVK_Space)
        case "delete", "backspace": return CGKeyCode(kVK_Delete)
        case "forwarddelete", "del": return CGKeyCode(kVK_ForwardDelete)
        case "escape", "esc": return CGKeyCode(kVK_Escape)
        case "left", "arrowleft": return CGKeyCode(kVK_LeftArrow)
        case "right", "arrowright": return CGKeyCode(kVK_RightArrow)
        case "up", "arrowup": return CGKeyCode(kVK_UpArrow)
        case "down", "arrowdown": return CGKeyCode(kVK_DownArrow)
        case "home": return CGKeyCode(kVK_Home)
        case "end": return CGKeyCode(kVK_End)
        case "pageup": return CGKeyCode(kVK_PageUp)
        case "pagedown": return CGKeyCode(kVK_PageDown)
        case "=", "+", "equal", "equals", "plus": return CGKeyCode(kVK_ANSI_Equal)
        case "-", "minus", "hyphen": return CGKeyCode(kVK_ANSI_Minus)
        case "[", "leftbracket", "bracketleft": return CGKeyCode(kVK_ANSI_LeftBracket)
        case "]", "rightbracket", "bracketright": return CGKeyCode(kVK_ANSI_RightBracket)
        case "\\", "backslash": return CGKeyCode(kVK_ANSI_Backslash)
        case ";", "semicolon": return CGKeyCode(kVK_ANSI_Semicolon)
        case "'", "quote", "apostrophe": return CGKeyCode(kVK_ANSI_Quote)
        case ",", "comma": return CGKeyCode(kVK_ANSI_Comma)
        case ".", "period", "dot": return CGKeyCode(kVK_ANSI_Period)
        case "/", "slash": return CGKeyCode(kVK_ANSI_Slash)
        case "`", "grave", "backtick", "backquote": return CGKeyCode(kVK_ANSI_Grave)
        case "f1": return CGKeyCode(kVK_F1)
        case "f2": return CGKeyCode(kVK_F2)
        case "f3": return CGKeyCode(kVK_F3)
        case "f4": return CGKeyCode(kVK_F4)
        case "f5": return CGKeyCode(kVK_F5)
        case "f6": return CGKeyCode(kVK_F6)
        case "f7": return CGKeyCode(kVK_F7)
        case "f8": return CGKeyCode(kVK_F8)
        case "f9": return CGKeyCode(kVK_F9)
        case "f10": return CGKeyCode(kVK_F10)
        case "f11": return CGKeyCode(kVK_F11)
        case "f12": return CGKeyCode(kVK_F12)
        case "a": return CGKeyCode(kVK_ANSI_A)
        case "b": return CGKeyCode(kVK_ANSI_B)
        case "c": return CGKeyCode(kVK_ANSI_C)
        case "d": return CGKeyCode(kVK_ANSI_D)
        case "e": return CGKeyCode(kVK_ANSI_E)
        case "f": return CGKeyCode(kVK_ANSI_F)
        case "g": return CGKeyCode(kVK_ANSI_G)
        case "h": return CGKeyCode(kVK_ANSI_H)
        case "i": return CGKeyCode(kVK_ANSI_I)
        case "j": return CGKeyCode(kVK_ANSI_J)
        case "k": return CGKeyCode(kVK_ANSI_K)
        case "l": return CGKeyCode(kVK_ANSI_L)
        case "m": return CGKeyCode(kVK_ANSI_M)
        case "n": return CGKeyCode(kVK_ANSI_N)
        case "o": return CGKeyCode(kVK_ANSI_O)
        case "p": return CGKeyCode(kVK_ANSI_P)
        case "q": return CGKeyCode(kVK_ANSI_Q)
        case "r": return CGKeyCode(kVK_ANSI_R)
        case "s": return CGKeyCode(kVK_ANSI_S)
        case "t": return CGKeyCode(kVK_ANSI_T)
        case "u": return CGKeyCode(kVK_ANSI_U)
        case "v": return CGKeyCode(kVK_ANSI_V)
        case "w": return CGKeyCode(kVK_ANSI_W)
        case "x": return CGKeyCode(kVK_ANSI_X)
        case "y": return CGKeyCode(kVK_ANSI_Y)
        case "z": return CGKeyCode(kVK_ANSI_Z)
        case "0": return CGKeyCode(kVK_ANSI_0)
        case "1": return CGKeyCode(kVK_ANSI_1)
        case "2": return CGKeyCode(kVK_ANSI_2)
        case "3": return CGKeyCode(kVK_ANSI_3)
        case "4": return CGKeyCode(kVK_ANSI_4)
        case "5": return CGKeyCode(kVK_ANSI_5)
        case "6": return CGKeyCode(kVK_ANSI_6)
        case "7": return CGKeyCode(kVK_ANSI_7)
        case "8": return CGKeyCode(kVK_ANSI_8)
        case "9": return CGKeyCode(kVK_ANSI_9)
        default: return nil
        }
    }
}
