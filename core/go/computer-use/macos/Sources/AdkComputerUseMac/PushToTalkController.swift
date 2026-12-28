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
import Carbon
import CoreGraphics
import Foundation

/// Modifier + key binding for global Hold-to-Talk / Push-to-Talk.
struct PushToTalkShortcut: Equatable, Sendable {
    let keyCode: UInt32
    let carbonModifiers: UInt32
    let displayLabel: String

    /// Default Hold-to-Talk shortcut: `⌃⇧Space` (conflicts neither with `⌥Space` nor `⌘D`).
    static let defaultShortcut = PushToTalkShortcut(
        keyCode: UInt32(kVK_Space),
        carbonModifiers: UInt32(controlKey | shiftKey),
        displayLabel: "⌃⇧Space"
    )

    init(keyCode: UInt32, carbonModifiers: UInt32, displayLabel: String? = nil) {
        self.keyCode = keyCode
        self.carbonModifiers = carbonModifiers
        self.displayLabel = displayLabel ?? Self.formatDisplayLabel(
            keyCode: keyCode,
            carbonModifiers: carbonModifiers
        )
    }

    init?(keyCode: CGKeyCode, flags: CGEventFlags) {
        let mods = Self.carbonModifiers(from: flags)
        guard mods != 0, keyCode <= 0x7F else { return nil }
        self.init(keyCode: UInt32(keyCode), carbonModifiers: mods)
    }

    var cgEventFlags: CGEventFlags {
        var flags: CGEventFlags = []
        if (carbonModifiers & UInt32(controlKey)) != 0 { flags.insert(.maskControl) }
        if (carbonModifiers & UInt32(optionKey)) != 0 { flags.insert(.maskAlternate) }
        if (carbonModifiers & UInt32(shiftKey)) != 0 { flags.insert(.maskShift) }
        if (carbonModifiers & UInt32(cmdKey)) != 0 { flags.insert(.maskCommand) }
        return flags
    }

