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

enum SafetyState: String, Codable, Equatable, Sendable {
    case active
    case yielded
    case stopped
}

enum PointerTolerance: String, Codable, Equatable, Sendable {
    case sensitive
    case standard
    case controller

    var thresholdPx: CGFloat {
        switch self {
        case .sensitive: return 5.0
        case .standard: return 28.0
        case .controller: return 36.0
        }
    }

    static let controllerMaxDriftRatePxPerSec: CGFloat = 25.0
    static let controllerMaxTotalDriftPx: CGFloat = 64.0
}

struct SafetyStatus: Codable, Equatable, Sendable {
    let state: SafetyState
    let secureInputEnabled: Bool
    let screenLocked: Bool

    enum CodingKeys: String, CodingKey {
        case state
        case secureInputEnabled = "secure_input_enabled"
        case screenLocked = "screen_locked"
    }
}

/// Edge-triggered user physical-activity & gating state emitted over `os:user_idle`
/// (zero keystrokes, zero mouse coordinates).
struct UserActivitySnapshot: Equatable, Sendable {
    let userActive: Bool
    let idleMs: Int
    let composerFocused: Bool
    let secureInput: Bool
    let screenLocked: Bool
    let pointerOnly: Bool

    init(
        userActive: Bool,
        idleMs: Int,
        composerFocused: Bool,
        secureInput: Bool,
        screenLocked: Bool,
        pointerOnly: Bool = false
    ) {
        self.userActive = userActive
        self.idleMs = idleMs
        self.composerFocused = composerFocused
        self.secureInput = secureInput
        self.screenLocked = screenLocked
        self.pointerOnly = pointerOnly
    }

    func hasSameGateState(as other: UserActivitySnapshot) -> Bool {
        userActive == other.userActive
            && composerFocused == other.composerFocused
            && secureInput == other.secureInput
            && screenLocked == other.screenLocked
            && pointerOnly == other.pointerOnly
    }
}

/// Listen-only CGEventTap + Carbon RegisterEventHotKey + Secure Input / Screen Lock guard.
final class SafetyMonitor: @unchecked Sendable {
    static let escapeDoublePressWindow: TimeInterval = 1.0
    static let physicalMoveJitterThresholdPx: CGFloat = 4.0
    static let userIdleResumeSeconds: TimeInterval = 1.5
    static let nonPointerToPointerCooldownSeconds: TimeInterval = 0.5
    static let turnStartMouseGraceSeconds: TimeInterval = 0.60
    static let recentOSInputWindowSeconds: TimeInterval = 2.0
    private static let mouseMoveDispatchIntervalSeconds: TimeInterval = 0.016

    fileprivate static let hotKeySignature: OSType = 0x41444B43 // 'ADKC'
    private static let globalToggleHotKeyID: UInt32 = 1
    private static let sessionCmdDHotKeyID: UInt32 = 2
    private static let escapeEmergencyHotKeyID: UInt32 = 3

    // Callbacks (always invoked on MainActor).
    var onEmergencyStop: (@MainActor () -> Void)?
    var onSafetyStatusChanged: (@MainActor (SafetyStatus) -> Void)?
    var onUserActivityChanged: (@MainActor (UserActivitySnapshot) -> Void)?
    var onResumeFromYield: (@MainActor () -> Void)?
    var onPhysicalMouseMoved: (@MainActor (CGPoint) -> Void)?
    var onPhysicalMouseDown: (@MainActor (CGPoint, TimeInterval) -> Void)?
    var onPhysicalMouseUp: (@MainActor (CGPoint, TimeInterval) -> Void)?
    var onGlobalShortcutPressed: (@MainActor () -> Void)?
    var onGlobalShortcutRegistrationChanged: (@MainActor (Bool, String) -> Void)?
    var onSessionShortcutPressed: (@MainActor () -> Void)?

    // Queries set by AppDelegate (invoked on MainActor).
    var isPointInsideComputerUseWindow: (@MainActor (CGPoint) -> Bool)?

    private let stateLock = NSLock()
    private var _state: SafetyState = .active
    private var _sessionActive: Bool = false
    private var _isAgentActing: Bool = false
    private var _isTurnPausedForYield: Bool = false
    private var _pendingClearAfterActing: Bool = false
    private var _isExecutingOSInput: Bool = false
    private var _lastOSInputEndTime: TimeInterval = 0
    private var _lastYieldReason: String = "physical_input"
    private var _pointerTolerance: PointerTolerance = .standard
    private var _isComposerFocused: Bool = false
    private var _isSafetyGateActive: Bool = false
    private var _secureInputEnabled: Bool = false
    private var _screenLocked: Bool = false
    private var _lastEscTime: TimeInterval = 0
    private var _lastPhysicalMousePoint: CGPoint?
    private var _initialDriftAnchorPoint: CGPoint?
    private var _lastSeenPointerPoint: CGPoint?
    private var _lastActivityMousePoint: CGPoint?
    private var _lastPhysicalMouseTimestamp: TimeInterval = 0
    private var _actingMouseMoveGraceUntil: TimeInterval = 0
    private var _lastUserActivityTime: TimeInterval = 0
    private var _lastNonPointerActivityTime: TimeInterval = 0
    private var _lastYieldActivityTime: TimeInterval = 0
    private var _isUserPhysicallyActive: Bool = false
    private var _isUserPointerOnlyActivity: Bool = false
    private var _lastEmittedActivity: UserActivitySnapshot?
    private var _lastMouseMoveDispatchTime: TimeInterval = 0
    private var _pendingMouseMoveLocation: CGPoint?
    private var _pendingMouseMoveTimestamp: TimeInterval = 0
    private var _pendingMouseMoveExceeded: Bool = false
    private var _pendingMouseMoveBypassGraceAndArm: Bool = false
    private var _mouseMoveDispatchScheduled: Bool = false
    private var _pttKeyCode: CGKeyCode?
    private var _pttModifiers: CGEventFlags = []
    private var _globalShortcutKeyCode: UInt32 = UInt32(kVK_Space)
    private var _globalShortcutCarbonMods: UInt32 = UInt32(optionKey)
    private var _globalShortcutCGFlags: CGEventFlags = .maskAlternate
    private var tapGeneration: UInt64 = 0

    // Event tap resources (owned by background run loop thread).
    private var eventTap: CFMachPort?
    private var tapRunLoopSource: CFRunLoopSource?
    private var tapRunLoop: CFRunLoop?
    private var tapThread: Thread?

    // Main-thread timers & Carbon hotkeys.
    fileprivate final class WeakMonitorBox: @unchecked Sendable {
        weak var monitor: SafetyMonitor?
        init(_ monitor: SafetyMonitor) {
            self.monitor = monitor
        }
    }
    private var pollTimer: Timer?
    private var idleResumeTimer: Timer?
    private var userIdleGateTimer: Timer?
    private var escapeHotKeyWindowTimer: Timer?
    private var carbonEventHandler: EventHandlerRef?
    private var carbonHandlerBox: Unmanaged<WeakMonitorBox>?
    private var globalHotKeyRef: EventHotKeyRef?
    private var sessionCmdDHotKeyRef: EventHotKeyRef?
    private var escapeEmergencyHotKeyRef: EventHotKeyRef?

    deinit {
        stopEventTapThread()
        if let ref = escapeEmergencyHotKeyRef {
            UnregisterEventHotKey(ref)
            escapeEmergencyHotKeyRef = nil
        }
        if let ref = sessionCmdDHotKeyRef {
            UnregisterEventHotKey(ref)
            sessionCmdDHotKeyRef = nil
        }
        if let ref = globalHotKeyRef {
            UnregisterEventHotKey(ref)
            globalHotKeyRef = nil
        }
        if let handler = carbonEventHandler {
            RemoveEventHandler(handler)
            carbonEventHandler = nil
        }
        if let box = carbonHandlerBox {
            box.release()
            carbonHandlerBox = nil
        }
    }