    /// Parses shortcut strings such as `"ctrl+shift+space"`, `"option+shift+space"`,
    /// `"cmd+shift+v"`, or `"⌃⇧Space"`. Requires at least one modifier key.
    static func parse(_ raw: String) -> PushToTalkShortcut? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }

        // Support compact macOS glyph syntax like "⌃⇧Space".
        var working = trimmed
        var mods: UInt32 = 0
        if working.contains("⌃") {
            mods |= UInt32(controlKey)
            working = working.replacingOccurrences(of: "⌃", with: "")
        }
        if working.contains("⌥") {
            mods |= UInt32(optionKey)
            working = working.replacingOccurrences(of: "⌥", with: "")
        }
        if working.contains("⇧") {
            mods |= UInt32(shiftKey)
            working = working.replacingOccurrences(of: "⇧", with: "")
        }
        if working.contains("⌘") {
            mods |= UInt32(cmdKey)
            working = working.replacingOccurrences(of: "⌘", with: "")
        }

        let parts = working
            .split(separator: "+")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }

        guard let keyPart = parts.last else { return nil }
        for modToken in parts.dropLast() {
            switch modToken.lowercased() {
            case "ctrl", "control":
                mods |= UInt32(controlKey)
            case "opt", "option", "alt":
                mods |= UInt32(optionKey)
            case "shift":
                mods |= UInt32(shiftKey)
            case "cmd", "command", "meta", "super":
                mods |= UInt32(cmdKey)
            default:
                return nil
            }
        }

        guard mods != 0,
              let code = InputInjector.keyCode(for: keyPart),
              code <= 0x7F
        else {
            return nil
        }
        return PushToTalkShortcut(keyCode: UInt32(code), carbonModifiers: mods)
    }

    static func carbonModifiers(from flags: CGEventFlags) -> UInt32 {
        var mods: UInt32 = 0
        if flags.contains(.maskControl) { mods |= UInt32(controlKey) }
        if flags.contains(.maskAlternate) { mods |= UInt32(optionKey) }
        if flags.contains(.maskShift) { mods |= UInt32(shiftKey) }
        if flags.contains(.maskCommand) { mods |= UInt32(cmdKey) }
        return mods
    }

    private static func formatDisplayLabel(keyCode: UInt32, carbonModifiers: UInt32) -> String {
        var prefix = ""
        if (carbonModifiers & UInt32(controlKey)) != 0 { prefix += "⌃" }
        if (carbonModifiers & UInt32(optionKey)) != 0 { prefix += "⌥" }
        if (carbonModifiers & UInt32(shiftKey)) != 0 { prefix += "⇧" }
        if (carbonModifiers & UInt32(cmdKey)) != 0 { prefix += "⌘" }
        return prefix + keyDisplayName(for: keyCode)
    }

    private static func keyDisplayName(for keyCode: UInt32) -> String {
        switch Int(keyCode) {
        case kVK_Space: return "Space"
        case kVK_Return: return "Return"
        case kVK_Tab: return "Tab"
        case kVK_Escape: return "Esc"
        case kVK_ANSI_A: return "A"
        case kVK_ANSI_B: return "B"
        case kVK_ANSI_C: return "C"
        case kVK_ANSI_D: return "D"
        case kVK_ANSI_E: return "E"
        case kVK_ANSI_F: return "F"
        case kVK_ANSI_G: return "G"
        case kVK_ANSI_H: return "H"
        case kVK_ANSI_I: return "I"
        case kVK_ANSI_J: return "J"
        case kVK_ANSI_K: return "K"
        case kVK_ANSI_L: return "L"
        case kVK_ANSI_M: return "M"
        case kVK_ANSI_N: return "N"
        case kVK_ANSI_O: return "O"
        case kVK_ANSI_P: return "P"
        case kVK_ANSI_Q: return "Q"
        case kVK_ANSI_R: return "R"
        case kVK_ANSI_S: return "S"
        case kVK_ANSI_T: return "T"
        case kVK_ANSI_U: return "U"
        case kVK_ANSI_V: return "V"
        case kVK_ANSI_W: return "W"
        case kVK_ANSI_X: return "X"
        case kVK_ANSI_Y: return "Y"
        case kVK_ANSI_Z: return "Z"
        default: return "Key(\(keyCode))"
        }
    }
}

/// Optional Hold-to-Talk / Push-to-Talk controller backed by Carbon `RegisterEventHotKey`
/// (`kEventHotKeyPressed` + `kEventHotKeyReleased`).
///
/// - Opt-in via `ADK_COMPUTER_USE_PTT=1` (or runtime `setEnabled(true)`).
/// - Defaults to `⌃⇧Space` (override via `ADK_COMPUTER_USE_PTT_SHORTCUT` or `setShortcut(_:)`).
/// - Zero CPU when idle, zero key-repeat spam, and works even during Secure Event Input.
/// - Key-down invokes `onPressStart` (unmute / start listening); key-up invokes `onPressEnd`
///   (mute + immediate `AudioStreamEnd` for zero-pause voice end).
@MainActor
final class PushToTalkController {
    nonisolated static let hotKeySignature: OSType = 0x41444B50 // 'ADKP'
    nonisolated static let hotKeyID: UInt32 = 100
    nonisolated static let userDefaultsEnabledKey = "adk_computer_use.push_to_talk"

    /// Returns `true` when `ADK_COMPUTER_USE_PTT` is explicitly set in the process environment.
    nonisolated static var hasEnvironmentOverride: Bool {
        guard let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_PTT"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
        else {
            return false
        }
        return !raw.isEmpty
    }