    var pointerTolerance: PointerTolerance {
        get {
            stateLock.lock()
            defer { stateLock.unlock() }
            return _pointerTolerance
        }
        set {
            stateLock.lock()
            _pointerTolerance = newValue
            _lastSeenPointerPoint = nil
            _lastPhysicalMousePoint = nil
            _initialDriftAnchorPoint = nil
            _lastPhysicalMouseTimestamp = 0
            stateLock.unlock()
        }
    }

    var currentStatus: SafetyStatus {
        stateLock.lock()
        defer { stateLock.unlock() }
        return SafetyStatus(
            state: _state,
            secureInputEnabled: _secureInputEnabled,
            screenLocked: _screenLocked
        )
    }

    var lastYieldReason: String {
        stateLock.lock()
        defer { stateLock.unlock() }
        return _lastYieldReason
    }

    var isSecureInputEnabled: Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        return _secureInputEnabled
    }

    var isScreenLocked: Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        return _screenLocked
    }

    /// Returns a human-readable abort reason if synthetic actions must stop immediately, or nil if clear.
    var abortReason: String? {
        stateLock.lock()
        defer { stateLock.unlock() }
        if _screenLocked { return "screen is locked" }
        switch _state {
        case .stopped: return "emergency stop active"
        case .yielded: return "yielded to user input"
        case .active: return nil
        }
    }

    func currentUserActivitySnapshot() -> UserActivitySnapshot {
        let now = ProcessInfo.processInfo.systemUptime
        stateLock.lock()
        defer { stateLock.unlock() }
        let idleMs: Int
        if _isUserPhysicallyActive {
            idleMs = 0
        } else if _lastUserActivityTime > 0 {
            idleMs = max(0, Int(((now - _lastUserActivityTime) * 1000.0).rounded()))
        } else {
            let cgIdle = CGEventSource.secondsSinceLastEventType(.combinedSessionState, eventType: .null)
            idleMs = cgIdle.isFinite ? max(0, Int((cgIdle * 1000.0).rounded())) : 0
        }
        return UserActivitySnapshot(
            userActive: _isUserPhysicallyActive,
            idleMs: idleMs,
            composerFocused: _isComposerFocused,
            secureInput: _secureInputEnabled,
            screenLocked: _screenLocked,
            pointerOnly: _isUserPhysicallyActive && _isUserPointerOnlyActivity && !_isComposerFocused
        )
    }

    private func resetMouseAnchorsAndApplyGraceLocked(now: TimeInterval) {
        _lastPhysicalMousePoint = nil
        _initialDriftAnchorPoint = nil
        _lastSeenPointerPoint = nil
        _lastPhysicalMouseTimestamp = 0
        _pendingMouseMoveLocation = nil
        _pendingMouseMoveExceeded = false
        _pendingMouseMoveBypassGraceAndArm = false
        _actingMouseMoveGraceUntil = max(
            _actingMouseMoveGraceUntil,
            now + Self.turnStartMouseGraceSeconds
        )
    }

    /// Resets physical mouse anchors and opens a short turn-start mouse-move grace window
    /// so cursor drift off the composer after submitting a command cannot self-cancel the turn.
    func noteUserCommandSubmitted() {
        let now = ProcessInfo.processInfo.systemUptime
        stateLock.lock()
        resetMouseAnchorsAndApplyGraceLocked(now: now)
        stateLock.unlock()
    }

    func setComposerFocused(_ focused: Bool) {
        let changed: UserActivitySnapshot? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            guard _isComposerFocused != focused else { return nil }
            let wasFocused = _isComposerFocused
            _isComposerFocused = focused
            let now = ProcessInfo.processInfo.systemUptime
            if wasFocused && !focused {
                resetMouseAnchorsAndApplyGraceLocked(now: now)
            }
            return buildActivitySnapshotLocked(now: now)
        }()
        if let snap = changed {
            Task { @MainActor [weak self] in
                self?.emitUserActivityIfChanged(snap)
                self?.syncSecureInputEscapeHotKey()
            }
        }
    }

    func setSafetyGateActive(_ active: Bool) {
        stateLock.lock()
        _isSafetyGateActive = active
        stateLock.unlock()
    }

    /// Registers the active Push-to-Talk shortcut (or `nil` when disabled) so holding
    /// the PTT hotkey and its autorepeat events never trigger `triggerUserYield`.
    func setPushToTalkShortcut(keyCode: UInt16?, modifiers: CGEventFlags) {
        let maskedMods = modifiers.intersection([.maskCommand, .maskControl, .maskAlternate, .maskShift])
        stateLock.lock()
        _pttKeyCode = keyCode.map { CGKeyCode($0) }
        _pttModifiers = (keyCode != nil) ? maskedMods : []
        stateLock.unlock()
    }

    private var isSafetyGateActiveLocked: Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        return _isSafetyGateActive
    }

    func resetToActive() {
        let changed: SafetyStatus? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            _pendingClearAfterActing = false
            guard _state != .active else { return nil }
            _state = .active
            _lastEscTime = 0
            _lastYieldActivityTime = 0
            _lastSeenPointerPoint = nil
            _lastPhysicalMousePoint = nil
            _initialDriftAnchorPoint = nil
            _lastPhysicalMouseTimestamp = 0
            _pendingMouseMoveLocation = nil
            _pendingMouseMoveExceeded = false
            _pendingMouseMoveBypassGraceAndArm = false
            return SafetyStatus(
                state: _state,
                secureInputEnabled: _secureInputEnabled,
                screenLocked: _screenLocked
            )
        }()
        if let status = changed {
            Task { @MainActor [weak self] in
                self?.idleResumeTimer?.invalidate()
                self?.idleResumeTimer = nil
                self?.onSafetyStatusChanged?(status)
                self?.syncSecureInputEscapeHotKey()
            }
        }
    }

    func start() {
        startEventTapThread()
        Task { @MainActor [weak self] in
            self?.installCarbonHotKeys()
            self?.startPollingSystemSecurity()
        }
    }

    func ensureEventTapRunning() {
        stateLock.lock()
        let needsStart = (eventTap == nil && tapThread == nil)
        stateLock.unlock()
        if needsStart {
            startEventTapThread()
        }
    }

    func stop() {
        stopEventTapThread()
        if Thread.isMainThread {
            MainActor.assumeIsolated {
                self.stopPollingSystemSecurity()
                self.uninstallCarbonHotKeys()
                self.idleResumeTimer?.invalidate()
                self.idleResumeTimer = nil
                self.userIdleGateTimer?.invalidate()
                self.userIdleGateTimer = nil
                self.escapeHotKeyWindowTimer?.invalidate()
                self.escapeHotKeyWindowTimer = nil
            }
        } else {
            Task { @MainActor [weak self] in
                self?.stopPollingSystemSecurity()
                self?.uninstallCarbonHotKeys()
                self?.idleResumeTimer?.invalidate()
                self?.idleResumeTimer = nil
                self?.userIdleGateTimer?.invalidate()
                self?.userIdleGateTimer = nil
                self?.escapeHotKeyWindowTimer?.invalidate()
                self?.escapeHotKeyWindowTimer = nil
            }
        }
    }

    /// Parses a global toggle shortcut string from Settings (e.g. `"Option+Space"`,
    /// `"Alt+Space"`, `"Cmd+Shift+K"`, `"⌥Space"`), defaulting to `Option+Space`
    /// on macOS when nil, empty, unparseable, or the server's cross-platform default
    /// `"Ctrl+Space"` (matching `ComputerUseHud.svelte`).
    static func parseGlobalShortcut(
        _ raw: String?
    ) -> (keyCode: UInt32, carbonModifiers: UInt32, cgFlags: CGEventFlags) {
        let fallback = (
            keyCode: UInt32(kVK_Space),
            carbonModifiers: UInt32(optionKey),
            cgFlags: CGEventFlags.maskAlternate
        )
        guard let raw else { return fallback }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let compact = trimmed
            .split(separator: "+")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
            .joined(separator: "+")
        if compact.isEmpty || compact == "ctrl+space" {
            return fallback
        }
        let normalized = trimmed
            .replacingOccurrences(of: "CommandOrControl", with: "Cmd", options: .caseInsensitive)
            .replacingOccurrences(of: "CmdOrCtrl", with: "Cmd", options: .caseInsensitive)
        guard !normalized.isEmpty,
              let parsed = PushToTalkShortcut.parse(normalized)
        else {
            return fallback
        }
        return (parsed.keyCode, parsed.carbonModifiers, parsed.cgEventFlags)
    }

    /// Updates the registered global toggle shortcut dynamically from Settings.
    @MainActor
    func updateGlobalShortcut(from raw: String?) {
        let spec = Self.parseGlobalShortcut(raw)
        let changed: Bool = {
            stateLock.lock()
            defer { stateLock.unlock() }
            if _globalShortcutKeyCode == spec.keyCode && _globalShortcutCarbonMods == spec.carbonModifiers {
                return false
            }
            _globalShortcutKeyCode = spec.keyCode
            _globalShortcutCarbonMods = spec.carbonModifiers
            _globalShortcutCGFlags = spec.cgFlags
            return true
        }()
        guard changed, carbonEventHandler != nil else { return }
        registerGlobalToggleHotKey()
    }

    /// Tracks whether the agent is actively executing or in acting mode so physical
    /// mouse/keyboard input only initiates auto-yield while the agent is actually acting.
    /// Once yielded and no longer acting, the 1.5s idle-resume timer counts from the last
    /// non-pointer input so passive mouse movement on a new page does not hold the pause.
    @MainActor
    func setAgentActing(_ acting: Bool) {
        let now = ProcessInfo.processInfo.systemUptime
        let clearedStatus: SafetyStatus? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            let wasActing = _isAgentActing
            let startedActing = !wasActing && acting
            _isAgentActing = acting
            if startedActing {
                if !_isExecutingOSInput {
                    _lastOSInputEndTime = 0
                }
                resetMouseAnchorsAndApplyGraceLocked(now: now)
                return nil
            }
            if !acting && wasActing && _pendingClearAfterActing && !_sessionActive && !_isTurnPausedForYield && (_state == .stopped || _state == .yielded) {
                let wasStopped = (_state == .stopped)
                _pendingClearAfterActing = false
                _isExecutingOSInput = false
                _lastOSInputEndTime = 0
                _state = .active
                if wasStopped {
                    _lastEscTime = 0
                }
                return SafetyStatus(
                    state: _state,
                    secureInputEnabled: _secureInputEnabled,
                    screenLocked: _screenLocked
                )
            }
            if !acting && !_isTurnPausedForYield {
                _pendingClearAfterActing = false
            }
            return nil
        }()
        if let status = clearedStatus {
            idleResumeTimer?.invalidate()
            idleResumeTimer = nil
            onSafetyStatusChanged?(status)
        }
        if acting {
            applySystemSecurityState(secureInputEnabled: IsSecureEventInputEnabled(), now: now)
        } else {
            syncSecureInputEscapeHotKey(now: now)
        }
    }

    /// Tracks whether the server is currently holding an active turn in soft-yield
    /// pause (`soft_yield_active == true`). While paused and yielded, physical mouse
    /// movement continues extending the idle-resume timer so macOS never auto-resumes
    /// while the user is still actively moving the mouse.
    @MainActor
    func setTurnPausedForYield(_ paused: Bool) {
        let now = ProcessInfo.processInfo.systemUptime
        let (changed, clearedStatus): (Bool, SafetyStatus?) = {
            stateLock.lock()
            defer { stateLock.unlock() }
            let wasPaused = _isTurnPausedForYield
            _isTurnPausedForYield = paused
            let didChange = (wasPaused != paused)
            if !paused && wasPaused && _pendingClearAfterActing && !_sessionActive && !_isAgentActing && (_state == .stopped || _state == .yielded) {
                let wasStopped = (_state == .stopped)
                _pendingClearAfterActing = false
                _isExecutingOSInput = false
                _lastOSInputEndTime = 0
                _state = .active
                if wasStopped {
                    _lastEscTime = 0
                }
                return (
                    didChange,
                    SafetyStatus(
                        state: _state,
                        secureInputEnabled: _secureInputEnabled,
                        screenLocked: _screenLocked
                    )
                )
            }
            if !paused && !_isAgentActing {
                _pendingClearAfterActing = false
            }
            return (didChange, nil)
        }()
        if let status = clearedStatus {
            idleResumeTimer?.invalidate()
            idleResumeTimer = nil
            onSafetyStatusChanged?(status)
        }
        if changed || clearedStatus != nil {
            syncSecureInputEscapeHotKey(now: now)
        }
    }

    /// Tracks whether the host is currently injecting OS input so passive cursor drift
    /// while the LLM is merely thinking does not cancel the turn.
    @MainActor
    func setAgentExecutingOSInput(_ executing: Bool) {
        let now = ProcessInfo.processInfo.systemUptime
        stateLock.lock()
        if executing {
            if !isMouseMoveYieldArmedLocked(now: now) {
                _lastPhysicalMousePoint = nil
                _initialDriftAnchorPoint = nil
                _lastSeenPointerPoint = nil
                _lastPhysicalMouseTimestamp = 0
                _pendingMouseMoveLocation = nil
                _pendingMouseMoveExceeded = false
                _pendingMouseMoveBypassGraceAndArm = false
            }
            _isExecutingOSInput = true
        } else {
            if _isExecutingOSInput {
                _lastOSInputEndTime = now
            }
            _isExecutingOSInput = false
        }
        stateLock.unlock()
    }

    private func isMouseMoveYieldArmedLocked(now: TimeInterval) -> Bool {
        _isExecutingOSInput
            || (_lastOSInputEndTime > 0 && (now - _lastOSInputEndTime) <= Self.recentOSInputWindowSeconds)
    }

    /// Dynamically registers Cmd+D ONLY while an ADK Computer Use session is active,
    /// and gates physical-input auto-yield so moving your mouse while idle
    /// never shows "Paused for your cursor".
    @MainActor
    func setSessionActive(_ active: Bool) {
        let updatedState: SafetyStatus? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            _sessionActive = active
            if active {
                _pendingClearAfterActing = false
            } else if _isAgentActing || _isTurnPausedForYield {
                if _state == .yielded || _state == .stopped {
                    _pendingClearAfterActing = true
                }
            } else {
                _pendingClearAfterActing = false
                _isExecutingOSInput = false
                _lastOSInputEndTime = 0
                if _state == .yielded || _state == .stopped {
                    let wasStopped = (_state == .stopped)
                    _state = .active
                    if wasStopped {
                        _lastEscTime = 0
                    }
                    return SafetyStatus(
                        state: _state,
                        secureInputEnabled: _secureInputEnabled,
                        screenLocked: _screenLocked
                    )
                }
            }
            return nil
        }()
        if let status = updatedState {
            idleResumeTimer?.invalidate()
            idleResumeTimer = nil
            onSafetyStatusChanged?(status)
        }
        if active {
            guard sessionCmdDHotKeyRef == nil else { return }
            let hotKeyID = EventHotKeyID(
                signature: Self.hotKeySignature,
                id: Self.sessionCmdDHotKeyID
            )
            var ref: EventHotKeyRef?
            let status = RegisterEventHotKey(
                UInt32(kVK_ANSI_D),
                UInt32(cmdKey),
                hotKeyID,
                GetApplicationEventTarget(),
                0,
                &ref
            )
            if status == noErr {
                sessionCmdDHotKeyRef = ref
            }
        } else {
            if let ref = sessionCmdDHotKeyRef {
                UnregisterEventHotKey(ref)
                sessionCmdDHotKeyRef = nil
            }
        }
        syncSecureInputEscapeHotKey()
    }

    // MARK: - Listen-Only CGEventTap on Dedicated Background CFRunLoop

    private func startEventTapThread() {
        stateLock.lock()
        guard eventTap == nil && tapThread == nil else {
            stateLock.unlock()
            return
        }
        tapGeneration &+= 1
        let myGen = tapGeneration

        let thread: Thread = Thread { [weak self] in
            let retainedTapBox: Unmanaged<WeakMonitorBox>
            let tap: CFMachPort
            let source: CFRunLoopSource?
            let runLoop = CFRunLoopGetCurrent()
            do {
                guard let self else { return }
                var mask: CGEventMask = 0
                for evType: CGEventType in [
                    .mouseMoved, .leftMouseDown, .leftMouseUp, .leftMouseDragged,
                    .rightMouseDown, .rightMouseUp, .rightMouseDragged,
                    .otherMouseDown, .otherMouseUp, .otherMouseDragged,
                    .keyDown, .scrollWheel
                ] {
                    mask |= (CGEventMask(1) << evType.rawValue)
                }

                let box = Unmanaged.passRetained(WeakMonitorBox(self))
                guard let createdTap = CGEvent.tapCreate(
                    tap: .cgSessionEventTap,
                    place: .headInsertEventTap,
                    options: .listenOnly,
                    eventsOfInterest: mask,
                    callback: computerUseSafetyEventTapCallback,
                    userInfo: box.toOpaque()
                ) else {
                    box.release()
                    self.stateLock.lock()
                    if self.tapGeneration == myGen {
                        self.tapThread = nil
                    }
                    self.stateLock.unlock()
                    return
                }

                let createdSource = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, createdTap, 0)

                self.stateLock.lock()
                guard self.tapGeneration == myGen else {
                    self.stateLock.unlock()
                    CGEvent.tapEnable(tap: createdTap, enable: false)
                    CFMachPortInvalidate(createdTap)
                    box.release()
                    return
                }
                self.eventTap = createdTap
                self.tapRunLoopSource = createdSource
                self.tapRunLoop = runLoop
                self.stateLock.unlock()

                retainedTapBox = box
                tap = createdTap
                source = createdSource
            }

            CFRunLoopAddSource(runLoop, source, .commonModes)
            CGEvent.tapEnable(tap: tap, enable: true)
            CFRunLoopRun()

            CGEvent.tapEnable(tap: tap, enable: false)
            if let src = source {
                CFRunLoopRemoveSource(runLoop, src, .commonModes)
            }
            CFMachPortInvalidate(tap)
            retainedTapBox.release()

            if let self {
                self.stateLock.lock()
                if self.tapGeneration == myGen {
                    self.eventTap = nil
                    self.tapRunLoopSource = nil
                    self.tapRunLoop = nil
                    self.tapThread = nil
                }
                self.stateLock.unlock()
            }
        }
        thread.name = "com.google.adk.computer-use.mac.safety-tap"
        thread.qualityOfService = .userInteractive
        tapThread = thread
        stateLock.unlock()
        thread.start()
    }

    private func stopEventTapThread() {
        stateLock.lock()
        tapGeneration &+= 1
        let runLoop = tapRunLoop
        let tap = eventTap
        tapRunLoop = nil
        eventTap = nil
        tapRunLoopSource = nil
        tapThread = nil
        _pendingMouseMoveLocation = nil
        _pendingMouseMoveExceeded = false
        _pendingMouseMoveBypassGraceAndArm = false
        _mouseMoveDispatchScheduled = false
        stateLock.unlock()

        if let tap {
            CGEvent.tapEnable(tap: tap, enable: false)
        }
        if let runLoop {
            CFRunLoopStop(runLoop)
        }
    }

    fileprivate func reenableTap() {
        stateLock.lock()
        let tap = eventTap
        stateLock.unlock()
        if let tap {
            CGEvent.tapEnable(tap: tap, enable: true)
        }
    }

    static func isPointerEventType(_ type: CGEventType) -> Bool {
        switch type {
        case .mouseMoved,
             .leftMouseDragged,
             .rightMouseDragged,
             .otherMouseDragged,
             .leftMouseDown,
             .leftMouseUp,
             .rightMouseDown,
             .rightMouseUp,
             .otherMouseDown,
             .otherMouseUp,
             .scrollWheel:
            return true
        default:
            return false
        }
    }

    /// Returns `true` only when a `CGEvent` originated from physical HID hardware rather
    /// than a local user-space process (`CGEventPost` / `CGEventPostToPid`).
    /// Hardware HID events carry `eventSourceUnixProcessID == 0` and never `.privateState` (`-1`).
    static func isHardwareHIDEventSource(
        sourceUnixProcessID: Int64,
        sourceStateID: Int64
    ) -> Bool {
        sourceUnixProcessID == 0
            && sourceStateID != Int64(CGEventSourceStateID.privateState.rawValue)
    }

    func handlePhysicalEvent(
        type: CGEventType,
        location: CGPoint,
        keyCode: CGKeyCode,
        flags: CGEventFlags,
        isAutorepeat: Bool,
        timestamp: TimeInterval,
        isHardwareHID: Bool = true
    ) {
        switch type {
        case .mouseMoved, .leftMouseDragged, .rightMouseDragged, .otherMouseDragged:
            // Physical drags carry a held button, so exempt them from the turn-start
            // grace window and thinking-only arming check while keeping pointer
            // tolerance to absorb minor jitter during an agent-held drag.
            let isDrag = (type != .mouseMoved)
            let movedBeyondTolerance = evaluatePhysicalMouseMove(
                location: location,
                timestamp: timestamp,
                ignoreGrace: isDrag
            )

            var drainDelay: TimeInterval?
            var movedBeyondJitter = false
            stateLock.lock()
            movedBeyondJitter = notePhysicalMouseJitterLocked(location: location)
            let keepYieldAlive = (_state == .yielded) && (_isAgentActing || _isTurnPausedForYield)
            let effectiveExceeded = movedBeyondTolerance
                && (isDrag || keepYieldAlive || ((timestamp >= _actingMouseMoveGraceUntil) && isMouseMoveYieldArmedLocked(now: timestamp)))
            _pendingMouseMoveLocation = location
            _pendingMouseMoveTimestamp = timestamp
            if effectiveExceeded {
                _pendingMouseMoveExceeded = true
                if isDrag || keepYieldAlive {
                    _pendingMouseMoveBypassGraceAndArm = true
                }
            }
            let needsImmediateYield = effectiveExceeded
                && (_sessionActive || _isAgentActing)
                && _isAgentActing
                && _state == .active
            if !_mouseMoveDispatchScheduled {
                let elapsed = timestamp - _lastMouseMoveDispatchTime
                let wait = (needsImmediateYield || elapsed >= Self.mouseMoveDispatchIntervalSeconds)
                    ? 0.0
                    : Self.mouseMoveDispatchIntervalSeconds - elapsed
                _mouseMoveDispatchScheduled = true
                _lastMouseMoveDispatchTime = timestamp + wait
                drainDelay = wait
            }
            stateLock.unlock()

            if movedBeyondTolerance || movedBeyondJitter {
                notePhysicalActivity(timestamp: timestamp, pointerOnly: !isDrag)
            }

            if let drainDelay {
                if drainDelay <= 0 {
                    Task { @MainActor [weak self] in
                        self?.drainPendingMouseMove()
                    }
                } else {
                    DispatchQueue.main.asyncAfter(deadline: .now() + drainDelay) { [weak self] in
                        MainActor.assumeIsolated {
                            self?.drainPendingMouseMove()
                        }
                    }
                }
            }

        case .leftMouseDown:
            notePhysicalActivity(timestamp: timestamp)
            Task { @MainActor [weak self] in
                guard let self else { return }
                // Only real hardware HID clicks may authorize safety confirmations
                // (`confirm_required` / `review_skip`); reject synthetic clicks posted
                // by other local processes (e.g. `cliclick`, `osascript`).
                if isHardwareHID {
                    self.onPhysicalMouseDown?(location, timestamp)
                }
                if !self.isSafetyGateActiveLocked,
                   self.isPointInsideComputerUseWindow?(location) != true
                {
                    self.triggerUserYield(timestamp: timestamp, reason: "mouse_click")
                }
            }

        case .leftMouseUp:
            notePhysicalActivity(timestamp: timestamp)
            if isHardwareHID {
                Task { @MainActor [weak self] in
                    self?.onPhysicalMouseUp?(location, timestamp)
                }
            }

        case .rightMouseUp, .otherMouseUp:
            notePhysicalActivity(timestamp: timestamp)

        case .rightMouseDown, .otherMouseDown:
            notePhysicalActivity(timestamp: timestamp)
            Task { @MainActor [weak self] in
                guard let self else { return }
                if !self.isSafetyGateActiveLocked,
                   self.isPointInsideComputerUseWindow?(location) != true
                {
                    self.triggerUserYield(timestamp: timestamp, reason: "mouse_click")
                }
            }

        case .scrollWheel:
            notePhysicalActivity(timestamp: timestamp)
            Task { @MainActor [weak self] in
                guard let self else { return }
                if !self.isSafetyGateActiveLocked,
                   self.isPointInsideComputerUseWindow?(location) != true
                {
                    self.triggerUserYield(timestamp: timestamp, reason: "scroll")
                }
            }

        case .keyDown:
            notePhysicalActivity(timestamp: timestamp)
            // Check unmodified, non-autorepeat Esc x 2 within 1.0s when a session is active and HUD composer is NOT focused.
            let mods = flags.intersection([.maskCommand, .maskControl, .maskAlternate, .maskShift])
            let hasModifiers = !mods.isEmpty
            if keyCode == CGKeyCode(kVK_Escape), !isAutorepeat, !hasModifiers {
                if handleEscapePress(timestamp: timestamp) {
                    return
                }
            }

            let isSessionShortcut = (keyCode == CGKeyCode(kVK_ANSI_D) && mods == .maskCommand)

            stateLock.lock()
            let composerFocused = _isComposerFocused
            let isGlobalShortcut = (UInt32(keyCode) == _globalShortcutKeyCode && mods == _globalShortcutCGFlags)
            let isPushToTalkShortcut = (_pttKeyCode != nil && keyCode == _pttKeyCode && mods == _pttModifiers)
            stateLock.unlock()

            if !composerFocused && !isGlobalShortcut && !isSessionShortcut && !isPushToTalkShortcut {
                Task { @MainActor [weak self] in
                    self?.triggerUserYield(timestamp: timestamp, reason: "key_down")
                }
            }

        default:
            break
        }
    }

    /// Evaluates an unmodified Esc press against the 1.0 s double-press emergency-stop
    /// window (shared by `CGEventTap` `.keyDown` and the Secure Event Input Carbon fallback).
    /// Returns `true` if emergency stop triggered.
    @discardableResult
    private func handleEscapePress(timestamp: TimeInterval) -> Bool {
        var shouldTriggerStop = false
        stateLock.lock()
        let withinDoublePressWindow = _lastEscTime > 0
            && (timestamp - _lastEscTime) >= 0
            && (timestamp - _lastEscTime) <= Self.escapeDoublePressWindow
        if (_sessionActive || _isAgentActing || _isTurnPausedForYield || withinDoublePressWindow) && !_isComposerFocused {
            if withinDoublePressWindow {
                _lastEscTime = 0
                _pendingClearAfterActing = false
                _state = .stopped
                shouldTriggerStop = true
            } else {
                _lastEscTime = timestamp
            }
        }
        let updatedStatus = SafetyStatus(
            state: _state,
            secureInputEnabled: _secureInputEnabled,
            screenLocked: _screenLocked
        )
        stateLock.unlock()

        if shouldTriggerStop {
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.idleResumeTimer?.invalidate()
                self.idleResumeTimer = nil
                self.syncSecureInputEscapeHotKey(now: timestamp)
                self.onSafetyStatusChanged?(updatedStatus)
                self.onEmergencyStop?()
            }
            return true
        }
        return false
    }

    /// Moves the tolerance anchors along with a pointer move made by the agent, so
    /// only the distance the user moved the mouse counts towards a takeover.
    func noteAgentPointerMove(to location: CGPoint) {
        stateLock.lock()
        defer { stateLock.unlock() }
        if let last = _lastSeenPointerPoint {
            let dx = location.x - last.x
            let dy = location.y - last.y
            if let anchor = _lastPhysicalMousePoint {
                _lastPhysicalMousePoint = CGPoint(x: anchor.x + dx, y: anchor.y + dy)
            } else {
                _lastPhysicalMousePoint = location
            }
            if let anchor = _initialDriftAnchorPoint {
                _initialDriftAnchorPoint = CGPoint(x: anchor.x + dx, y: anchor.y + dy)
            } else {
                _initialDriftAnchorPoint = location
            }
            if let anchor = _lastActivityMousePoint {
                _lastActivityMousePoint = CGPoint(x: anchor.x + dx, y: anchor.y + dy)
            } else {
                _lastActivityMousePoint = location
            }
        } else {
            _lastPhysicalMousePoint = location
            _initialDriftAnchorPoint = location
            _lastActivityMousePoint = location
        }
        _lastSeenPointerPoint = location
    }

    private func notePhysicalMouseJitterLocked(location: CGPoint) -> Bool {
        guard let anchor = _lastActivityMousePoint else {
            _lastActivityMousePoint = location
            return false
        }
        if hypot(location.x - anchor.x, location.y - anchor.y) > Self.physicalMoveJitterThresholdPx {
            _lastActivityMousePoint = location
            return true
        }
        return false
    }

    /// Evaluates physical mouse movement against the active `PointerTolerance` mode.
    /// In `.controller` mode, tracks gradual thumbstick drift up to 25.0 px/s capped
    /// at 64.0 px total displacement from the initial anchor before yielding.
    func evaluatePhysicalMouseMove(
        location: CGPoint,
        timestamp: TimeInterval,
        ignoreGrace: Bool = false
    ) -> Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        _lastSeenPointerPoint = location

        if !ignoreGrace && timestamp < _actingMouseMoveGraceUntil {
            _lastPhysicalMousePoint = location
            _initialDriftAnchorPoint = location
            _lastPhysicalMouseTimestamp = timestamp
            return false
        }

        guard let anchor = _lastPhysicalMousePoint else {
            _lastPhysicalMousePoint = location
            _initialDriftAnchorPoint = location
            _lastPhysicalMouseTimestamp = timestamp
            return false
        }

        let distFromAnchor = hypot(location.x - anchor.x, location.y - anchor.y)
        let tolerance = _pointerTolerance

        let exceeded: Bool
        switch tolerance {
        case .sensitive, .standard:
            exceeded = distFromAnchor > tolerance.thresholdPx

        case .controller:
            let initial = _initialDriftAnchorPoint ?? anchor
            let distFromInitial = hypot(location.x - initial.x, location.y - initial.y)
            if distFromAnchor > tolerance.thresholdPx
                || distFromInitial > PointerTolerance.controllerMaxTotalDriftPx
            {
                exceeded = true
            } else {
                exceeded = false
                let dt = _lastPhysicalMouseTimestamp > 0
                    ? max(0.0, timestamp - _lastPhysicalMouseTimestamp)
                    : 0.0
                let maxDriftStep = PointerTolerance.controllerMaxDriftRatePxPerSec * CGFloat(dt)
                if distFromAnchor > 0, maxDriftStep > 0 {
                    let step = min(distFromAnchor, maxDriftStep)
                    let ratio = step / distFromAnchor
                    _lastPhysicalMousePoint = CGPoint(
                        x: anchor.x + (location.x - anchor.x) * ratio,
                        y: anchor.y + (location.y - anchor.y) * ratio
                    )
                }
            }
        }

        _lastPhysicalMouseTimestamp = timestamp
        if exceeded {
            _lastPhysicalMousePoint = location
            _initialDriftAnchorPoint = location
        }
        return exceeded
    }

    @MainActor
    func drainPendingMouseMove() {
        let batch: (location: CGPoint, timestamp: TimeInterval, exceeded: Bool)? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            _mouseMoveDispatchScheduled = false
            guard let loc = _pendingMouseMoveLocation else { return nil }
            let ts = _pendingMouseMoveTimestamp
            let exceeded = _pendingMouseMoveExceeded
                && (_pendingMouseMoveBypassGraceAndArm
                    || ((ts >= _actingMouseMoveGraceUntil) && isMouseMoveYieldArmedLocked(now: ts)))
            _pendingMouseMoveLocation = nil
            _pendingMouseMoveExceeded = false
            _pendingMouseMoveBypassGraceAndArm = false
            return (loc, ts, exceeded)
        }()
        guard let batch else { return }
        self.onPhysicalMouseMoved?(batch.location)
        if batch.exceeded,
           !self.isSafetyGateActiveLocked,
           self.isPointInsideComputerUseWindow?(batch.location) != true
        {
            self.triggerUserYield(timestamp: batch.timestamp, reason: "mouse_move")
        }
    }

    @MainActor
    private func triggerUserYield(timestamp: TimeInterval, reason: String) {
        let result: (yielded: Bool, transition: SafetyStatus?) = {
            stateLock.lock()
            defer { stateLock.unlock() }
            _lastUserActivityTime = timestamp
            if reason != "mouse_move" {
                _lastNonPointerActivityTime = timestamp
            }
            guard (_sessionActive || _isAgentActing || _isTurnPausedForYield), _state != .stopped, (_isAgentActing || _state == .yielded) else {
                return (false, nil)
            }
            // While the agent is acting or paused waiting on a soft-yield takeover,
            // physical mouse movement keeps extending the yield idle timer so macOS
            // never auto-resumes mid-edit. Once the turn has stopped (observing),
            // passive mouse movement does not hold a prior yield indefinitely.
            if !_isAgentActing && !_isTurnPausedForYield && _state == .yielded && reason == "mouse_move" {
                return (false, nil)
            }
            _lastYieldActivityTime = timestamp
            let changed = (_state != .yielded)
            _state = .yielded
            if changed {
                _lastYieldReason = reason
            }
            let status = changed
                ? SafetyStatus(
                    state: _state,
                    secureInputEnabled: _secureInputEnabled,
                    screenLocked: _screenLocked
                )
                : nil
            return (true, status)
        }()

        if let status = result.transition {
            onSafetyStatusChanged?(status)
        }

        guard result.yielded else { return }
        idleResumeTimer?.invalidate()
        idleResumeTimer = Timer.scheduledTimer(
            withTimeInterval: Self.userIdleResumeSeconds,
            repeats: false
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.attemptAutoResumeFromYield()
            }
        }
    }

    @MainActor
    private func attemptAutoResumeFromYield() {
        // Never auto-resume while the user is physically holding a mouse button (e.g. mid-drag).
        if NSEvent.pressedMouseButtons != 0 {
            let shouldKeepWaiting: Bool = {
                stateLock.lock()
                defer { stateLock.unlock() }
                return _state == .yielded && !_screenLocked
            }()
            if shouldKeepWaiting {
                idleResumeTimer?.invalidate()
                idleResumeTimer = Timer.scheduledTimer(
                    withTimeInterval: 0.25,
                    repeats: false
                ) { [weak self] _ in
                    Task { @MainActor [weak self] in
                        self?.attemptAutoResumeFromYield()
                    }
                }
            }
            return
        }

        let now = ProcessInfo.processInfo.systemUptime
        let outcome: (status: SafetyStatus?, remainingWait: TimeInterval?) = {
            stateLock.lock()
            defer { stateLock.unlock() }
            guard _state == .yielded, !_screenLocked else { return (nil, nil) }
            let refTime = max(_lastYieldActivityTime, _lastNonPointerActivityTime)
            let elapsed = now - refTime
            guard elapsed >= Self.userIdleResumeSeconds - 0.05 else {
                return (nil, max(0.05, Self.userIdleResumeSeconds - elapsed))
            }
            _state = .active
            _lastYieldActivityTime = 0
            _pendingClearAfterActing = false
            return (
                SafetyStatus(
                    state: _state,
                    secureInputEnabled: _secureInputEnabled,
                    screenLocked: _screenLocked
                ),
                nil
            )
        }()

        if let remainingWait = outcome.remainingWait {
            idleResumeTimer?.invalidate()
            idleResumeTimer = Timer.scheduledTimer(
                withTimeInterval: remainingWait,
                repeats: false
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.attemptAutoResumeFromYield()
                }
            }
            return
        }

        if let status = outcome.status {
            onSafetyStatusChanged?(status)
            onResumeFromYield?()
        }
    }

    // MARK: - Edge-Triggered User Idle Gate (os:user_idle)

    private func buildActivitySnapshotLocked(now: TimeInterval) -> UserActivitySnapshot {
        let idleMs: Int
        if _isUserPhysicallyActive {
            idleMs = 0
        } else if _lastUserActivityTime > 0 {
            idleMs = max(0, Int(((now - _lastUserActivityTime) * 1000.0).rounded()))
        } else {
            idleMs = Int((Self.userIdleResumeSeconds * 1000.0).rounded())
        }
        return UserActivitySnapshot(
            userActive: _isUserPhysicallyActive,
            idleMs: idleMs,
            composerFocused: _isComposerFocused,
            secureInput: _secureInputEnabled,
            screenLocked: _screenLocked,
            pointerOnly: _isUserPhysicallyActive && _isUserPointerOnlyActivity && !_isComposerFocused
        )
    }

    private func notePhysicalActivity(timestamp: TimeInterval, pointerOnly: Bool = false) {
        let transitioned: UserActivitySnapshot? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            _lastUserActivityTime = timestamp
            if !pointerOnly {
                _lastNonPointerActivityTime = timestamp
            }
            let wasActive = _isUserPhysicallyActive
            let upgradedFromPointer = wasActive && _isUserPointerOnlyActivity && !pointerOnly
            let cooledDownToPointer = wasActive
                && !_isUserPointerOnlyActivity
                && pointerOnly
                && _lastNonPointerActivityTime > 0
                && (timestamp - _lastNonPointerActivityTime) >= Self.nonPointerToPointerCooldownSeconds
            _isUserPhysicallyActive = true
            if !wasActive {
                _isUserPointerOnlyActivity = pointerOnly
            } else if !pointerOnly {
                _isUserPointerOnlyActivity = false
            } else if cooledDownToPointer {
                _isUserPointerOnlyActivity = true
            }
            return (!wasActive || upgradedFromPointer || cooledDownToPointer)
                ? buildActivitySnapshotLocked(now: timestamp)
                : nil
        }()

        Task { @MainActor [weak self] in
            guard let self else { return }
            if let snap = transitioned {
                self.emitUserActivityIfChanged(snap)
            }
            self.rescheduleUserIdleGateTimer()
        }
    }

    @MainActor
    private func rescheduleUserIdleGateTimer() {
        userIdleGateTimer?.invalidate()
        userIdleGateTimer = Timer.scheduledTimer(
            withTimeInterval: Self.userIdleResumeSeconds,
            repeats: false
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.checkUserIdleTransition()
            }
        }
    }

    @MainActor
    private func checkUserIdleTransition() {
        let now = ProcessInfo.processInfo.systemUptime
        let outcome: (snapshot: UserActivitySnapshot?, remaining: TimeInterval?) = {
            stateLock.lock()
            defer { stateLock.unlock() }
            guard _isUserPhysicallyActive else { return (nil, nil) }
            let elapsed = now - _lastUserActivityTime
            if elapsed < Self.userIdleResumeSeconds - 0.05 {
                return (nil, Self.userIdleResumeSeconds - elapsed)
            }
            _isUserPhysicallyActive = false
            _isUserPointerOnlyActivity = false
            return (buildActivitySnapshotLocked(now: now), nil)
        }()

        if let remaining = outcome.remaining, remaining > 0.02 {
            userIdleGateTimer?.invalidate()
            userIdleGateTimer = Timer.scheduledTimer(
                withTimeInterval: remaining,
                repeats: false
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.checkUserIdleTransition()
                }
            }
            return
        }
        if let snap = outcome.snapshot {
            emitUserActivityIfChanged(snap)
        }
    }

    @MainActor
    private func emitUserActivityIfChanged(_ snapshot: UserActivitySnapshot) {
        let shouldEmit: Bool = {
            stateLock.lock()
            defer { stateLock.unlock() }
            if let prev = _lastEmittedActivity, prev.hasSameGateState(as: snapshot) {
                return false
            }
            _lastEmittedActivity = snapshot
            return true
        }()
        if shouldEmit {
            onUserActivityChanged?(snapshot)
        }
    }

    // MARK: - Carbon RegisterEventHotKey (works even during Secure Event Input)

    @MainActor
    private func installCarbonHotKeys() {
        guard carbonEventHandler == nil else { return }
        var eventSpec = EventTypeSpec(
            eventClass: OSType(kEventClassKeyboard),
            eventKind: UInt32(kEventHotKeyPressed)
        )
        let retainedBox = Unmanaged.passRetained(WeakMonitorBox(self))
        var handlerRef: EventHandlerRef?
        let installStatus = InstallEventHandler(
            GetApplicationEventTarget(),
            computerUseCarbonHotKeyCallback,
            1,
            &eventSpec,
            retainedBox.toOpaque(),
            &handlerRef
        )
        if installStatus == noErr {
            carbonEventHandler = handlerRef
            carbonHandlerBox = retainedBox
        } else {
            retainedBox.release()
        }

        registerGlobalToggleHotKey()
        syncSecureInputEscapeHotKey()
    }

    /// Pure predicate governing when the Carbon `kVK_Escape` fallback hotkey should be
    /// registered. Only registers during active Secure Event Input while the agent is
    /// actively acting (or completing an in-progress Esc x2 window) so normal single-Esc
    /// presses in apps like vim/Terminal are never swallowed during idle sessions.
    static func shouldRegisterSecureInputEscapeHotKey(
        secureInputEnabled: Bool,
        isAgentActing: Bool,
        hasPendingEscapeWindow: Bool,
        isComposerFocused: Bool,
        state: SafetyState
    ) -> Bool {
        secureInputEnabled
            && (isAgentActing || hasPendingEscapeWindow)
            && !isComposerFocused
            && state != .stopped
    }

    @MainActor
    func syncSecureInputEscapeHotKey(now: TimeInterval = ProcessInfo.processInfo.systemUptime) {
        let (shouldRegister, remainingEscWindow): (Bool, TimeInterval?) = {
            stateLock.lock()
            defer { stateLock.unlock() }
            let elapsed = (_lastEscTime > 0) ? (now - _lastEscTime) : .infinity
            let hasPending = elapsed >= 0 && elapsed <= Self.escapeDoublePressWindow
            let actingOrPaused = _isAgentActing || _isTurnPausedForYield
            let register = Self.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: _secureInputEnabled,
                isAgentActing: actingOrPaused,
                hasPendingEscapeWindow: hasPending,
                isComposerFocused: _isComposerFocused,
                state: _state
            )
            let remaining: TimeInterval? = (register && !actingOrPaused && hasPending)
                ? max(0.05, Self.escapeDoublePressWindow - elapsed + 0.02)
                : nil
            return (register, remaining)
        }()

        escapeHotKeyWindowTimer?.invalidate()
        escapeHotKeyWindowTimer = nil

        if shouldRegister {
            if escapeEmergencyHotKeyRef == nil, carbonEventHandler != nil {
                let hotKeyID = EventHotKeyID(
                    signature: Self.hotKeySignature,
                    id: Self.escapeEmergencyHotKeyID
                )
                var ref: EventHotKeyRef?
                let status = RegisterEventHotKey(
                    UInt32(kVK_Escape),
                    0,
                    hotKeyID,
                    GetApplicationEventTarget(),
                    0,
                    &ref
                )
                if status == noErr {
                    escapeEmergencyHotKeyRef = ref
                }
            }
            if let remainingEscWindow {
                escapeHotKeyWindowTimer = Timer.scheduledTimer(
                    withTimeInterval: remainingEscWindow,
                    repeats: false
                ) { [weak self] _ in
                    Task { @MainActor [weak self] in
                        self?.syncSecureInputEscapeHotKey()
                    }
                }
            }
        } else if let ref = escapeEmergencyHotKeyRef {
            UnregisterEventHotKey(ref)
            escapeEmergencyHotKeyRef = nil
        }
    }

    /// Handles a Carbon `kVK_Escape` fallback press while Secure Event Input blocks `CGEventTap`.
    /// Exposed internally for unit testing.
    @MainActor
    func handleCarbonEscapeHotKey(
        timestamp: TimeInterval = ProcessInfo.processInfo.systemUptime,
        secureInputEnabled: Bool? = nil
    ) {
        let secureNow = secureInputEnabled ?? IsSecureEventInputEnabled()
        applySystemSecurityState(secureInputEnabled: secureNow, now: timestamp)
        guard secureNow else {
            // Secure Event Input already ended: CGEventTap received this keypress, so drop
            // the Carbon duplicate after emitting updated security state and unregistering.
            return
        }
        notePhysicalActivity(timestamp: timestamp)
        if !handleEscapePress(timestamp: timestamp) {
            triggerUserYield(timestamp: timestamp, reason: "key_down")
            syncSecureInputEscapeHotKey(now: timestamp)
        }
    }

    @MainActor
    private func registerGlobalToggleHotKey() {
        if let existing = globalHotKeyRef {
            UnregisterEventHotKey(existing)
            globalHotKeyRef = nil
        }
        stateLock.lock()
        let keyCode = _globalShortcutKeyCode
        let carbonMods = _globalShortcutCarbonMods
        stateLock.unlock()

        let displayLabel = PushToTalkShortcut(
            keyCode: keyCode,
            carbonModifiers: carbonMods
        ).displayLabel

        guard carbonEventHandler != nil else {
            onGlobalShortcutRegistrationChanged?(false, displayLabel)
            return
        }

        let globalID = EventHotKeyID(
            signature: Self.hotKeySignature,
            id: Self.globalToggleHotKeyID
        )
        var hotKeyRef: EventHotKeyRef?
        let regStatus = RegisterEventHotKey(
            keyCode,
            carbonMods,
            globalID,
            GetApplicationEventTarget(),
            0,
            &hotKeyRef
        )
        if regStatus == noErr {
            globalHotKeyRef = hotKeyRef
        }
        onGlobalShortcutRegistrationChanged?(globalHotKeyRef != nil, displayLabel)
    }

    @MainActor
    private func uninstallCarbonHotKeys() {
        escapeHotKeyWindowTimer?.invalidate()
        escapeHotKeyWindowTimer = nil
        if let ref = escapeEmergencyHotKeyRef {
            UnregisterEventHotKey(ref)
            escapeEmergencyHotKeyRef = nil
        }
        if let ref = sessionCmdDHotKeyRef {
            UnregisterEventHotKey(ref)
            sessionCmdDHotKeyRef = nil
        }
        if let ref = globalHotKeyRef {
            UnregisterEventHotKey(ref)
            globalHotKeyRef = nil
        }
        if let handler = carbonEventHandler {
            RemoveEventHandler(handler)
            carbonEventHandler = nil
        }
        if let box = carbonHandlerBox {
            box.release()
            carbonHandlerBox = nil
        }
    }

    fileprivate func handleCarbonHotKey(id: UInt32) {
        Task { @MainActor [weak self] in
            guard let self else { return }
            switch id {
            case Self.globalToggleHotKeyID:
                self.onGlobalShortcutPressed?()
            case Self.sessionCmdDHotKeyID:
                self.onSessionShortcutPressed?()
            case Self.escapeEmergencyHotKeyID:
                self.handleCarbonEscapeHotKey()
            default:
                break
            }
        }
    }

    // MARK: - Secure Event Input & Screen Lock Polling

    @MainActor
    private func startPollingSystemSecurity() {
        guard pollTimer == nil else { return }
        pollSystemSecurityState()
        pollTimer = Timer.scheduledTimer(withTimeInterval: 0.5, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.pollSystemSecurityState()
            }
        }
    }

    @MainActor
    private func stopPollingSystemSecurity() {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    @MainActor
    private func pollSystemSecurityState() {
        applySystemSecurityState(
            secureInputEnabled: IsSecureEventInputEnabled(),
            screenLocked: Self.queryScreenLocked(),
            now: ProcessInfo.processInfo.systemUptime
        )
    }

    /// Single shared mutator for `_secureInputEnabled` and `_screenLocked` so every
    /// transition emits both `onSafetyStatusChanged` and `os:user_idle` (`emitUserActivityIfChanged`)
    /// and synchronizes the Carbon Esc fallback hotkey.
    @MainActor
    func applySystemSecurityState(
        secureInputEnabled secureNow: Bool,
        screenLocked lockedNow: Bool? = nil,
        now: TimeInterval = ProcessInfo.processInfo.systemUptime
    ) {
        let (changed, activitySnapshot): (SafetyStatus?, UserActivitySnapshot?) = {
            stateLock.lock()
            defer { stateLock.unlock() }
            let nextLocked = lockedNow ?? _screenLocked
            let didChange = (_secureInputEnabled != secureNow) || (_screenLocked != nextLocked)
            _secureInputEnabled = secureNow
            _screenLocked = nextLocked
            guard didChange else { return (nil, nil) }
            let status = SafetyStatus(
                state: _state,
                secureInputEnabled: _secureInputEnabled,
                screenLocked: _screenLocked
            )
            let activity = buildActivitySnapshotLocked(now: now)
            return (status, activity)
        }()

        if let status = changed {
            onSafetyStatusChanged?(status)
        }
        if let activitySnapshot {
            emitUserActivityIfChanged(activitySnapshot)
        }
        syncSecureInputEscapeHotKey(now: now)
    }

    private static func queryScreenLocked() -> Bool {
        guard let dict = CGSessionCopyCurrentDictionary() as? [String: Any] else {
            return false
        }
        if let locked = dict["CGSSessionScreenIsLocked"] as? Bool {
            return locked
        }
        if let lockedNumber = dict["CGSSessionScreenIsLocked"] as? NSNumber {
            return lockedNumber.boolValue
        }
        return false
    }
}