    /// Returns `true` when `ADK_COMPUTER_USE_PTT` opts into Hold-to-Talk mode.
    nonisolated static var isEnabledByEnvironment: Bool {
        guard let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_PTT"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        else {
            return false
        }
        return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
    }

    /// Resolves `ADK_COMPUTER_USE_PTT` when explicitly set in the environment; otherwise
    /// uses persisted `UserDefaults.standard` preference (defaulting to `false`).
    nonisolated static var resolvedDefaultEnabled: Bool {
        if hasEnvironmentOverride {
            return isEnabledByEnvironment
        }
        if let stored = UserDefaults.standard.object(forKey: userDefaultsEnabledKey) as? Bool {
            return stored
        }
        return false
    }

    nonisolated static func persistEnabled(_ enabled: Bool) {
        UserDefaults.standard.set(enabled, forKey: userDefaultsEnabledKey)
    }

    /// Resolves `ADK_COMPUTER_USE_PTT_SHORTCUT` if provided, falling back to `⌃⇧Space`.
    nonisolated static func shortcutFromEnvironment() -> PushToTalkShortcut {
        if let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_PTT_SHORTCUT"],
           let parsed = PushToTalkShortcut.parse(raw)
        {
            return parsed
        }
        return .defaultShortcut
    }

    /// Invoked on `@MainActor` when the push-to-talk hotkey transitions from up -> down.
    var onPressStart: (@MainActor () -> Void)?
    /// Invoked on `@MainActor` when the push-to-talk hotkey transitions from down -> up.
    var onPressEnd: (@MainActor () -> Void)?

    private(set) var isEnabled: Bool
    private(set) var isPressed: Bool = false
    private(set) var shortcut: PushToTalkShortcut

    fileprivate final class WeakControllerBox: @unchecked Sendable {
        weak var controller: PushToTalkController?
        init(_ controller: PushToTalkController) {
            self.controller = controller
        }
    }

    private var isStarted: Bool = false
    private let resources = CarbonHotKeyResources()

    init(
        enabled: Bool = PushToTalkController.resolvedDefaultEnabled,
        shortcut: PushToTalkShortcut = PushToTalkController.shortcutFromEnvironment()
    ) {
        self.isEnabled = enabled
        self.shortcut = shortcut
    }

    func start() {
        guard !isStarted else { return }
        isStarted = true
        installPowerAndLockObservers()
        if isEnabled {
            installAndRegisterHotKey()
        }
    }

    func stop() {
        guard isStarted || isPressed || resources.hasAnyActiveResource else {
            return
        }
        isStarted = false
        removePowerAndLockObservers()
        releaseIfPressed()
        unregisterHotKey()
        removeEventHandler()
    }

    /// Force-releases a stuck Hold-to-Talk state (e.g. across sleep/wake/screen lock
    /// when macOS drops the Carbon `kEventHotKeyReleased` event).
    func forceRelease() {
        releaseIfPressed()
    }

    private func installPowerAndLockObservers() {
        guard !resources.hasWorkspaceObservers else { return }
        let wsCenter = NSWorkspace.shared.notificationCenter
        let names: [Notification.Name] = [
            NSWorkspace.willSleepNotification,
            NSWorkspace.didWakeNotification,
            NSWorkspace.screensDidSleepNotification,
            NSWorkspace.sessionDidResignActiveNotification,
        ]
        var tokens: [NSObjectProtocol] = []
        tokens.reserveCapacity(names.count)
        for name in names {
            let token = wsCenter.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.forceRelease()
                }
            }
            tokens.append(token)
        }
        let lockToken = DistributedNotificationCenter.default().addObserver(
            forName: Notification.Name("com.apple.screenIsLocked"),
            object: nil,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.forceRelease()
            }
        }
        resources.setObservers(workspace: tokens, screenLock: lockToken)
    }

    private func removePowerAndLockObservers() {
        resources.removeObservers()
    }

    func setEnabled(_ enabled: Bool) {
        guard isEnabled != enabled else { return }
        isEnabled = enabled
        guard isStarted else { return }
        if enabled {
            installAndRegisterHotKey()
        } else {
            releaseIfPressed()
            unregisterHotKey()
            removeEventHandler()
        }
    }

    // MARK: - Carbon Event Registration

    private func installAndRegisterHotKey() {
        installEventHandlerIfNeeded()
        registerHotKey()
    }

    private func installEventHandlerIfNeeded() {
        guard !resources.hasEventHandler else { return }
        var eventSpecs = [
            EventTypeSpec(
                eventClass: OSType(kEventClassKeyboard),
                eventKind: UInt32(kEventHotKeyPressed)
            ),
            EventTypeSpec(
                eventClass: OSType(kEventClassKeyboard),
                eventKind: UInt32(kEventHotKeyReleased)
            ),
        ]
        let retainedBox = Unmanaged.passRetained(WeakControllerBox(self))
        var handlerRef: EventHandlerRef?
        let status = InstallEventHandler(
            GetEventDispatcherTarget(),
            computerUsePushToTalkCarbonCallback,
            eventSpecs.count,
            &eventSpecs,
            retainedBox.toOpaque(),
            &handlerRef
        )
        if status == noErr, let handlerRef {
            resources.setEventHandler(handlerRef, box: retainedBox)
        } else {
            retainedBox.release()
        }
    }

    private func removeEventHandler() {
        resources.removeEventHandler()
    }

    private func registerHotKey() {
        guard !resources.hasHotKey else { return }
        let keyID = EventHotKeyID(
            signature: Self.hotKeySignature,
            id: Self.hotKeyID
        )
        var ref: EventHotKeyRef?
        let status = RegisterEventHotKey(
            shortcut.keyCode,
            shortcut.carbonModifiers,
            keyID,
            GetEventDispatcherTarget(),
            0,
            &ref
        )
        if status == noErr, let ref {
            resources.setHotKey(ref)
        }
    }

    private func unregisterHotKey() {
        resources.unregisterHotKey()
    }

    private func releaseIfPressed() {
        guard isPressed else { return }
        isPressed = false
        onPressEnd?()
    }

    fileprivate func handleHotKeyPressed() {
        guard isStarted, isEnabled, !isPressed else { return }
        isPressed = true
        onPressStart?()
    }

    fileprivate func handleHotKeyReleased() {
        guard isPressed else { return }
        isPressed = false
        onPressEnd?()
    }
}

private final class CarbonTeardownCarrier: @unchecked Sendable {
    private var hotKey: EventHotKeyRef?
    private var handler: EventHandlerRef?
    private var box: Unmanaged<PushToTalkController.WeakControllerBox>?

    init(
        hotKey: EventHotKeyRef?,
        handler: EventHandlerRef?,
        box: Unmanaged<PushToTalkController.WeakControllerBox>?
    ) {
        self.hotKey = hotKey
        self.handler = handler
        self.box = box
    }

    func run() {
        if let ref = hotKey {
            UnregisterEventHotKey(ref)
            hotKey = nil
        }
        if let handler {
            RemoveEventHandler(handler)
            self.handler = nil
        }
        if let box {
            box.release()
            self.box = nil
        }
    }
}

/// Lock-protected owner of Carbon hotkey handles and NotificationCenter tokens so
/// `deinit` runs without violating Swift 6 `@MainActor` isolation on `PushToTalkController`.
private final class CarbonHotKeyResources: @unchecked Sendable {
    private let lock = NSLock()
    private var carbonEventHandler: EventHandlerRef?
    private var carbonHandlerBox: Unmanaged<PushToTalkController.WeakControllerBox>?
    private var hotKeyRef: EventHotKeyRef?
    private var workspaceObservers: [NSObjectProtocol] = []
    private var screenLockObserver: NSObjectProtocol?

    var hasAnyActiveResource: Bool {
        lock.lock()
        defer { lock.unlock() }
        return carbonEventHandler != nil
            || hotKeyRef != nil
            || !workspaceObservers.isEmpty
            || screenLockObserver != nil
    }

    var hasWorkspaceObservers: Bool {
        lock.lock()
        defer { lock.unlock() }
        return !workspaceObservers.isEmpty
    }

    var hasEventHandler: Bool {
        lock.lock()
        defer { lock.unlock() }
        return carbonEventHandler != nil
    }

    var hasHotKey: Bool {
        lock.lock()
        defer { lock.unlock() }
        return hotKeyRef != nil
    }

    func setObservers(workspace: [NSObjectProtocol], screenLock: NSObjectProtocol?) {
        lock.lock()
        workspaceObservers = workspace
        screenLockObserver = screenLock
        lock.unlock()
    }