private func computerUseSafetyEventTapCallback(
    proxy: CGEventTapProxy,
    type: CGEventType,
    event: CGEvent,
    userInfo: UnsafeMutableRawPointer?
) -> Unmanaged<CGEvent>? {
    guard let userInfo else {
        return Unmanaged.passUnretained(event)
    }
    let box = Unmanaged<SafetyMonitor.WeakMonitorBox>.fromOpaque(userInfo).takeUnretainedValue()
    guard let monitor = box.monitor else {
        return Unmanaged.passUnretained(event)
    }

    if type == .tapDisabledByTimeout || type == .tapDisabledByUserInput {
        monitor.reenableTap()
        return Unmanaged.passUnretained(event)
    }

    // Ignore all synthetic events emitted by ADK Computer Use's InputInjector.
    if event.getIntegerValueField(.eventSourceUserData) == InputInjector.computerUseEventTag {
        if SafetyMonitor.isPointerEventType(type) {
            monitor.noteAgentPointerMove(to: event.location)
        }
        return Unmanaged.passUnretained(event)
    }

    let sourcePid = event.getIntegerValueField(.eventSourceUnixProcessID)
    let sourceStateID = event.getIntegerValueField(.eventSourceStateID)
    let isHardwareHID = SafetyMonitor.isHardwareHIDEventSource(
        sourceUnixProcessID: sourcePid,
        sourceStateID: sourceStateID
    )
    let rawKeyCode = event.getIntegerValueField(.keyboardEventKeycode)
    let keyCode: CGKeyCode = (rawKeyCode >= 0 && rawKeyCode <= Int64(UInt16.max))
        ? CGKeyCode(rawKeyCode)
        : 0
    let isAutorepeat = event.getIntegerValueField(.keyboardEventAutorepeat) != 0
    monitor.handlePhysicalEvent(
        type: type,
        location: event.location,
        keyCode: keyCode,
        flags: event.flags,
        isAutorepeat: isAutorepeat,
        timestamp: ProcessInfo.processInfo.systemUptime,
        isHardwareHID: isHardwareHID
    )
    return Unmanaged.passUnretained(event)
}

private func computerUseCarbonHotKeyCallback(
    nextHandler: EventHandlerCallRef?,
    event: EventRef?,
    userInfo: UnsafeMutableRawPointer?
) -> OSStatus {
    guard let event, let userInfo else { return OSStatus(eventNotHandledErr) }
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
          hotKeyID.signature == SafetyMonitor.hotKeySignature
    else {
        return OSStatus(eventNotHandledErr)
    }
    let box = Unmanaged<SafetyMonitor.WeakMonitorBox>.fromOpaque(userInfo).takeUnretainedValue()
    box.monitor?.handleCarbonHotKey(id: hotKeyID.id)
    return noErr
}