    func removeObservers() {
        lock.lock()
        let wsTokens = workspaceObservers
        workspaceObservers.removeAll()
        let lockToken = screenLockObserver
        screenLockObserver = nil
        lock.unlock()

        let wsCenter = NSWorkspace.shared.notificationCenter
        for token in wsTokens {
            wsCenter.removeObserver(token)
        }
        if let token = lockToken {
            DistributedNotificationCenter.default().removeObserver(token)
        }
    }

    func setEventHandler(_ handler: EventHandlerRef, box: Unmanaged<PushToTalkController.WeakControllerBox>) {
        lock.lock()
        carbonEventHandler = handler
        carbonHandlerBox = box
        lock.unlock()
    }

    func removeEventHandler() {
        lock.lock()
        let handler = carbonEventHandler
        carbonEventHandler = nil
        let box = carbonHandlerBox
        carbonHandlerBox = nil
        lock.unlock()

        Self.teardownCarbon(hotKey: nil, handler: handler, box: box)
    }

    func setHotKey(_ ref: EventHotKeyRef) {
        lock.lock()
        hotKeyRef = ref
        lock.unlock()
    }

    func unregisterHotKey() {
        lock.lock()
        let ref = hotKeyRef
        hotKeyRef = nil
        lock.unlock()

        Self.teardownCarbon(hotKey: ref, handler: nil, box: nil)
    }

    func teardownAll() {
        lock.lock()
        let wsTokens = workspaceObservers
        workspaceObservers.removeAll()
        let lockToken = screenLockObserver
        screenLockObserver = nil
        let ref = hotKeyRef
        hotKeyRef = nil
        let handler = carbonEventHandler
        carbonEventHandler = nil
        let box = carbonHandlerBox
        carbonHandlerBox = nil
        lock.unlock()

        let wsCenter = NSWorkspace.shared.notificationCenter
        for token in wsTokens {
            wsCenter.removeObserver(token)
        }
        if let token = lockToken {
            DistributedNotificationCenter.default().removeObserver(token)
        }
        Self.teardownCarbon(hotKey: ref, handler: handler, box: box)
    }

    private static func teardownCarbon(
        hotKey: EventHotKeyRef?,
        handler: EventHandlerRef?,
        box: Unmanaged<PushToTalkController.WeakControllerBox>?
    ) {
        guard hotKey != nil || handler != nil || box != nil else { return }
        let carrier = CarbonTeardownCarrier(hotKey: hotKey, handler: handler, box: box)
        if Thread.isMainThread {
            carrier.run()
        } else {
            DispatchQueue.main.async {
                carrier.run()
            }
        }
    }

    deinit {
        teardownAll()
    }
}

private func computerUsePushToTalkCarbonCallback(
    nextHandler: EventHandlerCallRef?,
    event: EventRef?,
    userInfo: UnsafeMutableRawPointer?
) -> OSStatus {
    guard let event, let userInfo else {
        return OSStatus(eventNotHandledErr)
    }
    var hotKeyID = EventHotKeyID()
    let status = GetEventParameter(
        event,
        EventParamName(kEventParamDirectObject),
        EventParamType(typeEventHotKeyID),
        nil,
        MemoryLayout<EventHotKeyID>.size,
        nil,
        &hotKeyID
    )
    guard status == noErr,
          hotKeyID.signature == PushToTalkController.hotKeySignature,
          hotKeyID.id == PushToTalkController.hotKeyID
    else {
        return OSStatus(eventNotHandledErr)
    }

    let kind = GetEventKind(event)
    let box = Unmanaged<PushToTalkController.WeakControllerBox>.fromOpaque(userInfo).takeUnretainedValue()
    if kind == UInt32(kEventHotKeyPressed) {
        Task { @MainActor [box] in
            box.controller?.handleHotKeyPressed()
        }
        return noErr
    } else if kind == UInt32(kEventHotKeyReleased) {
        Task { @MainActor [box] in
            box.controller?.handleHotKeyReleased()
        }
        return noErr
    }
    return OSStatus(eventNotHandledErr)
}
