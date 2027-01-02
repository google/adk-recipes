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

struct LaunchOptions: Sendable {
    let serverURL: URL?
    let forcePair: Bool
    let showPermissions: Bool

    var isStandaloneLocalMode: Bool { serverURL == nil }

    var relaunchArguments: [String] {
        guard let serverURL else { return [] }
        return ["--server", serverURL.absoluteString]
    }

    static func parse(arguments: [String] = CommandLine.arguments) -> LaunchOptions {
        var serverString: String?
        var forcePair = false
        var showPermissions = false

        var index = 1
        while index < arguments.count {
            let arg = arguments[index]
            if arg == "--server", index + 1 < arguments.count {
                serverString = arguments[index + 1]
                index += 2
            } else if arg.hasPrefix("--server=") {
                serverString = String(arg.dropFirst("--server=".count))
                index += 1
            } else if arg == "--pair" {
                forcePair = true
                index += 1
            } else if arg == "--permissions" {
                showPermissions = true
                index += 1
            } else {
                index += 1
            }
        }

        let parsedURL: URL? = serverString.flatMap { raw in
            let fallback = URL(string: "http://127.0.0.1:4848")!
            return URL(string: raw).flatMap { url -> URL? in
                guard let scheme = url.scheme?.lowercased(),
                      (scheme == "http" || scheme == "https"),
                      let host = url.host?.lowercased(), !host.isEmpty
                else {
                    return nil
                }
                let isLoopback = (host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]")
                // M7: require https for any non-loopback remote --server host.
                if !isLoopback && scheme != "https" {
                    return nil
                }
                return url
            } ?? fallback
        }

        return LaunchOptions(
            serverURL: parsedURL,
            forcePair: forcePair,
            showPermissions: showPermissions
        )
    }
}

/// Thread-safe cached snapshot of ADK Computer Use's visible UI geometry and composer focus,
/// updated on `@MainActor` and read lock-safely from background `InputInjector` tasks
/// without ever calling `DispatchQueue.main.sync`.
private final class CachedUIState: @unchecked Sendable {
    private let lock = NSLock()
    private var hudFrameCG: CGRect?
    private var otherWindowFramesCG: [CGRect] = []
    private var overlayInteractiveRectsCG: [CGRect] = []
    private var composerFocused: Bool = false

    func update(
        hudFrameCG: CGRect?,
        otherWindowFramesCG: [CGRect],
        overlayInteractiveRectsCG: [CGRect],
        composerFocused: Bool
    ) {
        lock.lock()
        self.hudFrameCG = hudFrameCG
        self.otherWindowFramesCG = otherWindowFramesCG
        self.overlayInteractiveRectsCG = overlayInteractiveRectsCG
        self.composerFocused = composerFocused
        lock.unlock()
    }

    func setComposerFocused(_ focused: Bool) {
        lock.lock()
        self.composerFocused = focused
        lock.unlock()
    }

    var isComposerFocused: Bool {
        lock.lock()
        defer { lock.unlock() }
        return composerFocused
    }

    func isBlockedTargetPoint(_ cgPoint: CGPoint) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        if let hud = hudFrameCG, hud.contains(cgPoint) {
            return true
        }
        if overlayInteractiveRectsCG.contains(where: { $0.contains(cgPoint) }) {
            return true
        }
        if otherWindowFramesCG.contains(where: { $0.contains(cgPoint) }) {
            return true
        }
        return false
    }
}

/// Deterministic voice/session lifecycle reducer used by `AppDelegate` so
/// out-of-order `mic_state` / `state` / `session_state` frames during voice
/// startup can never prematurely mute or tear down an active microphone.
struct VoiceLifecycleState: Equatable, Sendable {
    enum SessionTransitionAction: Equatable, Sendable {
        case clearPendingVoiceStart
        case muteAndReleaseMic
        case none
    }

    enum MicStateAction: Equatable, Sendable {
        case ignoreWhilePendingStart
        case applyUnmute(clearPendingVoiceStart: Bool)
        case applyMute
    }

    var isSessionActive: Bool = false
    var isVoiceMuted: Bool = true
    var pendingVoiceStart: Bool = false

    mutating func beginVoiceStart() {
        pendingVoiceStart = true
    }

    mutating func completeVoiceStart() {
        isVoiceMuted = false
    }

    mutating func handleUserMute() {
        pendingVoiceStart = false
        isVoiceMuted = true
    }

    /// Resets an in-flight voice start when the server reports an error before
    /// `session_active` ever becomes `true` (e.g. Live connect failure or bad credentials).
    /// Returns `true` when the caller should mute and release the microphone.
    mutating func handleSessionStartFailed() -> Bool {
        guard !isSessionActive && (pendingVoiceStart || !isVoiceMuted) else {
            return false
        }
        pendingVoiceStart = false
        isVoiceMuted = true
        return true
    }

    mutating func handleSessionActiveChanged(active: Bool) -> SessionTransitionAction {
        let wasActive = isSessionActive
        isSessionActive = active
        if active {
            pendingVoiceStart = false
            return .clearPendingVoiceStart
        }
        // Only tear down the microphone when an actually active session transitioned
        // `true -> false` and no new voice start is pending. Redundant `state` frames
        // reporting `session_active: false` while idle or connecting must NEVER kill
        // an in-flight or active microphone capture.
        if wasActive && !pendingVoiceStart {
            isVoiceMuted = true
            return .muteAndReleaseMic
        }
        return .none
    }

    mutating func handleMicStateChanged(muted: Bool) -> MicStateAction {
        if !muted {
            // Never clear `pendingVoiceStart` until `session_active` is actually `true`!
            // Otherwise a `mic_state(muted: false)` arriving before `session_state(active: true)`
            // would leave us vulnerable to an intervening `state(session_active: false)`.
            let shouldClearPending = isSessionActive
            if shouldClearPending {
                pendingVoiceStart = false
            }
            isVoiceMuted = false
            return .applyUnmute(clearPendingVoiceStart: shouldClearPending)
        }
        if pendingVoiceStart {
            return .ignoreWhilePendingStart
        }
        isVoiceMuted = true
        return .applyMute
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    private let options: LaunchOptions
    private let keychainStore = KeychainStore()
    private let apiKeyStore = APIKeyStore()
    private lazy var localServerManager = LocalServerManager(apiKeyStore: apiKeyStore)
    private let permissionsManager = PermissionsManager()
    private let screenCaptureEngine = ScreenCaptureEngine()
    private let audioEngine = AudioEngine()
    private let localSpeechFastpath = LocalSpeechFastpath()
    private let axSnapshotMonitor = AXControlsSnapshotMonitor()
    private let pushToTalkController = PushToTalkController()
    private let safetyMonitor = SafetyMonitor()
    private let cachedUIState = CachedUIState()

    private lazy var inputInjector = InputInjector(screenCapture: screenCaptureEngine)
    private var overlayManager: OverlayManager?
    private var hudPanel: HudPanel?
    private var hudDisplayMode: HudDisplayMode = HudDisplayModeStore.load()
    private final class AudioClientBox: @unchecked Sendable {
        private let lock = NSLock()
        private weak var client: HostClient?

        func set(_ client: HostClient?) {
            lock.lock()
            self.client = client
            lock.unlock()
        }

        func get() -> HostClient? {
            lock.lock()
            defer { lock.unlock() }
            return client
        }
    }

    private var hostClient: HostClient?
    private let audioClientBox = AudioClientBox()
    private var statusBarController: StatusBarController?
    private var settingsWindow: SettingsWindowController?
    private var apiKeyPrompt: APIKeyPromptController?
    private var activeServerURL: URL?
    private var localServerTask: Task<Void, Never>?

    private static let muteHardwareReleaseDelaySeconds: TimeInterval = 15.0
    private static let pttReleaseTailDelaySeconds: TimeInterval = 0.20
    private static let pendingVoiceStartTimeoutSeconds: TimeInterval = 16.0
    nonisolated private static let apiKeyPromptDismissedDefaultsKey = "com.google.adk.computer-use.apiKeyPromptDismissed"
    private static let welcomeNoticeShownDefaultsKey = "com.google.adk.computer-use.welcomeNoticeShown"
    private static let maxCaptureRestartAttempts: Int = 6

    private var isDuplicateInstance = false
    private var captureStarted = false
    private var audioStarted = false
    private var audioStartGeneration: UInt64 = 0
    private var audioStartTask: Task<Void, Never>?
    private var pendingAudioStartSuccessCallbacks: [@MainActor () -> Void] = []
    private var pendingAudioStartFailureCallbacks: [@MainActor () -> Void] = []
    private var audioPlaybackStartTask: Task<Void, Never>?
    private var safetyStarted = false
    private var lastSafetyState: SafetyState = .active
    private var isOnboardingActive = false
    private var voiceLifecycle = VoiceLifecycleState()
    private var isSessionActive: Bool {
        get { voiceLifecycle.isSessionActive }
        set { voiceLifecycle.isSessionActive = newValue }
    }
    private var isVoiceMuted: Bool {
        get { voiceLifecycle.isVoiceMuted }
        set { voiceLifecycle.isVoiceMuted = newValue }
    }
    private var voiceUnmuteInitiatedByPTT = false
    private var voiceOutputEnabled = false
    private var demoObserveEnabled = false
    private var isStartingMic = false
    private var currentActionSpeed: ActionSpeed = .fast
    private var confirmedActionSpeed: ActionSpeed = .fast
    private var actionSpeedUpdateSeq: UInt64 = 0
    private var pttReleasedBeforeCaptureStarted = false
    private var pttPressGeneration: UInt64 = 0
    private var pendingVoiceStart: Bool {
        get { voiceLifecycle.pendingVoiceStart }
        set { voiceLifecycle.pendingVoiceStart = newValue }
    }
    private var pendingVoiceStartUserInitiated = false
    private var pendingVoiceStartTimeoutWorkItem: DispatchWorkItem?
    private var muteHardwareReleaseWorkItem: DispatchWorkItem?
    private var pttReleaseWorkItem: DispatchWorkItem?
    private var userMinimizedHud = false
    private var hasAutoStartedVoice = false
    private var hasShownFirstVoiceLiveNotice = false
    private var pendingAPIKeySavedNotice = false
    private var serverMode = "idle" {
        didSet {
            if serverMode == "idle" && oldValue != "idle" {
                BackgroundAXExecutor.clearBackgroundTargetPid()
            }
        }
    }
    private var serverSoftYieldActive = false
    private var serverWakeAwake = false
    private var activeActionCount = 0
    private var screenObserver: NSObjectProtocol?
    private var workspaceLaunchObserver: NSObjectProtocol?
    private var workspaceActivateObserver: NSObjectProtocol?
    private var workspaceSpaceObserver: NSObjectProtocol?
    private var workspaceWakeObserver: NSObjectProtocol?
    private var workspaceScreensWakeObserver: NSObjectProtocol?
    private var screenUnlockObserver: NSObjectProtocol?
    private var workspaceDebounceWorkItem: DispatchWorkItem?
    private var workspaceSpaceEpoch: UInt64 = 0
    private var lastWorkspaceDedupeKey: String?
    private var vaultRefreshGeneration: UInt64 = 0
    private var vaultRefreshRetryWorkItem: DispatchWorkItem?
    private var vaultRefreshRestartedForEpisode: Bool = false
    private var captureRestartWorkItem: DispatchWorkItem?
    private var captureRestartAttempts: Int = 0
    private var lastServerPushToTalkSetting: Bool?
    private var lastServerBackgroundAXSetting: Bool?
    private var pendingListeningModeSync: VoiceListeningMode?
    private var listeningModeSyncTask: Task<Void, Never>?

    static func shouldSkipAPIKeyPrompt(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        dismissed: Bool = UserDefaults.standard.bool(forKey: apiKeyPromptDismissedDefaultsKey)
    ) -> Bool {
        if let project = environment["ADK_COMPUTER_USE_PROJECT"]?.trimmingCharacters(in: .whitespacesAndNewlines),
           !project.isEmpty
        {
            return true
        }
        if let project = environment["GOOGLE_CLOUD_PROJECT"]?.trimmingCharacters(in: .whitespacesAndNewlines),
           !project.isEmpty
        {
            return true
        }
        switch environment["GOOGLE_GENAI_USE_VERTEXAI"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        {
        case "1", "true", "yes":
            return true
        default:
            break
        }
        if dismissed {
            return true
        }
        return false
    }

    init(options: LaunchOptions) {
        self.options = options
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        // Single-instance check: if another com.google.adk.computer-use.mac is already running,
        // activate it and exit cleanly so we never spawn duplicate servers/status icons.
        let bundleId = Bundle.main.bundleIdentifier ?? "com.google.adk.computer-use.mac"
        let currentPid = ProcessInfo.processInfo.processIdentifier
        let existingInstances = NSRunningApplication.runningApplications(withBundleIdentifier: bundleId)
            .filter { $0.processIdentifier != currentPid && !$0.isTerminated }
        if let existing = existingInstances.first {
            isDuplicateInstance = true
            existing.activate()
            NSApp.terminate(nil)
            return
        }

        NSApp.setActivationPolicy(.regular)
        KeyboardLayout.shared.startObserving()
        AppNameIndex.shared.startAsyncIndexing()
        setupMainMenu()
        setupStatusBar()
        wireCoreSubsystems()
        permissionsManager.startPolling()

        // Calm, non-overlapping 3-step onboarding:
        // Step 1 (only if standalone local mode & no API key): show ONLY APIKeyPrompt.
        // Step 2 (only if Screen Recording or Accessibility missing): keep HudPanel hidden;
        //        show ONLY PermissionsOnboarding (auto-closes when granted -> glides HudPanel in).
        // Step 3 (ready): ONLY the floating pill appears at top-center.
        if let remoteURL = options.serverURL {
            beginStep2OrReady()
            attachToServer(url: remoteURL, localCredentials: nil)
        } else if let existingKey = apiKeyStore.resolveAPIKey() {
            beginStep2OrReady()
            launchLocalServer(apiKey: existingKey)
        } else if Self.shouldSkipAPIKeyPrompt() {
            beginStep2OrReady()
            launchLocalServer(apiKey: nil)
        } else {
            isOnboardingActive = true
            updateStatusBar()
            let prompt = APIKeyPromptController(apiKeyStore: apiKeyStore)
            self.apiKeyPrompt = prompt
            prompt.show { [weak self] result in
                guard let self else { return }
                self.apiKeyPrompt = nil
                self.beginStep2OrReady()
                switch result {
                case .aiStudio(let enteredKey):
                    self.launchLocalServer(apiKey: enteredKey, pendingBackendSetup: result)
                case .vertexAI:
                    self.launchLocalServer(apiKey: nil, pendingBackendSetup: result)
                case .skipped:
                    UserDefaults.standard.set(true, forKey: Self.apiKeyPromptDismissedDefaultsKey)
                    self.launchLocalServer(apiKey: nil)
                }
            }
            refreshCachedUIState()
        }
    }

    func applicationWillTerminate(_ notification: Notification) {
        guard !isDuplicateInstance else { return }
        inputInjector.releaseHeldMouseButtons()
        if let screenObserver {
            NotificationCenter.default.removeObserver(screenObserver)
            self.screenObserver = nil
        }
        if let workspaceLaunchObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(workspaceLaunchObserver)
            self.workspaceLaunchObserver = nil
        }
        if let workspaceActivateObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(workspaceActivateObserver)
            self.workspaceActivateObserver = nil
        }
        if let workspaceSpaceObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(workspaceSpaceObserver)
            self.workspaceSpaceObserver = nil
        }
        if let workspaceWakeObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(workspaceWakeObserver)
            self.workspaceWakeObserver = nil
        }
        if let workspaceScreensWakeObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(workspaceScreensWakeObserver)
            self.workspaceScreensWakeObserver = nil
        }
        if let screenUnlockObserver {
            DistributedNotificationCenter.default().removeObserver(screenUnlockObserver)
            self.screenUnlockObserver = nil
        }
        workspaceDebounceWorkItem?.cancel()
        workspaceDebounceWorkItem = nil
        vaultRefreshRetryWorkItem?.cancel()
        vaultRefreshRetryWorkItem = nil
        captureRestartWorkItem?.cancel()
        captureRestartWorkItem = nil
        pendingVoiceStartTimeoutWorkItem?.cancel()
        pendingVoiceStartTimeoutWorkItem = nil
        muteHardwareReleaseWorkItem?.cancel()
        muteHardwareReleaseWorkItem = nil
        pttReleaseWorkItem?.cancel()
        pttReleaseWorkItem = nil
        localServerTask?.cancel()
        localServerTask = nil
        listeningModeSyncTask?.cancel()
        listeningModeSyncTask = nil
        apiKeyPrompt?.close()
        apiKeyPrompt = nil
        permissionsManager.closeOnboardingWindow()
        settingsWindow?.close()
        settingsWindow = nil
        statusBarController?.teardown()
        statusBarController = nil
        permissionsManager.stopPolling()
        safetyMonitor.stop()
        pushToTalkController.stop()
        KeyboardLayout.shared.stopObserving()
        localSpeechFastpath.stop()
        axSnapshotMonitor.stop()
        audioStartGeneration &+= 1
        audioStartTask?.cancel()
        audioStartTask = nil
        pendingAudioStartSuccessCallbacks.removeAll()
        pendingAudioStartFailureCallbacks.removeAll()
        audioPlaybackStartTask?.cancel()
        audioPlaybackStartTask = nil
        audioEngine.stop()
        hostClient?.stop()
        overlayManager?.stop()
        hudPanel?.teardown()
        localServerManager.stopForTermination()

        let engine = screenCaptureEngine
        let semaphore = DispatchSemaphore(value: 0)
        Task.detached {
            await engine.stop()
            semaphore.signal()
        }
        _ = semaphore.wait(timeout: .now() + 1.0)
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if apiKeyPrompt?.isVisible == true {
            NSApp.activate()
            return true
        }
        if permissionsManager.isOnboardingVisible {
            permissionsManager.showOnboardingWindow(autoCloseWhenReady: !permissionsManager.allRequiredGranted)
            return true
        }
        openComputerUse(nil)
        return true
    }

    func applicationDockMenu(_ sender: NSApplication) -> NSMenu? {
        let menu = NSMenu()

        let openItem = NSMenuItem(
            title: "Open ADK Computer Use",
            action: #selector(openComputerUse(_:)),
            keyEquivalent: ""
        )
        openItem.target = self
        menu.addItem(openItem)

        let modeItem = NSMenuItem(
            title: hudDisplayMode == .pill ? "Switch to Window Mode" : "Switch to Floating Pill",
            action: #selector(toggleHudDisplayMode(_:)),
            keyEquivalent: ""
        )
        modeItem.target = self
        menu.addItem(modeItem)

        let settingsItem = NSMenuItem(
            title: "Settings...",
            action: #selector(openSettings(_:)),
            keyEquivalent: ""
        )
        settingsItem.target = self
        menu.addItem(settingsItem)

        if !options.isStandaloneLocalMode {
            let pairItem = NSMenuItem(
                title: "Pair with Remote Server...",
                action: #selector(openRemotePairing(_:)),
                keyEquivalent: ""
            )
            pairItem.target = self
            menu.addItem(pairItem)
        }

        menu.addItem(NSMenuItem.separator())

        let quitItem = NSMenuItem(
            title: "Quit ADK Computer Use",
            action: #selector(quitApp(_:)),
            keyEquivalent: ""
        )
        quitItem.target = self
        menu.addItem(quitItem)

        return menu
    }

    // MARK: - Menu Actions

    @objc func openComputerUse(_ sender: Any?) {
        userMinimizedHud = false
        overlayManager?.setVisible(true)
        showActiveHud(glide: false)
        safetyMonitor.resetToActive()
    }

    @objc func toggleHudDisplayMode(_ sender: Any?) {
        setHudDisplayMode(hudDisplayMode.toggled, revealIfHidden: true)
    }

    private var isAnyHudVisible: Bool {
        hudPanel?.isVisible ?? false
    }

    private var isAnyComposerFocused: Bool {
        hudPanel?.isComposerFocused ?? false
    }

    private var isAnySafetyGateActive: Bool {
        hudPanel?.isSafetyGateActive ?? false
    }

    private func showActiveHud(glide: Bool = false) {
        hudPanel?.setDisplayMode(hudDisplayMode, dockTopRight: false)
        if glide && hudDisplayMode == .pill {
            hudPanel?.glideIn()
        } else {
            hudPanel?.show()
        }
        updateStatusBar()
        refreshCachedUIState()
    }

    private func hideActiveHud() {
        hudPanel?.hide()
        updateStatusBar()
        refreshCachedUIState()
    }

    private func setHudDisplayMode(_ mode: HudDisplayMode, revealIfHidden: Bool = true) {
        let changed = hudDisplayMode != mode
        hudDisplayMode = mode
        HudDisplayModeStore.save(mode)

        let shouldShow = revealIfHidden || isAnyHudVisible
        hudPanel?.setDisplayMode(mode, dockTopRight: changed && mode == .window)
        if shouldShow {
            userMinimizedHud = false
            hudPanel?.show()
        }
        updateStatusBar()
        refreshCachedUIState()
    }

    private func dispatchHudEvent(_ dict: [String: Any]) {
        hudPanel?.dispatchEvent(dict)
    }

    private func dispatchMicState(muted: Bool, starting: Bool = false, label: String? = nil) {
        isStartingMic = starting
        if let hudPanel {
            hudPanel.dispatchMicState(muted: muted, starting: starting, label: label)
        }
    }

    @objc func openSettings(_ sender: Any?) {
        guard let serverURL = activeServerURL ?? options.serverURL else {
            // Allow opening API key setup even before the local server finishes starting.
            if let existingPrompt = apiKeyPrompt {
                existingPrompt.bringToFront()
                return
            }
            let prompt = APIKeyPromptController(apiKeyStore: apiKeyStore)
            self.apiKeyPrompt = prompt
            prompt.show { [weak self] result in
                guard let self else { return }
                self.apiKeyPrompt = nil
                if self.options.isStandaloneLocalMode {
                    self.beginStep2OrReady()
                    switch result {
                    case .aiStudio(let enteredKey):
                        self.launchLocalServer(apiKey: enteredKey, pendingBackendSetup: result)
                    case .vertexAI:
                        self.launchLocalServer(apiKey: nil, pendingBackendSetup: result)
                    case .skipped:
                        self.launchLocalServer(apiKey: nil)
                    }
                }
                self.updateStatusBar()
                self.refreshCachedUIState()
            }
            updateStatusBar()
            refreshCachedUIState()
            return
        }
        if let existing = settingsWindow {
            existing.updateServerURL(serverURL)
            existing.show()
            refreshCachedUIState()
            return
        }
        let controller = SettingsWindowController(
            serverURL: serverURL,
            onShowFloatingBar: { [weak self] in
                self?.openComputerUse(nil)
            }
        )
        self.settingsWindow = controller
        controller.show()
        refreshCachedUIState()
    }

    @objc func openRecentSessions(_ sender: Any?) {
        guard let serverURL = activeServerURL ?? options.serverURL else {
            openSettings(sender)
            return
        }
        var comps = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        comps?.path = "/"
        comps?.fragment = "/sessions"
        if let sessionsURL = comps?.url {
            NSWorkspace.shared.open(sessionsURL)
        } else {
            openSettings(sender)
        }
    }

    @objc func openRemotePairing(_ sender: Any?) {
        if !permissionsManager.allRequiredGranted {
            permissionsManager.showOnboardingWindow()
        }
        hostClient?.startPairingFlow()
    }

    @objc func openPermissions(_ sender: Any?) {
        permissionsManager.showOnboardingWindow(autoCloseWhenReady: !permissionsManager.allRequiredGranted) { [weak self] in
            self?.finishPermissionsOnboarding()
        }
    }

    @objc func openServerLog(_ sender: Any?) {
        let logURL = LocalServerManager.serverLogURL
        let fm = FileManager.default
        let dir = logURL.deletingLastPathComponent()
        try? fm.createDirectory(at: dir, withIntermediateDirectories: true)
        if !fm.fileExists(atPath: logURL.path) {
            fm.createFile(atPath: logURL.path, contents: nil, attributes: [.posixPermissions: 0o600])
        }
        NSWorkspace.shared.open(logURL)
    }

    @objc func quitApp(_ sender: Any?) {
        NSApp.terminate(nil)
    }

    // MARK: - Onboarding Coordination & Menu Bar Status Item

    private func beginStep2OrReady() {
        if options.showPermissions || !permissionsManager.allRequiredGranted {
            isOnboardingActive = true
            hideActiveHud()
            updateStatusBar()
            permissionsManager.showOnboardingWindow(autoCloseWhenReady: !permissionsManager.allRequiredGranted) { [weak self] in
                self?.finishPermissionsOnboarding()
            }
        } else {
            isOnboardingActive = false
            updateStatusBar()
            if !isAnyHudVisible, hudPanel != nil || hudDisplayMode == .window {
                showActiveHud(glide: true)
            }
        }
    }

    private func finishPermissionsOnboarding() {
        isOnboardingActive = false
        updateStatusBar()
        let isFirstRun = !UserDefaults.standard.bool(forKey: Self.welcomeNoticeShownDefaultsKey)
        if !userMinimizedHud, !isAnyHudVisible,
           (hudPanel != nil || hudDisplayMode == .window)
        {
            showActiveHud(glide: true)
            showFirstRunWelcomeNoticeIfNeeded()
        }
        pushHostCapabilities()
        if isFirstRun {
            // Let the HUD glide in showing Starter Scenarios and the welcome notice on first run
            // without immediately auto-starting voice over it.
            hasAutoStartedVoice = true
        } else {
            maybeAutoStartVoice()
        }
    }

    private func showFirstRunWelcomeNoticeIfNeeded() {
        guard let hudPanel else { return }
        guard !UserDefaults.standard.bool(forKey: Self.welcomeNoticeShownDefaultsKey) else { return }
        UserDefaults.standard.set(true, forKey: Self.welcomeNoticeShownDefaultsKey)
        hasAutoStartedVoice = true
        hudPanel.showBriefNotice(
            "Ready here · Click mic or press ⌥Space anytime",
            durationSeconds: 5.0
        )
    }

    private func setupStatusBar() {
        let controller = StatusBarController()
        controller.onToggleHud = { [weak self] in
            guard let self else { return }
            if self.isAnyHudVisible {
                self.userMinimizedHud = true
                self.hideActiveHud()
            } else {
                self.openComputerUse(nil)
            }
        }
        controller.onToggleDisplayMode = { [weak self] in
            self?.toggleHudDisplayMode(nil)
        }
        controller.onToggleVoice = { [weak self] in
            self?.toggleVoiceFromMenu()
        }
        controller.onSelectActionSpeed = { [weak self] speed in
            guard let self else { return }
            self.actionSpeedUpdateSeq &+= 1
            let seq = self.actionSpeedUpdateSeq
            self.currentActionSpeed = speed
            self.hostClient?.defaultActionSpeed = speed
            self.updateStatusBar()
            guard let client = self.hostClient else { return }
            Task { @MainActor [weak self, weak client] in
                let ok = await client?.applyActionSpeed(speed) ?? false
                guard let self, self.actionSpeedUpdateSeq == seq else { return }
                if ok {
                    self.confirmedActionSpeed = speed
                } else {
                    self.currentActionSpeed = self.confirmedActionSpeed
                    self.hostClient?.defaultActionSpeed = self.confirmedActionSpeed
                    self.updateStatusBar()
                }
            }
        }
        controller.onEmergencyStop = { [weak self] in
            guard let self else { return }
            BackgroundAXExecutor.clearBackgroundTargetPid()
            self.hostClient?.sendEmergencyStop()
            self.pttReleaseWorkItem?.cancel()
            self.pttReleaseWorkItem = nil
            self.clearPendingVoiceStart()
            self.isVoiceMuted = true
            self.audioEngine.setMuted(true)
            self.syncLocalSpeechListening()
            self.localSpeechFastpath.reset()
            self.releaseMicCaptureImmediately(forceHardwareRelease: true)
            self.screenCaptureEngine.setActingBurst(false)
            self.screenCaptureEngine.stopBurst()
            self.serverMode = "idle"
            self.serverSoftYieldActive = false
            self.audioEngine.flush()
            self.dispatchMicState(muted: true, starting: false)
            self.pushHudJSON([
                "type": "emergency_stop",
                "reason": "Menu bar emergency stop",
            ])
            self.updateStatusBar()
        }
        controller.onOpenPermissions = { [weak self] in
            self?.openPermissions(nil)
        }
        controller.onOpenSettings = { [weak self] in
            self?.openSettings(nil)
        }
        controller.onOpenSessions = { [weak self] in
            self?.openRecentSessions(nil)
        }
        controller.onOpenServerLog = { [weak self] in
            self?.openServerLog(nil)
        }
        controller.onQuit = { [weak self] in
            self?.quitApp(nil)
        }
        self.statusBarController = controller
        updateStatusBar()
    }

    private func activeDisplayName() -> String {
        let activeID = screenCaptureEngine.currentDisplayID
        guard let screen = DisplayGeometry.screen(for: activeID) ?? NSScreen.main ?? NSScreen.screens.first else {
            return "Display"
        }
        var name = screen.localizedName.trimmingCharacters(in: .whitespacesAndNewlines)
        name = name.replacingOccurrences(of: "Built-in Retina Display", with: "Built-in Display")
        if name.count > 22 {
            name = String(name.prefix(21)) + "…"
        }
        return name.isEmpty ? "Display" : name
    }

    private func pushHostCapabilities() {
        let snap = permissionsManager.snapshot
        dispatchHudEvent([
            "type": "host_capabilities",
            "display_name": activeDisplayName(),
            "display_count": NSScreen.screens.count,
            "screen_ready": snap.screenRecording == .granted && captureStarted,
            "can_act": snap.accessibility == .granted,
            "mic_ready": snap.microphone == .granted,
        ])
    }

    private func clearPendingVoiceStart() {
        pendingVoiceStart = false
        pendingVoiceStartUserInitiated = false
        pendingVoiceStartTimeoutWorkItem?.cancel()
        pendingVoiceStartTimeoutWorkItem = nil
    }

    private func cancelMuteHardwareReleaseTimer() {
        muteHardwareReleaseWorkItem?.cancel()
        muteHardwareReleaseWorkItem = nil
    }

    private func releaseMicCaptureImmediately(forceHardwareRelease: Bool = false) {
        cancelMuteHardwareReleaseTimer()
        isStartingMic = false
        pttReleasedBeforeCaptureStarted = false
        audioStartGeneration &+= 1
        audioStartTask?.cancel()
        audioStartTask = nil
        pendingAudioStartSuccessCallbacks.removeAll()
        pendingAudioStartFailureCallbacks.removeAll()
        audioEngine.stopCapture(forceHardwareRelease: forceHardwareRelease)
        audioStarted = false
    }

    private func scheduleMuteHardwareReleaseTimer() {
        cancelMuteHardwareReleaseTimer()
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, self.isVoiceMuted else { return }
                self.muteHardwareReleaseWorkItem = nil
                self.audioEngine.stopCapture()
                self.audioStarted = false
            }
        }
        muteHardwareReleaseWorkItem = work
        DispatchQueue.main.asyncAfter(
            deadline: .now() + Self.muteHardwareReleaseDelaySeconds,
            execute: work
        )
    }

    private func syncPushToTalkShortcutWithSafetyMonitor() {
        if pushToTalkController.isEnabled {
            let shortcut = pushToTalkController.shortcut
            safetyMonitor.setPushToTalkShortcut(
                keyCode: UInt16(truncatingIfNeeded: shortcut.keyCode),
                modifiers: shortcut.cgEventFlags
            )
        } else {
            safetyMonitor.setPushToTalkShortcut(keyCode: nil, modifiers: [])
        }
    }

    private static let maxVaultFilterRefreshRetries = 5
    private static let vaultFilterSlowRetryIntervalSeconds: TimeInterval = 1.0

    private func refreshFilterAndReleaseSuppression(
        requestImmediateFrameOnRelease: Bool = false,
        retryCount: Int = 0
    ) {
        vaultRefreshRetryWorkItem?.cancel()
        vaultRefreshRetryWorkItem = nil
        vaultRefreshGeneration &+= 1
        let gen = vaultRefreshGeneration
        // Never release suppression or reset the episode latch while !captureStarted:
        // during a 0.5 s restart wait or stream stall, the prior SCStream may still be
        // running until start() replaces it (and start() re-audits via this method).
        guard captureStarted else {
            return
        }
        screenCaptureEngine.setEmissionSuppressed(true)
        screenCaptureEngine.stopBurst()
        screenCaptureEngine.refreshContentFilter { [weak self] excludedOK in
            Task { @MainActor [weak self] in
                guard let self, self.vaultRefreshGeneration == gen, self.captureStarted else {
                    return
                }
                if excludedOK {
                    self.vaultRefreshRestartedForEpisode = false
                    self.screenCaptureEngine.setEmissionSuppressed(false)
                    if requestImmediateFrameOnRelease {
                        self.screenCaptureEngine.requestImmediateFrame()
                    }
                    return
                }
                let activeDenylisted = await ScreenCaptureEngine.runningDenylistedBundleIDsToExclude()
                guard self.vaultRefreshGeneration == gen, self.captureStarted else {
                    return
                }
                if activeDenylisted.isEmpty {
                    self.vaultRefreshRestartedForEpisode = false
                    self.screenCaptureEngine.setEmissionSuppressed(false)
                    if requestImmediateFrameOnRelease {
                        self.screenCaptureEngine.requestImmediateFrame()
                    }
                    return
                }
                if retryCount >= Self.maxVaultFilterRefreshRetries && !self.vaultRefreshRestartedForEpisode {
                    // Fail-closed recovery: allow at most ONE stream restart per failure
                    // episode without awaiting stopCapture() (start() detaches teardown of
                    // the old stream so a wedged SCStream can never hang recovery).
                    self.vaultRefreshRestartedForEpisode = true
                    self.captureStarted = false
                    self.pushHostCapabilities()
                    self.dispatchHudEvent([
                        "type": "capture_error",
                        "reason": "filter_refresh_failed",
                        "error": "Screen capture privacy filter refresh failed; restarting capture stream.",
                    ])
                    self.scheduleScreenCaptureRestart(delay: 0.5)
                    return
                }
                // Fail-closed: keep emission suppressed while any frontmost or windowed
                // denylisted app (on any Space) is not yet excluded. Back off to 1.0 s
                // after the one stream restart has already been attempted for this episode.
                let nextDelay: TimeInterval = (retryCount >= Self.maxVaultFilterRefreshRetries)
                    ? Self.vaultFilterSlowRetryIntervalSeconds
                    : 0.15
                let nextRetryCount = min(retryCount + 1, Self.maxVaultFilterRefreshRetries)
                let retry = DispatchWorkItem { [weak self] in
                    Task { @MainActor [weak self] in
                        guard let self, self.vaultRefreshGeneration == gen else { return }
                        self.vaultRefreshRetryWorkItem = nil
                        self.refreshFilterAndReleaseSuppression(
                            requestImmediateFrameOnRelease: requestImmediateFrameOnRelease,
                            retryCount: nextRetryCount
                        )
                    }
                }
                self.vaultRefreshRetryWorkItem = retry
                DispatchQueue.main.asyncAfter(deadline: .now() + nextDelay, execute: retry)
            }
        }
    }

    private func enableVoiceListening(fromPTT: Bool = false, userInitiated: Bool = true) {
        if userInitiated {
            safetyMonitor.resetToActive()
            if screenCaptureEngine.isStoppedByUser && permissionsManager.screenRecording == .granted {
                startScreenCapture(userInitiated: true)
            }
        }
        voiceUnmuteInitiatedByPTT = fromPTT
        pttReleaseWorkItem?.cancel()
        pttReleaseWorkItem = nil
        cancelMuteHardwareReleaseTimer()

        if permissionsManager.microphone != .granted {
            if permissionsManager.microphone == .notDetermined {
                pendingVoiceStart = true
                pendingVoiceStartUserInitiated = userInitiated
                pendingVoiceStartTimeoutWorkItem?.cancel()
                pendingVoiceStartTimeoutWorkItem = nil
            } else {
                clearPendingVoiceStart()
                isVoiceMuted = true
                audioEngine.setMuted(true)
                dispatchMicState(muted: true, starting: false)
                updateStatusBar()
            }
            permissionsManager.requestOrOpenMicrophone()
            return
        }
        voiceLifecycle.beginVoiceStart()
        pendingVoiceStartTimeoutWorkItem?.cancel()
        pendingVoiceStartTimeoutWorkItem = nil

        let completeVoiceStart: @MainActor () -> Void = { [weak self] in
            guard let self else { return }
            if fromPTT && self.pushToTalkController.isEnabled && !self.pushToTalkController.isPressed {
                let alreadyNotified = self.pttReleasedBeforeCaptureStarted
                self.pttReleasedBeforeCaptureStarted = false
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.clearPendingVoiceStart()
                self.voiceUnmuteInitiatedByPTT = false
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.scheduleMuteHardwareReleaseTimer()
                self.dispatchMicState(muted: true, starting: false)
                if !alreadyNotified {
                    self.hudPanel?.showBriefNotice(
                        "Mic was still starting — hold slightly longer",
                        durationSeconds: 2.5
                    )
                }
                self.updateStatusBar()
                return
            }
            self.pttReleasedBeforeCaptureStarted = false
            self.voiceLifecycle.completeVoiceStart()
            // Arm the pendingVoiceStart failsafe timeout AFTER AudioEngine is actually running
            // and `sendMicToggle(muted: false)` is sent (16s covers server's 15s StartSession timeout).
            self.pendingVoiceStartTimeoutWorkItem?.cancel()
            if !self.isSessionActive {
                let timeoutWork = DispatchWorkItem { [weak self] in
                    Task { @MainActor [weak self] in
                        guard let self else { return }
                        self.pendingVoiceStartTimeoutWorkItem = nil
                        if self.voiceLifecycle.handleSessionStartFailed() {
                            self.voiceUnmuteInitiatedByPTT = false
                            self.hostClient?.resetDesiredMicMuted()
                            self.audioEngine.setMuted(true)
                            self.syncLocalSpeechListening()
                            self.releaseMicCaptureImmediately()
                            self.screenCaptureEngine.stopBurst()
                            self.dispatchMicState(muted: true, starting: false)
                            self.hudPanel?.showBriefNotice(
                                "Voice session timed out. Check your API key or network in Settings.",
                                durationSeconds: 4.0
                            )
                            self.updateStatusBar()
                        }
                    }
                }
                self.pendingVoiceStartTimeoutWorkItem = timeoutWork
                DispatchQueue.main.asyncAfter(
                    deadline: .now() + Self.pendingVoiceStartTimeoutSeconds,
                    execute: timeoutWork
                )
            } else {
                self.clearPendingVoiceStart()
            }
            self.audioEngine.setMuted(false)
            self.syncLocalSpeechListening()
            self.screenCaptureEngine.triggerBurst(duration: ScreenCaptureEngine.defaultBurstDurationSeconds)
            // Server auto-starts a voice Live session if idle on muted == false.
            self.hostClient?.sendMicToggle(muted: false)
            self.dispatchMicState(muted: false, starting: false)
            self.updateStatusBar()
        }

        if audioStarted && audioEngine.isCaptureRunning {
            completeVoiceStart()
            return
        }

        // Cold mic start (e.g. after 15 s hardware release): show "Starting mic..."
        // immediately and switch to "Listening" only once capture actually starts.
        pttReleasedBeforeCaptureStarted = false
        dispatchMicState(muted: true, starting: true, label: "Starting mic...")
        updateStatusBar()

        startAudioEngineAsync(
            onSuccess: completeVoiceStart,
            onFailure: { [weak self] in
                guard let self else { return }
                self.pttReleasedBeforeCaptureStarted = false
                self.clearPendingVoiceStart()
                self.voiceUnmuteInitiatedByPTT = false
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.dispatchMicState(muted: true, starting: false)
                self.updateStatusBar()
            }
        )
    }

    private func maybeAutoStartVoice() {
        guard !hasAutoStartedVoice else { return }
        guard UserDefaults.standard.bool(forKey: Self.welcomeNoticeShownDefaultsKey) else { return }
        guard !pushToTalkController.isEnabled else { return }
        guard permissionsManager.allRequiredGranted else { return }
        guard permissionsManager.microphone != .denied else { return }
        guard !isOnboardingActive, apiKeyPrompt == nil, !permissionsManager.isOnboardingVisible else { return }
        guard case .connected = hostClient?.connectionState else { return }
        hasAutoStartedVoice = true
        enableVoiceListening(userInitiated: false)
    }

    private func toggleVoiceFromMenu() {
        hasAutoStartedVoice = true
        let currentlyListening = isSessionActive && !isVoiceMuted
        if currentlyListening {
            pttReleaseWorkItem?.cancel()
            pttReleaseWorkItem = nil
            clearPendingVoiceStart()
            isVoiceMuted = true
            audioEngine.setMuted(true)
            syncLocalSpeechListening()
            releaseMicCaptureImmediately()
            screenCaptureEngine.stopBurst()
            hostClient?.sendMicToggle(muted: true)
            dispatchMicState(muted: true, starting: false)
            updateStatusBar()
        } else {
            enableVoiceListening(userInitiated: true)
        }
    }

    private func updateStatusBar() {
        let isActing = activeActionCount > 0 || serverMode == "acting"
        safetyMonitor.setTurnPausedForYield(serverSoftYieldActive)
        safetyMonitor.setAgentActing(isActing)
        safetyMonitor.setAgentExecutingOSInput(activeActionCount > 0)

        let isWakeWordStandby = permissionsManager.listeningMode == .wakeWord && !serverWakeAwake
        let state: StatusBarState
        if apiKeyPrompt != nil || !permissionsManager.allRequiredGranted {
            state = .setupRequired
        } else if isActing {
            state = .acting
        } else if isSessionActive && !isVoiceMuted && !isWakeWordStandby {
            state = .listening
        } else {
            state = .ready
        }

        statusBarController?.update(StatusBarSnapshot(
            state: state,
            isHudVisible: isAnyHudVisible,
            isVoiceActive: isSessionActive && !isVoiceMuted,
            allPermissionsGranted: permissionsManager.allRequiredGranted,
            displayMode: hudDisplayMode,
            actionSpeed: currentActionSpeed
        ))
    }

    private func inspectHudStateMessage(_ jsonStr: String) {
        guard let data = jsonStr.data(using: .utf8),
              let dict = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let msgType = dict["type"] as? String
        else {
            return
        }
        // Keep VoiceLifecycleState (driven by onSessionActiveChanged / onMicStateChanged)
        // as the single source of truth for isSessionActive and isVoiceMuted.
        if msgType == "state" {
            var changed = false
            let softYield = (dict["soft_yield_active"] as? Bool) ?? false
            if serverSoftYieldActive != softYield {
                serverSoftYieldActive = softYield
                changed = true
            }
            if let mode = dict["mode"] as? String {
                serverMode = mode
                screenCaptureEngine.setActingBurst(mode == "acting")
                changed = true
            }
            if let active = dict["session_active"] as? Bool, !active {
                if serverWakeAwake {
                    serverWakeAwake = false
                    changed = true
                }
            } else if let wakeAwake = dict["wake_awake"] as? Bool, serverWakeAwake != wakeAwake {
                serverWakeAwake = wakeAwake
                changed = true
            }
            if changed {
                updateStatusBar()
            }
        } else if msgType == "session_state" {
            if let active = dict["active"] as? Bool, !active, serverWakeAwake {
                serverWakeAwake = false
                updateStatusBar()
            }
        } else if msgType == "emergency_stop" {
            BackgroundAXExecutor.clearBackgroundTargetPid()
            serverMode = "idle"
            serverSoftYieldActive = false
            serverWakeAwake = false
            screenCaptureEngine.setActingBurst(false)
            updateStatusBar()
        }
    }

    private func setupMainMenu() {
        let mainMenu = NSMenu()

        let appMenuItem = NSMenuItem()
        let appMenu = NSMenu(title: "ADK Computer Use")
        appMenu.addItem(withTitle: "Open ADK Computer Use", action: #selector(openComputerUse(_:)), keyEquivalent: "o")
        appMenu.addItem(withTitle: "Settings...", action: #selector(openSettings(_:)), keyEquivalent: ",")
        if !options.isStandaloneLocalMode {
            appMenu.addItem(withTitle: "Pair with Remote Server...", action: #selector(openRemotePairing(_:)), keyEquivalent: "")
        }
        appMenu.addItem(withTitle: "Permissions...", action: #selector(openPermissions(_:)), keyEquivalent: "")
        appMenu.addItem(NSMenuItem.separator())
        appMenu.addItem(withTitle: "Quit ADK Computer Use", action: #selector(quitApp(_:)), keyEquivalent: "q")
        for item in appMenu.items where item.action != nil {
            item.target = self
        }
        appMenuItem.submenu = appMenu
        mainMenu.addItem(appMenuItem)

        // Standard Edit menu so Cut/Copy/Paste/Select All work inside the HUD and Settings WKWebViews.
        let editMenuItem = NSMenuItem()
        let editMenu = NSMenu(title: "Edit")
        editMenu.addItem(withTitle: "Undo", action: Selector(("undo:")), keyEquivalent: "z")
        editMenu.addItem(withTitle: "Redo", action: Selector(("redo:")), keyEquivalent: "Z")
        editMenu.addItem(NSMenuItem.separator())
        editMenu.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        editMenu.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        editMenu.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        editMenu.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editMenuItem.submenu = editMenu
        mainMenu.addItem(editMenuItem)

        // Window menu so Cmd+W closes Settings / Permissions / Setup windows cleanly.
        let windowMenuItem = NSMenuItem()
        let windowMenu = NSMenu(title: "Window")
        let toggleModeMenuItem = NSMenuItem(
            title: "Toggle Pill / Window Mode",
            action: #selector(toggleHudDisplayMode(_:)),
            keyEquivalent: "w"
        )
        toggleModeMenuItem.keyEquivalentModifierMask = [.command, .shift]
        toggleModeMenuItem.target = self
        windowMenu.addItem(toggleModeMenuItem)
        windowMenu.addItem(NSMenuItem.separator())
        windowMenu.addItem(
            withTitle: "Close Window",
            action: #selector(NSWindow.performClose(_:)),
            keyEquivalent: "w"
        )
        windowMenuItem.submenu = windowMenu
        mainMenu.addItem(windowMenuItem)

        NSApp.mainMenu = mainMenu
    }

    // MARK: - Local Server & Attachment

    private func launchLocalServer(apiKey: String?, pendingBackendSetup: SetupPromptResult? = nil) {
        let previousTask = localServerTask
        previousTask?.cancel()
        localServerTask = Task { @MainActor [weak self] in
            await previousTask?.value
            guard let self, !Task.isCancelled else { return }
            do {
                let info = try await self.localServerManager.start(apiKey: apiKey)
                guard !Task.isCancelled else { return }
                let creds = PairingCredentials(hostId: info.hostId, secret: info.secret)
                self.attachToServer(url: info.serverURL, localCredentials: creds)
                if let setup = pendingBackendSetup {
                    await self.applyPendingBackendSetup(setup)
                }
            } catch is CancellationError {
                return
            } catch {
                let alert = NSAlert()
                alert.alertStyle = .critical
                alert.messageText = "Could not start local ADK Computer Use server"
                alert.informativeText = error.localizedDescription
                alert.addButton(withTitle: "Retry")
                alert.addButton(withTitle: "Open Server Log")
                alert.addButton(withTitle: "Dismiss")
                let response = alert.runModal()
                guard !Task.isCancelled else { return }
                switch response {
                case .alertFirstButtonReturn:
                    self.localServerTask = nil
                    self.launchLocalServer(
                        apiKey: self.apiKeyStore.resolveAPIKey() ?? apiKey,
                        pendingBackendSetup: pendingBackendSetup
                    )
                case .alertSecondButtonReturn:
                    self.openServerLog(nil)
                default:
                    break
                }
            }
        }
    }

    private func applyPendingBackendSetup(_ setup: SetupPromptResult) async {
        for attempt in 0..<2 {
            if attempt > 0 {
                try? await Task.sleep(nanoseconds: 250_000_000)
            }
            guard !Task.isCancelled, let client = hostClient else { return }
            let ok: Bool
            switch setup {
            case .aiStudio:
                ok = await client.applyBackendSetup(backend: "aistudio")
            case .vertexAI(let project, let location):
                ok = await client.applyBackendSetup(backend: "vertex", project: project, location: location)
            case .skipped:
                return
            }
            if ok {
                if case .vertexAI = setup {
                    UserDefaults.standard.set(true, forKey: Self.apiKeyPromptDismissedDefaultsKey)
                }
                return
            }
        }
        pushHudJSON(["type": "error", "error": "Could not save the model backend. Choose it again in Settings."])
    }

    private func attachToServer(url: URL, localCredentials: PairingCredentials?) {
        hostClient?.stop()
        overlayManager?.stop()
        hudPanel?.teardown()

        // Reset safety, session, and audio state cleanly when re-attaching.
        safetyMonitor.setComposerFocused(false)
        safetyMonitor.setSafetyGateActive(false)
        safetyMonitor.setSessionActive(false)
        pttReleaseWorkItem?.cancel()
        pttReleaseWorkItem = nil
        clearPendingVoiceStart()
        isSessionActive = false
        isVoiceMuted = true
        serverMode = "idle"
        serverSoftYieldActive = false
        screenCaptureEngine.setActingBurst(false)
        lastServerPushToTalkSetting = nil
        lastServerBackgroundAXSetting = nil
        listeningModeSyncTask?.cancel()
        listeningModeSyncTask = nil
        audioEngine.setMuted(true)
        syncLocalSpeechListening()
        localSpeechFastpath.reset()
        releaseMicCaptureImmediately()
        axSnapshotMonitor.setEnabled(false)
        audioEngine.flush()

        activeServerURL = url
        screenCaptureEngine.configureServerURL(url)
        settingsWindow?.updateServerURL(url)

        let overlay = OverlayManager(serverURL: url)
        let hud = HudPanel(serverURL: url)
        let client = HostClient(serverURL: url, keychain: keychainStore)

        self.overlayManager = overlay
        self.hudPanel = hud
        self.hostClient = client
        self.audioClientBox.set(client)

        wireServerSubsystems(overlay: overlay, hud: hud, client: client)

        overlay.start()
        overlay.targetDisplayID = screenCaptureEngine.currentDisplayID
        if !isOnboardingActive && !userMinimizedHud && !permissionsManager.isOnboardingVisible {
            showActiveHud(glide: true)
            if pendingAPIKeySavedNotice {
                pendingAPIKeySavedNotice = false
                hudPanel?.showBriefNotice("API key saved · Ready here", durationSeconds: 3.5)
            } else {
                showFirstRunWelcomeNoticeIfNeeded()
            }
        }
        updateStatusBar()
        refreshCachedUIState()

        if let localCredentials {
            client.startLocal(credentials: localCredentials)
        } else {
            client.start(forcePair: options.forcePair)
        }
    }

    // MARK: - Subsystem Wiring

    private func wireCoreSubsystems() {
        // 0. LocalServerManager crash recovery
        localServerManager.onServerRestarted = { [weak self] info in
            guard let self else { return }
            let creds = PairingCredentials(hostId: info.hostId, secret: info.secret)
            self.attachToServer(url: info.serverURL, localCredentials: creds)
        }
        localServerManager.onServerCrashExhausted = { [weak self] error in
            self?.pushHudJSON([
                "type": "error",
                "error": "Local server stopped unexpectedly: \(error.localizedDescription)",
            ])
        }

        // 1. PermissionsManager
        permissionsManager.relaunchArgs = options.relaunchArguments
        permissionsManager.onOpenSettingsRequested = { [weak self] in
            self?.openSettings(nil)
        }
        permissionsManager.onSpeechRecognitionChanged = { [weak self] in
            self?.syncLocalSpeechListening()
        }
        permissionsManager.onPermissionsChanged = { [weak self] snapshot in
            guard let self else { return }
            self.hostClient?.sendPermissions(snapshot)
            self.hudPanel?.dispatchEvent([
                "type": "permissions",
                "screen_recording": snapshot.screenRecording.rawValue,
                "accessibility": snapshot.accessibility.rawValue,
                "microphone": snapshot.microphone.rawValue,
                "shortcut_configured": snapshot.shortcutConfigured,
                "current_step": snapshot.currentStep.rawValue,
            ])

            if snapshot.accessibility == .granted {
                self.safetyMonitor.ensureEventTapRunning()
            }
            self.syncAXSnapshotMonitor()

            if snapshot.screenRecording == .granted && !self.captureStarted {
                self.captureRestartAttempts = 0
                self.startScreenCapture()
            }

            if snapshot.microphone == .granted {
                if self.pendingVoiceStart && self.isVoiceMuted {
                    self.enableVoiceListening(userInitiated: self.pendingVoiceStartUserInitiated)
                } else if !self.isVoiceMuted && (!self.audioStarted || !self.audioEngine.isCaptureRunning) {
                    self.startAudioEngineAsync(
                        onSuccess: { [weak self] in
                            guard let self, !self.isVoiceMuted else { return }
                            self.audioEngine.setMuted(false)
                        },
                        onFailure: {}
                    )
                }
            } else if snapshot.microphone == .denied && self.pendingVoiceStart && self.isVoiceMuted {
                self.clearPendingVoiceStart()
                self.voiceUnmuteInitiatedByPTT = false
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.dispatchMicState(muted: true, starting: false)
                self.pushHudJSON([
                    "type": "audio_error",
                    "error": "Microphone permission denied. Enable it in System Settings.",
                ])
                self.updateStatusBar()
            }

            if self.permissionsManager.allRequiredGranted,
               !self.isOnboardingActive,
               !self.userMinimizedHud,
               self.apiKeyPrompt == nil,
               !self.permissionsManager.isOnboardingVisible,
               !self.isAnyHudVisible,
               (self.hudPanel != nil || self.hudDisplayMode == .window)
            {
                self.showActiveHud(glide: true)
            }

            self.pushHostCapabilities()
            self.maybeAutoStartVoice()
            self.updateStatusBar()
        }
        permissionsManager.onListeningModeChanged = { [weak self] mode in
            guard let self else { return }
            self.pendingListeningModeSync = mode
            if !PushToTalkController.hasEnvironmentOverride {
                self.applyPushToTalkEnabled(mode.serverPushToTalk)
            }
            self.syncListeningModeToServerIfConnected(mode)
            self.updateStatusBar()
        }

        // 2. ScreenCaptureEngine
        let snapshotMonitor = axSnapshotMonitor
        screenCaptureEngine.onFrameCaptured = { [weak self] frame in
            snapshotMonitor.scheduleRefresh(fromScreenChange: true)
            Task { @MainActor [weak self] in
                self?.hostClient?.enqueueFrame(frame)
            }
        }
        screenCaptureEngine.onStreamStopped = { [weak self] error in
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.captureStarted = false
                self.captureRestartWorkItem?.cancel()
                self.captureRestartWorkItem = nil
                if PermissionsManager.isUserStoppedError(error) {
                    self.captureRestartAttempts = 0
                    self.pushHostCapabilities()
                    self.dispatchHudEvent([
                        "type": "capture_error",
                        "reason": "user_stopped",
                        "error": "Screen sharing was stopped from macOS. Start a session or unmute to resume.",
                    ])
                    self.updateStatusBar()
                    return
                }
                let message = "Screen capture stopped: \(error.localizedDescription)"
                if PermissionsManager.isExplicitPermissionError(error) {
                    self.permissionsManager.markScreenRecordingRevoked(reason: message)
                    self.dispatchHudEvent([
                        "type": "capture_error",
                        "reason": "stream_stopped",
                        "error": message,
                    ])
                } else {
                    self.pushHostCapabilities()
                    self.scheduleScreenCaptureRestart()
                }
            }
        }
        screenCaptureEngine.onStreamStalled = { [weak self] in
            Task { @MainActor [weak self] in
                guard let self,
                      self.permissionsManager.screenRecording == .granted,
                      !self.screenCaptureEngine.isStoppedByUser
                else {
                    return
                }
                self.captureStarted = false
                self.captureRestartAttempts = 0
                self.scheduleScreenCaptureRestart(delay: 0.25)
            }
        }

        // 3. SafetyMonitor (callbacks always dispatched on MainActor)
        safetyMonitor.isPointInsideComputerUseWindow = { [weak self] cgPoint in
            guard let self else { return false }
            return self.isCGPointInsideComputerUseUI(cgPoint)
        }
        safetyMonitor.onEmergencyStop = { [weak self] in
            guard let self else { return }
            BackgroundAXExecutor.clearBackgroundTargetPid()
            self.hostClient?.sendEmergencyStop()
            self.pttReleaseWorkItem?.cancel()
            self.pttReleaseWorkItem = nil
            self.clearPendingVoiceStart()
            self.isVoiceMuted = true
            self.audioEngine.setMuted(true)
            self.syncLocalSpeechListening()
            self.localSpeechFastpath.reset()
            self.releaseMicCaptureImmediately(forceHardwareRelease: true)
            self.screenCaptureEngine.setActingBurst(false)
            self.screenCaptureEngine.stopBurst()
            self.serverMode = "idle"
            self.serverSoftYieldActive = false
            self.serverWakeAwake = false
            self.audioEngine.flush()
            self.dispatchMicState(muted: true, starting: false)
            self.pushHudJSON([
                "type": "emergency_stop",
                "reason": "Esc pressed twice",
            ])
            self.updateStatusBar()
        }
        safetyMonitor.onSafetyStatusChanged = { [weak self] status in
            guard let self else { return }
            let previousState = self.lastSafetyState
            self.lastSafetyState = status.state
            let yieldReason = (status.state == .yielded) ? self.safetyMonitor.lastYieldReason : nil
            self.hostClient?.sendSafetyStatus(status, reason: yieldReason)
            if status.state == .yielded && previousState != .yielded {
                self.hostClient?.sendUserYield(reason: self.safetyMonitor.lastYieldReason)
            }
            if status.screenLocked || status.state == .stopped {
                self.screenCaptureEngine.stopBurst()
                self.hostClient?.clearActionQueue(
                    reason: status.screenLocked ? "screen locked" : "emergency stop"
                )
            }
            var safetyPayload: [String: Any] = [
                "type": "safety_state",
                "state": status.state.rawValue,
                "secure_input_enabled": status.secureInputEnabled,
                "screen_locked": status.screenLocked,
            ]
            if let yieldReason {
                safetyPayload["reason"] = yieldReason
            }
            self.pushHudJSON(safetyPayload)
        }
        safetyMonitor.onPhysicalMouseMoved = { [weak self] cgPoint in
            self?.overlayManager?.updatePhysicalCursor(cgPoint: cgPoint)
        }
        safetyMonitor.onUserActivityChanged = { [weak self] activity in
            self?.emitUserActivityEvent(activity)
        }
        safetyMonitor.onPhysicalMouseDown = { [weak self] cgPoint, ts in
            self?.hudPanel?.recordPhysicalMouseDown(cgPoint: cgPoint, timestamp: ts)
            self?.maybeEmitDemoClickTarget(at: cgPoint, timestamp: ts)
        }
        safetyMonitor.onPhysicalMouseUp = { [weak self] cgPoint, ts in
            self?.hudPanel?.recordPhysicalMouseUp(cgPoint: cgPoint, timestamp: ts)
        }
        safetyMonitor.onGlobalShortcutPressed = { [weak self] in
            guard let self else { return }
            if self.isOnboardingActive || self.apiKeyPrompt?.isVisible == true || self.permissionsManager.isOnboardingVisible {
                NSApp.activate()
                return
            }
            if self.isAnyHudVisible {
                self.userMinimizedHud = true
                self.hideActiveHud()
            } else {
                self.userMinimizedHud = false
                self.showActiveHud(glide: false)
            }
        }
        safetyMonitor.onGlobalShortcutRegistrationChanged = { [weak self] registered, displayLabel in
            self?.permissionsManager.updateShortcutRegistration(
                registered: registered,
                displayLabel: displayLabel
            )
        }
        safetyMonitor.onSessionShortcutPressed = { [weak self] in
            self?.pushHudJSON(["type": "session_shortcut", "key": "cmd+d"])
        }

        // 4. InputInjector (reads lock-protected cached snapshot; zero DispatchQueue.main.sync)
        let uiState = cachedUIState
        inputInjector.isBlockedTargetPoint = { cgPoint in
            uiState.isBlockedTargetPoint(cgPoint)
        }
        inputInjector.withHudParkedIfNeeded = { [weak self] targets, action in
            guard let self else {
                try await action()
                return
            }
            try await self.runWithHudAutoPark(targets: targets, action: action)
        }
        inputInjector.isComposerFocused = {
            uiState.isComposerFocused
        }
        let safety = safetyMonitor
        inputInjector.isScreenLocked = { [weak safety] in
            safety?.isScreenLocked ?? false
        }
        inputInjector.isSecureInputEnabled = { [weak safety] in
            safety?.isSecureInputEnabled ?? false
        }
        inputInjector.shouldAbortAction = { [weak safety] in
            safety?.abortReason
        }
        inputInjector.onAgentPointerMoved = { [weak safety] point in
            safety?.noteAgentPointerMove(to: point)
        }
        inputInjector.onBurstStateChanged = { [weak self] active in
            Task { @MainActor [weak self] in
                self?.overlayManager?.setSyntheticBurstActive(active)
            }
        }
        inputInjector.onPerAppDenialDetected = { [weak self] bundleId in
            Task { @MainActor [weak self] in
                self?.dispatchHudEvent([
                    "type": "injection_denied",
                    "bundle_id": bundleId,
                    "message": "macOS denied control for \(bundleId) — open Privacy & Security",
                ])
            }
        }

        // 5. AudioEngine + Speculative On-Device STT Fastpath
        let localSTT = localSpeechFastpath
        let audioClientBox = self.audioClientBox
        audioEngine.onAudioChunk = { packet in
            localSTT.pushAudioPacket(packet)
            audioClientBox.get()?.sendAudioChunk(packet)
        }
        let captureEngine = screenCaptureEngine
        localSpeechFastpath.onSpeculativeTranscript = { [weak self] text, isForcedCommit in
            Task { @MainActor [weak self] in
                guard let self else { return }
                guard !self.isVoiceMuted || isForcedCommit else { return }
                self.hostClient?.sendSpeculativeVoiceText(text)
            }
        }
        localSpeechFastpath.onSpeechOnset = {
            captureEngine.triggerBurst(duration: ScreenCaptureEngine.defaultBurstDurationSeconds)
        }
        localSpeechFastpath.onPreopenHint = { [weak self] hint in
            Task { @MainActor [weak self] in
                guard let self, !self.isVoiceMuted else { return }
                self.hostClient?.sendPreopenHint(hint)
            }
        }

        // 6. Delta-Triggered Foreground AX Controls Snapshot Monitor
        axSnapshotMonitor.displayIDProvider = {
            captureEngine.currentDisplayID
        }
        axSnapshotMonitor.captureRegionProvider = {
            captureEngine.activeCaptureRegion
        }
        axSnapshotMonitor.onSnapshotChanged = { [weak self] snapshot in
            Task { @MainActor [weak self] in
                self?.hostClient?.sendAXControlsSnapshot(snapshot)
            }
        }
        axSnapshotMonitor.onScanDiagnostic = { [weak self] diag in
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.hostClient?.sendAXStatus(
                    accessibility: "\(self.permissionsManager.accessibility)",
                    enabled: true,
                    detail: diag
                )
            }
        }
        axSnapshotMonitor.onUrgentUIEvent = {
            captureEngine.triggerBurst(duration: ScreenCaptureEngine.defaultBurstDurationSeconds)
            captureEngine.requestImmediateFrame()
        }
        axSnapshotMonitor.onNotificationBannerChanged = { [weak self] banner in
            Task { @MainActor [weak self] in
                guard let self else { return }
                let dedupe = "nc:\(banner.present ? 1 : 0):\(banner.x),\(banner.y),\(banner.w),\(banner.h)"
                self.emitOSReactiveEvent(
                    source: "os:notification_banner",
                    kind: "obstacle",
                    priority: 70,
                    dedupeKey: dedupe,
                    payload: [
                        "present": banner.present,
                        "dismissed": !banner.present,
                        "source_app": banner.sourceApp,
                        "x": banner.x,
                        "y": banner.y,
                        "w": banner.w,
                        "h": banner.h,
                    ]
                )
            }
        }
        axSnapshotMonitor.onBrowserHostChanged = { [weak self] appName, bundleId, urlHost in
            Task { @MainActor [weak self] in
                guard let self else { return }
                let cleanApp = Self.sanitizeAppLabel(appName)
                let dedupe = "ws:\(bundleId):0:\(urlHost):\(self.workspaceSpaceEpoch)"
                guard dedupe != self.lastWorkspaceDedupeKey else { return }
                self.lastWorkspaceDedupeKey = dedupe
                self.emitOSReactiveEvent(
                    source: "os:workspace",
                    kind: "ui_change",
                    priority: 75,
                    dedupeKey: dedupe,
                    payload: [
                        "bundle_id": bundleId,
                        "app_name": cleanApp,
                        "denylisted": false,
                        "url_host": urlHost,
                    ]
                )
            }
        }

        if workspaceLaunchObserver == nil {
            workspaceLaunchObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.didLaunchApplicationNotification,
                object: nil,
                queue: .main
            ) { [weak self] notification in
                let app = notification.userInfo?[NSWorkspace.applicationUserInfoKey] as? NSRunningApplication
                if let bundleId = app?.bundleIdentifier,
                   InputInjector.denylistedBundleIds.contains(bundleId)
                {
                    captureEngine.setEmissionSuppressed(true)
                    captureEngine.stopBurst()
                    Task { @MainActor [weak self] in
                        self?.refreshFilterAndReleaseSuppression()
                    }
                }
            }
        }
        if workspaceActivateObserver == nil {
            workspaceActivateObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.didActivateApplicationNotification,
                object: nil,
                queue: .main
            ) { [weak self] notification in
                let app = (notification.userInfo?[NSWorkspace.applicationUserInfoKey] as? NSRunningApplication)
                    ?? NSWorkspace.shared.frontmostApplication
                let isDenylisted = app?.bundleIdentifier.map {
                    InputInjector.denylistedBundleIds.contains($0)
                } ?? false
                if isDenylisted {
                    captureEngine.setEmissionSuppressed(true)
                    captureEngine.stopBurst()
                }
                Task { @MainActor [weak self] in
                    guard let self else { return }
                    if isDenylisted {
                        self.refreshFilterAndReleaseSuppression()
                    }
                    self.scheduleWorkspaceLifecycleEvent(spaceChanged: false)
                }
            }
        }
        if workspaceSpaceObserver == nil {
            workspaceSpaceObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.activeSpaceDidChangeNotification,
                object: nil,
                queue: .main
            ) { [weak self] _ in
                // Suppress frame emission synchronously before refreshing SCContentFilter
                // so a password vault unlocked on the newly active Space can never leak.
                captureEngine.setEmissionSuppressed(true)
                captureEngine.invalidateCachedCaptureTarget()
                Task { @MainActor [weak self] in
                    guard let self else { return }
                    self.workspaceSpaceEpoch &+= 1
                    self.refreshFilterAndReleaseSuppression(requestImmediateFrameOnRelease: true)
                    self.scheduleWorkspaceLifecycleEvent(spaceChanged: true)
                }
            }
        }
        if workspaceWakeObserver == nil {
            workspaceWakeObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.didWakeNotification,
                object: nil,
                queue: .main
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.handleWakeOrScreenUnlock()
                }
            }
        }
        if workspaceScreensWakeObserver == nil {
            workspaceScreensWakeObserver = NSWorkspace.shared.notificationCenter.addObserver(
                forName: NSWorkspace.screensDidWakeNotification,
                object: nil,
                queue: .main
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.handleWakeOrScreenUnlock()
                }
            }
        }
        if screenUnlockObserver == nil {
            screenUnlockObserver = DistributedNotificationCenter.default().addObserver(
                forName: Notification.Name("com.apple.screenIsUnlocked"),
                object: nil,
                queue: .main
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.handleWakeOrScreenUnlock()
                }
            }
        }
        audioEngine.onAudioLevel = { [weak self] level in
            Task { @MainActor [weak self] in
                guard let self else { return }
                if self.hudPanel?.isVisible == true {
                    self.hudPanel?.setAudioLevel(level)
                }
            }
        }
        audioEngine.onError = { [weak self] error in
            Task { @MainActor [weak self] in
                guard let self else { return }
                if !self.audioEngine.isEngineRunning {
                    self.audioStarted = false
                }
                self.pushHudJSON([
                    "type": "audio_error",
                    "error": error.localizedDescription,
                ])
            }
        }
        audioEngine.onPlaybackDegraded = { [weak self] notice in
            Task { @MainActor [weak self] in
                self?.pushHudJSON([
                    "type": "audio_error",
                    "error": notice,
                ])
            }
        }

        if screenObserver == nil {
            screenObserver = NotificationCenter.default.addObserver(
                forName: NSApplication.didChangeScreenParametersNotification,
                object: nil,
                queue: .main
            ) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.handleScreenParametersChanged()
                }
            }
        }

        // Start SafetyMonitor immediately so Carbon hotkeys and Secure Input / Screen Lock polling work.
        safetyStarted = true
        safetyMonitor.start()
        pushToTalkController.onPressStart = { [weak self] in
            guard let self else { return }
            self.pttPressGeneration &+= 1
            self.pttReleasedBeforeCaptureStarted = false
            self.pttReleaseWorkItem?.cancel()
            self.pttReleaseWorkItem = nil
            self.hasAutoStartedVoice = true
            self.enableVoiceListening(fromPTT: true, userInitiated: true)
        }
        pushToTalkController.onPressEnd = { [weak self] in
            guard let self else { return }
            self.pttPressGeneration &+= 1
            let releaseGen = self.pttPressGeneration
            self.pttReleaseWorkItem?.cancel()
            self.pttReleaseWorkItem = nil

            // Premature PTT release while cold mic start is still initializing:
            // notify the user instead of silently dropping speech.
            if self.isStartingMic
                || (self.voiceUnmuteInitiatedByPTT && !(self.audioStarted && self.audioEngine.isCaptureRunning))
            {
                self.pttReleasedBeforeCaptureStarted = true
                self.voiceUnmuteInitiatedByPTT = false
                self.clearPendingVoiceStart()
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.screenCaptureEngine.stopBurst()
                self.dispatchMicState(muted: true, starting: false)
                self.hudPanel?.showBriefNotice(
                    "Mic was still starting — hold slightly longer",
                    durationSeconds: 2.5
                )
                self.scheduleMuteHardwareReleaseTimer()
                self.updateStatusBar()
                return
            }

            // Wait until the next CoreAudio tap buffer arrives (capped at 120 ms) before
            // calling forceCommit() so PTT release does not truncate the user's final word.
            let localSTT = self.localSpeechFastpath
            self.audioEngine.flushNextTapBuffer(maxWaitMs: 120) { [weak self] in
                Task { @MainActor [weak self] in
                    guard let self,
                          self.pttPressGeneration == releaseGen,
                          !self.pushToTalkController.isPressed
                    else {
                        return
                    }
                    localSTT.forceCommit()
                }
            }

            let work = DispatchWorkItem { [weak self] in
                Task { @MainActor [weak self] in
                    guard let self, !self.pushToTalkController.isPressed else { return }
                    self.pttReleaseWorkItem = nil
                    self.voiceUnmuteInitiatedByPTT = false
                    self.clearPendingVoiceStart()
                    self.isVoiceMuted = true
                    self.audioEngine.setMuted(true)
                    self.syncLocalSpeechListening()
                    self.screenCaptureEngine.stopBurst()
                    self.hostClient?.sendMicToggle(muted: true)
                    self.dispatchMicState(muted: true, starting: false)
                    self.scheduleMuteHardwareReleaseTimer()
                    self.updateStatusBar()
                }
            }
            self.pttReleaseWorkItem = work
            DispatchQueue.main.asyncAfter(
                deadline: .now() + Self.pttReleaseTailDelaySeconds,
                execute: work
            )
        }
        pushToTalkController.start()
        syncPushToTalkShortcutWithSafetyMonitor()
        if permissionsManager.screenRecording == .granted {
            startScreenCapture()
        }
        // AudioEngine starts lazily when the user unmutes/uses voice so
        // launching ADK Computer Use never grabs Bluetooth/CoreAudio hardware early.
    }

    private func wireServerSubsystems(overlay: OverlayManager, hud: HudPanel, client: HostClient) {
        overlay.onHitRectsChanged = { [weak self] in
            self?.refreshCachedUIState()
        }
        overlay.onAnnotationsCleared = { [weak self] ids in
            self?.hostClient?.sendOverlayClear(ids: ids)
        }
        overlay.onDismissOverlay = { [weak self] ids in
            self?.hostClient?.sendOverlayClear(ids: ids)
        }

        // HudPanel
        hud.onReady = { [weak self, weak hud, weak client] in
            guard let self, let hud else { return }
            let snapshot = self.permissionsManager.snapshot
            hud.dispatchEvent([
                "type": "permissions",
                "screen_recording": snapshot.screenRecording.rawValue,
                "accessibility": snapshot.accessibility.rawValue,
                "microphone": snapshot.microphone.rawValue,
                "shortcut_configured": snapshot.shortcutConfigured,
                "current_step": snapshot.currentStep.rawValue,
            ])
            if let conn = client?.connectionState {
                hud.dispatchEvent([
                    "type": "connection_state",
                    "state": conn.wireState,
                    "status": conn.label,
                    "reconnecting": conn.isReconnecting,
                ])
            }
            self.pushHostCapabilities()
            hud.dispatchMicState(muted: self.isVoiceMuted, starting: self.isStartingMic)
            client?.sendHudReady()
            self.refreshCachedUIState()
        }
        hud.onComposerFocusChanged = { [weak self] focused in
            guard let self else { return }
            self.cachedUIState.setComposerFocused(focused)
            self.safetyMonitor.setComposerFocused(focused)
            if focused && !self.isSessionActive {
                self.hostClient?.sendComposerFocus()
            }
        }
        hud.onComposerText = { [weak self] text in
            guard let self else { return }
            BackgroundAXExecutor.clearBackgroundTargetPid()
            self.safetyMonitor.resetToActive()
            self.safetyMonitor.noteUserCommandSubmitted()
            if self.screenCaptureEngine.isStoppedByUser && self.permissionsManager.screenRecording == .granted {
                self.startScreenCapture(userInitiated: true)
            }
            self.hostClient?.sendUserText(text)
        }
        hud.onConfirmRespond = { [weak self] confirmId, approved, physical in
            self?.hostClient?.sendConfirmResponse(
                confirmId: confirmId,
                approved: approved,
                physical: physical
            )
        }
        hud.onReviewCancel = { [weak self] actionId in
            self?.hostClient?.sendReviewCancel(actionId: actionId)
        }
        hud.onReviewSkip = { [weak self] actionId, physical in
            self?.hostClient?.sendReviewSkip(actionId: actionId, physical: physical)
        }
        hud.onActionRequested = { [weak self] action in
            guard let self else { return }
            switch action {
            case "start":
                if self.screenCaptureEngine.isStoppedByUser && self.permissionsManager.screenRecording == .granted {
                    self.startScreenCapture(userInitiated: true)
                }
                self.hostClient?.sendSessionStart()
            case "stop":
                BackgroundAXExecutor.clearBackgroundTargetPid()
                self.hostClient?.sendEmergencyStop()
                self.hostClient?.sendSessionStop()
                self.hasAutoStartedVoice = true
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.clearPendingVoiceStart()
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.localSpeechFastpath.reset()
                self.releaseMicCaptureImmediately(forceHardwareRelease: true)
                self.screenCaptureEngine.stopBurst()
                self.audioEngine.flush()
                self.dispatchMicState(muted: true, starting: false)
                self.updateStatusBar()
            case "mic_on", "unmute":
                self.hasAutoStartedVoice = true
                self.enableVoiceListening(userInitiated: true)
            case "mic_off", "mute":
                self.hasAutoStartedVoice = true
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.clearPendingVoiceStart()
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.releaseMicCaptureImmediately()
                self.screenCaptureEngine.stopBurst()
                self.hostClient?.sendMicToggle(muted: true)
                self.dispatchMicState(muted: true, starting: false)
                self.updateStatusBar()
            case "minimize":
                self.userMinimizedHud = true
                self.hideActiveHud()
            case "openPermissions":
                self.openPermissions(nil)
            case "openSettings":
                self.openSettings(nil)
            case "openPairing":
                if self.options.isStandaloneLocalMode {
                    self.openSettings(nil)
                } else {
                    self.hostClient?.startPairingFlow()
                }
            case "requestStop":
                self.hostClient?.sendEmergencyStop()
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.clearPendingVoiceStart()
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.localSpeechFastpath.reset()
                self.releaseMicCaptureImmediately(forceHardwareRelease: true)
                self.screenCaptureEngine.setActingBurst(false)
                self.screenCaptureEngine.stopBurst()
                self.serverMode = "idle"
                self.serverSoftYieldActive = false
                self.serverWakeAwake = false
                self.audioEngine.flush()
                self.dispatchMicState(muted: true, starting: false)
                self.updateStatusBar()
            case "resume":
                self.safetyMonitor.resetToActive()
            default:
                break
            }
        }
        hud.onDismissOverlay = { [weak self] ids in
            self?.hostClient?.sendOverlayClear(ids: ids)
        }
        hud.onVisibilityChanged = { [weak self] _ in
            self?.updateStatusBar()
            self?.refreshCachedUIState()
        }
        hud.onFrameChanged = { [weak self] in
            self?.refreshCachedUIState()
        }
        hud.onSafetyGateChanged = { [weak self] active in
            self?.safetyMonitor.setSafetyGateActive(active)
        }
        hud.onSessionShortcut = { [weak self] in
            self?.pushHudJSON(["type": "session_shortcut", "key": "cmd+d"])
        }
        hud.onToggleWindowMode = { [weak self] in
            self?.toggleHudDisplayMode(nil)
        }
        hud.onDisplayModeChanged = { [weak self] mode in
            guard let self else { return }
            self.hudDisplayMode = mode
            HudDisplayModeStore.save(mode)
            self.updateStatusBar()
            self.refreshCachedUIState()
        }

        // HostClient
        client.onConnectionStateChanged = { [weak self, weak client] state in
            guard let self else { return }
            self.dispatchHudEvent([
                "type": "connection_state",
                "state": state.wireState,
                "status": state.label,
                "reconnecting": state.isReconnecting,
            ])
            switch state {
            case .connected:
                client?.sendPermissions(self.permissionsManager.snapshot)
                client?.sendSafetyStatus(self.safetyMonitor.currentStatus)
                if let pendingMode = self.pendingListeningModeSync {
                    self.syncListeningModeToServerIfConnected(pendingMode)
                }
                self.lastWorkspaceDedupeKey = nil
                self.emitUserActivityEvent(self.safetyMonitor.currentUserActivitySnapshot())
                self.scheduleWorkspaceLifecycleEvent(spaceChanged: false)
                self.screenCaptureEngine.requestImmediateFrame()
                self.pushHostCapabilities()
                self.syncAXSnapshotMonitor()
                self.axSnapshotMonitor.resetDigestAndRefresh()
                self.maybeAutoStartVoice()
            case .disconnected, .reconnecting:
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.voiceUnmuteInitiatedByPTT = false
                if self.pushToTalkController.isEnabled && !self.pushToTalkController.isPressed {
                    client?.resetDesiredMicMuted()
                }
                self.clearPendingVoiceStart()
                self.isSessionActive = false
                self.isVoiceMuted = true
                self.audioEngine.setMuted(true)
                self.syncLocalSpeechListening()
                self.localSpeechFastpath.reset()
                self.releaseMicCaptureImmediately()
                self.screenCaptureEngine.setActingBurst(false)
                self.screenCaptureEngine.stopBurst()
                self.syncAXSnapshotMonitor()
                self.serverMode = "idle"
                self.serverSoftYieldActive = false
                self.serverWakeAwake = false
                self.dispatchMicState(muted: true, starting: false)
                self.updateStatusBar()
            case .pairing, .connecting, .authenticating:
                break
            }
        }
        client.onOverlayMessage = { [weak self] jsonStr in
            self?.overlayManager?.sendOverlayEvent(jsonString: jsonStr)
        }
        client.onSoftYieldActiveChanged = { [weak self] active in
            guard let self else { return }
            if self.serverSoftYieldActive != active {
                self.serverSoftYieldActive = active
                self.updateStatusBar()
            }
        }
        client.onServerModeChanged = { [weak self] mode in
            guard let self else { return }
            self.serverMode = mode
            self.screenCaptureEngine.setActingBurst(mode == "acting")
            self.updateStatusBar()
        }
        client.onHudMessage = { [weak self] jsonStr in
            guard let self else { return }
            self.inspectHudStateMessage(jsonStr)
            self.hudPanel?.dispatchEvent(jsonString: jsonStr)
        }
        client.onServerError = { [weak self] _ in
            guard let self else { return }
            guard self.voiceLifecycle.handleSessionStartFailed() else { return }
            self.pttReleaseWorkItem?.cancel()
            self.pttReleaseWorkItem = nil
            self.pendingVoiceStartTimeoutWorkItem?.cancel()
            self.pendingVoiceStartTimeoutWorkItem = nil
            self.pendingVoiceStartUserInitiated = false
            self.voiceUnmuteInitiatedByPTT = false
            self.hostClient?.resetDesiredMicMuted()
            self.audioEngine.setMuted(true)
            self.syncLocalSpeechListening()
            self.releaseMicCaptureImmediately()
            self.screenCaptureEngine.stopBurst()
            self.dispatchMicState(muted: true, starting: false)
            self.updateStatusBar()
        }
        client.onSessionActiveChanged = { [weak self] active in
            guard let self else { return }
            let wasActive = self.isSessionActive
            let transition = self.voiceLifecycle.handleSessionActiveChanged(active: active)
            switch transition {
            case .clearPendingVoiceStart:
                self.clearPendingVoiceStart()
                if !wasActive && !self.isVoiceMuted && !self.hasShownFirstVoiceLiveNotice {
                    self.hasShownFirstVoiceLiveNotice = true
                    self.hudPanel?.showBriefNotice(
                        "Listening. Say what you want to do.",
                        durationSeconds: 3.0
                    )
                }
            case .muteAndReleaseMic:
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.voiceUnmuteInitiatedByPTT = false
                self.hostClient?.resetDesiredMicMuted()
                self.audioEngine.setMuted(true)
                self.releaseMicCaptureImmediately()
                self.screenCaptureEngine.setActingBurst(false)
                self.serverMode = "idle"
                self.serverWakeAwake = false
                self.dispatchMicState(muted: true, starting: false)
            case .none:
                if !active {
                    self.screenCaptureEngine.setActingBurst(false)
                    self.serverMode = "idle"
                    self.serverWakeAwake = false
                }
            }
            self.safetyMonitor.setSessionActive(active)
            self.syncLocalSpeechListening()
            self.updateStatusBar()
        }
        client.onMicStateChanged = { [weak self] muted in
            guard let self else { return false }
            if !muted {
                // Only guard against reopening the mic when the unmute came from
                // Push-to-Talk and the user already released the key (leaving HUD
                // mic button and menu "Start listening" working normally).
                if self.voiceUnmuteInitiatedByPTT && self.pushToTalkController.isEnabled && !self.pushToTalkController.isPressed {
                    self.clearPendingVoiceStart()
                    if self.pttReleaseWorkItem == nil {
                        self.voiceUnmuteInitiatedByPTT = false
                        self.isVoiceMuted = true
                        self.audioEngine.setMuted(true)
                        self.syncLocalSpeechListening()
                        self.hostClient?.sendMicToggle(muted: true)
                        self.dispatchMicState(muted: true, starting: false)
                        self.updateStatusBar()
                    }
                    return false
                }
                self.pttReleaseWorkItem?.cancel()
                self.pttReleaseWorkItem = nil
                self.cancelMuteHardwareReleaseTimer()
            }

            let action = self.voiceLifecycle.handleMicStateChanged(muted: muted)
            switch action {
            case .ignoreWhilePendingStart:
                return false
            case .applyUnmute(let shouldClearPending):
                if shouldClearPending {
                    self.clearPendingVoiceStart()
                }
                if (!self.audioStarted || !self.audioEngine.isCaptureRunning),
                   self.permissionsManager.microphone == .granted
                {
                    self.dispatchMicState(muted: true, starting: true, label: "Starting mic...")
                    self.startAudioEngineAsync(
                        onSuccess: { [weak self] in
                            guard let self else { return }
                            guard !self.isVoiceMuted else {
                                self.dispatchMicState(muted: true, starting: false)
                                return
                            }
                            self.isVoiceMuted = false
                            self.audioEngine.setMuted(false)
                            self.syncLocalSpeechListening()
                            self.dispatchMicState(muted: false, starting: false)
                            self.updateStatusBar()
                        },
                        onFailure: { [weak self] in
                            guard let self else { return }
                            self.isVoiceMuted = true
                            self.audioEngine.setMuted(true)
                            self.syncLocalSpeechListening()
                            self.hostClient?.sendMicToggle(muted: true)
                            self.dispatchMicState(muted: true, starting: false)
                            self.updateStatusBar()
                        }
                    )
                    // Defer forwarding muted == false to the HUD until capture actually starts.
                    return false
                }
                self.audioEngine.setMuted(false)
                self.syncLocalSpeechListening()
                self.dispatchMicState(muted: false, starting: false)
                self.updateStatusBar()
                return true
            case .applyMute:
                self.voiceUnmuteInitiatedByPTT = false
                self.audioEngine.setMuted(true)
                self.scheduleMuteHardwareReleaseTimer()
                self.syncLocalSpeechListening()
                self.dispatchMicState(muted: true, starting: false)
                self.updateStatusBar()
                return true
            }
        }
        client.onIncomingAudioPCM = { [weak self] pcmData in
            guard let self, self.voiceOutputEnabled else { return }
            if !self.audioStarted || !self.audioEngine.isEngineRunning {
                self.ensureAudioPlaybackStarted()
            }
            self.audioEngine.enqueuePlayback(pcm24kS16LE: pcmData)
        }
        client.onAudioFlushRequested = { [weak self] in
            self?.audioEngine.flush()
        }
        client.onExecuteAction = { [weak self] action in
            guard let self else {
                return ActionExecutionOutcome(ok: false, error: "App shutting down.", latencyMs: 0, postPhash: "")
            }
            self.activeActionCount += 1
            self.updateStatusBar()
            defer {
                self.activeActionCount = max(0, self.activeActionCount - 1)
                self.updateStatusBar()
            }
            return await self.executeAction(action)
        }
        client.onCaptureCropPHash = { [weak self] normX, normY, displayId in
            guard let self else { return "" }
            let did = displayId.map { CGDirectDisplayID($0) }
            return (try? await self.screenCaptureEngine.captureCropDHash(
                normalizedX: normX,
                normalizedY: normY,
                displayId: did,
                sizePx: 128
            )) ?? ""
        }
        client.onLocateText = { [weak self] query, displayId in
            guard let self else { return nil }
            let engine = self.screenCaptureEngine
            let explicitDisplayID = displayId.map { CGDirectDisplayID($0) }
            return await Task.detached(priority: .userInitiated) {
                let targetDisplayID = explicitDisplayID ?? engine.currentDisplayID
                // Tier 0.5: Fast foreground-window AX control lookup (<20 ms).
                // Finds icon-only buttons ("Mute", "Close", "Settings", "Share")
                // via AXDescription/AXTitle that Vision OCR cannot read.
                let axResult = AXControlScanner.locateControl(
                    query: query,
                    displayId: targetDisplayID,
                    captureRegion: engine.activeCaptureRegion
                )
                if let axResult, axResult.found {
                    return axResult
                }

                // Tier 1: Fall through to on-device Vision OCR text snapping.
                guard let image = try? await engine.latestImageOrCapture(displayId: explicitDisplayID) else {
                    return axResult
                }
                if let ocrResult = TextSnapper.locateText(query, in: image) {
                    return ocrResult
                }
                return axResult
            }.value
        }
        client.onSettingsReceived = { [weak self, weak client] settings in
            guard let self else { return }
            if let raw = settings["pointer_tolerance"] as? String,
               let tolerance = PointerTolerance(rawValue: raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased())
            {
                self.safetyMonitor.pointerTolerance = tolerance
            }
            if let rawFocus = settings["keep_focus"] as? String,
               let mode = KeepFocusMode(rawValue: rawFocus.trimmingCharacters(in: .whitespacesAndNewlines).lowercased())
            {
                self.hudPanel?.keepFocusMode = mode
            }
            if let rawSpeed = settings["action_speed"] as? String,
               let speed = ActionSpeed(rawValue: rawSpeed.trimmingCharacters(in: .whitespacesAndNewlines).lowercased())
            {
                self.actionSpeedUpdateSeq &+= 1
                self.currentActionSpeed = speed
                self.confirmedActionSpeed = speed
                client?.defaultActionSpeed = speed
                self.updateStatusBar()
            }
            if let rawShortcut = settings["shortcut"] as? String {
                self.safetyMonitor.updateGlobalShortcut(from: rawShortcut)
            }
            if let voiceOutput = settings["voice_output"] as? Bool {
                self.voiceOutputEnabled = voiceOutput
                self.audioEngine.setPlaybackEnabled(voiceOutput)
            }
            if let pushToTalk = settings["push_to_talk"] as? Bool {
                let previousServerValue = self.lastServerPushToTalkSetting
                self.lastServerPushToTalkSetting = pushToTalk
                let hasConflictingPendingMode = self.pendingListeningModeSync.map { $0.serverPushToTalk != pushToTalk } ?? false
                let shouldApply = !hasConflictingPendingMode
                    && (!PushToTalkController.hasEnvironmentOverride
                        || (previousServerValue != nil && previousServerValue != pushToTalk))
                if shouldApply {
                    self.applyPushToTalkEnabled(pushToTalk)
                }
            }
            if let backgroundAX = settings["background_ax"] as? Bool {
                let previousServerValue = self.lastServerBackgroundAXSetting
                self.lastServerBackgroundAXSetting = backgroundAX
                let shouldApply = !BackgroundAXExecutor.hasEnvironmentOverride
                    || (previousServerValue != nil && previousServerValue != backgroundAX)
                if shouldApply {
                    BackgroundAXExecutor.setEnabled(backgroundAX, persist: true)
                }
            }
            if let demoObserve = settings["demo_observe"] as? Bool {
                self.demoObserveEnabled = demoObserve
            }
        }
        client.onListeningModeUpdated = { [weak self] listeningSettings in
            guard let self else { return }
            self.localSpeechFastpath.setWakeWord(listeningSettings.wakeWord)
            if self.pendingListeningModeSync == nil {
                self.permissionsManager.syncListeningMode(
                    voiceActivation: listeningSettings.voiceActivation,
                    pushToTalk: listeningSettings.pushToTalk
                )
            }
            self.updateStatusBar()
        }
        client.onRequestFrame = { [weak self] in
            guard let self else { return }
            self.screenCaptureEngine.requestImmediateFrame()
            self.axSnapshotMonitor.resetDigestAndRefresh(immediate: true)
        }
        client.onResumeRequested = { [weak self] in
            self?.safetyMonitor.resetToActive()
        }
        let injector = inputInjector
        client.onQueryFocusedAXInfo = {
            injector.inspectFrontmostSummary()
        }
    }

    private func handleScreenParametersChanged() {
        if activeActionCount > 0 || isAnySafetyGateActive {
            hostClient?.sendEmergencyStop()
            pttReleaseWorkItem?.cancel()
            pttReleaseWorkItem = nil
            clearPendingVoiceStart()
            isVoiceMuted = true
            audioEngine.setMuted(true)
            syncLocalSpeechListening()
            localSpeechFastpath.reset()
            releaseMicCaptureImmediately(forceHardwareRelease: true)
            audioEngine.flush()
            dispatchMicState(muted: true, starting: false)
            pushHudJSON([
                "type": "emergency_stop",
                "reason": "Display geometry changed",
            ])
            updateStatusBar()
        }

        let activeID = screenCaptureEngine.currentDisplayID
        let activeDisplayStillExists = DisplayGeometry.screen(for: activeID) != nil
        overlayManager?.targetDisplayID = activeDisplayStillExists ? activeID : CGMainDisplayID()
        hudPanel?.handleScreenParametersChanged()
        refreshCachedUIState()
        pushHostCapabilities()
        axSnapshotMonitor.scheduleRefresh(fromScreenChange: false)

        if permissionsManager.screenRecording == .granted, (!captureStarted || !activeDisplayStillExists) {
            captureStarted = false
            captureRestartAttempts = 0
            startScreenCapture()
        }
    }

    private func handleWakeOrScreenUnlock() {
        pushToTalkController.forceRelease()
        captureRestartAttempts = 0
        guard permissionsManager.screenRecording == .granted else { return }
        if !captureStarted {
            scheduleScreenCaptureRestart(delay: 0.75)
        } else {
            screenCaptureEngine.invalidateCachedCaptureTarget()
            screenCaptureEngine.requestImmediateFrame()
        }
    }

    // MARK: - Unified OS Reactive Event Dispatch

    private func emitOSReactiveEvent(
        source: String,
        kind: String,
        priority: Int,
        dedupeKey: String,
        payload: [String: Any],
        allowWhenLocked: Bool = false
    ) {
        guard case .connected = hostClient?.connectionState else { return }
        if safetyMonitor.isScreenLocked && !allowWhenLocked {
            return
        }
        hostClient?.sendOSReactiveEvent(
            source: source,
            kind: kind,
            priority: priority,
            dedupeKey: dedupeKey,
            payload: payload
        )
    }

    private func emitUserActivityEvent(_ activity: UserActivitySnapshot) {
        let key = "idle:\(activity.userActive ? 1 : 0):\(activity.pointerOnly ? 1 : 0):\(activity.composerFocused ? 1 : 0):\(activity.secureInput ? 1 : 0):\(activity.screenLocked ? 1 : 0)"
        var payload: [String: Any] = [
            "user_active": activity.userActive,
            "idle_ms": activity.idleMs,
            "composer_focused": activity.composerFocused,
            "secure_input": activity.secureInput,
            "screen_locked": activity.screenLocked,
        ]
        if activity.userActive && activity.pointerOnly {
            payload["reason"] = "mouse_move"
        }
        emitOSReactiveEvent(
            source: "os:user_idle",
            kind: "opportunity",
            priority: 40,
            dedupeKey: key,
            payload: payload,
            allowWhenLocked: true
        )
    }

    private nonisolated static let demoClickAXTimeoutSeconds: Float = 0.04

    private nonisolated static func isSensitiveDemoClickText(_ raw: String?) -> Bool {
        guard let raw, !raw.isEmpty else { return false }
        let low = raw.lowercased()
        let substrings = [
            "password", "passwd", "passcode", "passphrase", "one-time",
            "verification code", "recovery key", "credit card", "card number",
            "cardnumber", "api key", "apikey", "private key",
        ]
        if substrings.contains(where: { low.contains($0) }) {
            return true
        }
        let tokens = low.split { !($0.isASCII && ($0.isLetter || $0.isNumber)) }
        let sensitiveTokens: Set<Substring> = [
            "secret", "secrets", "cvv", "cvc", "ssn", "2fa", "otp", "totp", "pin", "mfa",
        ]
        return tokens.contains { sensitiveTokens.contains($0) }
    }

    private nonisolated static func copyDemoClickString(_ element: AXUIElement, _ attr: CFString) -> String? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, attr, &value) == .success,
              let str = value as? String
        else {
            return nil
        }
        let trimmed = str.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    /// Inspects ONLY the single clicked AXUIElement with a 0.04s element-scoped
    /// timeout (never calling AXUIElementSetMessagingTimeout on SystemWide) and
    /// emits a sanitized `os:user_click_target` event when `demo_observe` is on.
    private func maybeEmitDemoClickTarget(at cgPoint: CGPoint, timestamp: TimeInterval) {
        guard demoObserveEnabled,
              case .connected = hostClient?.connectionState,
              !safetyMonitor.isSecureInputEnabled,
              !safetyMonitor.isScreenLocked,
              !cachedUIState.isBlockedTargetPoint(cgPoint)
        else {
            return
        }
        let selfPid = ProcessInfo.processInfo.processIdentifier
        if let frontApp = NSWorkspace.shared.frontmostApplication {
            if frontApp.processIdentifier == selfPid {
                return
            }
            if let bid = frontApp.bundleIdentifier, InputInjector.denylistedBundleIds.contains(bid) {
                return
            }
        }
        guard let norm = DisplayGeometry.cgPointToNormalized1000(
            cgPoint,
            displayID: screenCaptureEngine.currentDisplayID,
            captureRegion: screenCaptureEngine.activeCaptureRegion
        ) else {
            return
        }

        DispatchQueue.global(qos: .utility).async { [weak self] in
            guard let pid = AXControlScanner.resolveTopmostWindowPid(at: cgPoint),
                  pid > 0,
                  pid != selfPid
            else {
                return
            }
            let targetApp = NSRunningApplication(processIdentifier: pid)
            let bundleId = targetApp?.bundleIdentifier
            if let bundleId, InputInjector.denylistedBundleIds.contains(bundleId) {
                return
            }

            let appElement = AXUIElementCreateApplication(pid)
            guard AXUIElementSetMessagingTimeout(appElement, Self.demoClickAXTimeoutSeconds) == .success else {
                return
            }
            var elementRef: AXUIElement?
            guard AXUIElementCopyElementAtPosition(
                appElement,
                Float(cgPoint.x),
                Float(cgPoint.y),
                &elementRef
            ) == .success,
                  let element = elementRef
            else {
                return
            }
            guard AXUIElementSetMessagingTimeout(element, Self.demoClickAXTimeoutSeconds) == .success else {
                return
            }

            let role = Self.copyDemoClickString(element, kAXRoleAttribute as CFString) ?? ""
            let subrole = Self.copyDemoClickString(element, kAXSubroleAttribute as CFString) ?? ""
            let lowRole = role.lowercased()
            let lowSubrole = subrole.lowercased()
            if role == "AXSecureTextField" || subrole == "AXSecureTextField"
                || lowRole.contains("secure") || lowRole.contains("password")
                || lowSubrole.contains("secure") || lowSubrole.contains("password")
            {
                return
            }

            let label = Self.copyDemoClickString(element, kAXTitleAttribute as CFString)
                ?? Self.copyDemoClickString(element, kAXDescriptionAttribute as CFString)
                ?? Self.copyDemoClickString(element, kAXHelpAttribute as CFString)
                ?? ""
            if Self.isSensitiveDemoClickText(role) || Self.isSensitiveDemoClickText(label) {
                return
            }

            var windowTitle = ""
            var winRef: CFTypeRef?
            if AXUIElementCopyAttributeValue(element, kAXWindowAttribute as CFString, &winRef) == .success,
               let rawWin = winRef,
               CFGetTypeID(rawWin) == AXUIElementGetTypeID()
            {
                let winEl = unsafeBitCast(rawWin, to: AXUIElement.self)
                if AXUIElementSetMessagingTimeout(winEl, Self.demoClickAXTimeoutSeconds) == .success {
                    windowTitle = Self.copyDemoClickString(winEl, kAXTitleAttribute as CFString) ?? ""
                }
            }
            if Self.isSensitiveDemoClickText(windowTitle) {
                return
            }

            let appName = targetApp?.localizedName ?? ""
            let summary = AXElementInfo(
                role: role.isEmpty ? nil : role,
                subrole: subrole.isEmpty ? nil : subrole,
                title: label.isEmpty ? nil : label,
                appName: appName.isEmpty ? nil : appName,
                appBundleId: bundleId,
                windowTitle: windowTitle.isEmpty ? nil : windowTitle,
                isSecureField: false
            )
            if InputInjector.denylistedReason(for: summary) != nil {
                return
            }

            var payload: [String: Any] = [
                "x": norm.x,
                "y": norm.y,
            ]
            if !appName.isEmpty {
                payload["app"] = String(appName.prefix(48))
            }
            if !windowTitle.isEmpty {
                payload["window"] = String(windowTitle.prefix(64))
            }
            if !role.isEmpty {
                payload["ax_role"] = String(role.prefix(40))
            }
            if !label.isEmpty {
                payload["target_label"] = String(label.prefix(96))
            }
            let finalPayload = payload
            let dedupeKey = "uct:\(norm.x),\(norm.y):\(Int64(timestamp * 1000))"

            Task { @MainActor [weak self] in
                guard let self,
                      self.demoObserveEnabled,
                      !self.safetyMonitor.isSecureInputEnabled,
                      !self.safetyMonitor.isScreenLocked
                else {
                    return
                }
                self.emitOSReactiveEvent(
                    source: "os:user_click_target",
                    kind: "os:user_click_target",
                    priority: 50,
                    dedupeKey: dedupeKey,
                    payload: finalPayload
                )
            }
        }
    }

    private func scheduleWorkspaceLifecycleEvent(spaceChanged: Bool) {
        workspaceDebounceWorkItem?.cancel()
        let epoch = workspaceSpaceEpoch
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                self?.emitSettledWorkspaceLifecycleEvent(spaceChanged: spaceChanged, spaceEpoch: epoch)
            }
        }
        workspaceDebounceWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.15, execute: work)
    }

    private func emitSettledWorkspaceLifecycleEvent(spaceChanged: Bool, spaceEpoch: UInt64) {
        guard case .connected = hostClient?.connectionState else { return }
        guard !safetyMonitor.isScreenLocked else { return }
        guard let front = NSWorkspace.shared.frontmostApplication,
              !front.isTerminated,
              front.processIdentifier != ProcessInfo.processInfo.processIdentifier
        else {
            return
        }
        let bundleId = front.bundleIdentifier ?? ""
        let appName = Self.sanitizeAppLabel(front.localizedName ?? bundleId)
        let injector = inputInjector
        let isBrowser = AXControlScanner.isBrowserBundleId(bundleId)

        Task.detached(priority: .utility) { [weak self] in
            let isDenylisted: Bool = {
                if InputInjector.denylistedBundleIds.contains(bundleId) {
                    return true
                }
                let summary = injector.inspectFrontmostSummary()
                return InputInjector.denylistedReason(for: summary) != nil
            }()
            let urlHost: String? = (!isDenylisted && isBrowser)
                ? AXControlScanner.readFrontmostBrowserHost()
                : nil

            await MainActor.run { [weak self] in
                guard let self else { return }
                let dedupe = "ws:\(bundleId):\(isDenylisted ? 1 : 0):\(urlHost ?? ""):\(spaceEpoch)"
                guard dedupe != self.lastWorkspaceDedupeKey else { return }
                self.lastWorkspaceDedupeKey = dedupe

                var payload: [String: Any] = [
                    "bundle_id": bundleId,
                    "app_name": appName,
                    "denylisted": isDenylisted,
                    "space_changed": spaceChanged,
                ]
                if let urlHost, !urlHost.isEmpty {
                    payload["url_host"] = urlHost
                }
                self.emitOSReactiveEvent(
                    source: "os:workspace",
                    kind: "ui_change",
                    priority: isDenylisted ? 95 : 75,
                    dedupeKey: dedupe,
                    payload: payload
                )
                if isDenylisted {
                    self.refreshFilterAndReleaseSuppression()
                } else {
                    self.screenCaptureEngine.triggerBurst(duration: ScreenCaptureEngine.defaultBurstDurationSeconds)
                    self.screenCaptureEngine.requestImmediateFrame()
                }
            }
        }
    }

    private static func sanitizeAppLabel(_ raw: String) -> String {
        let scalars = raw.unicodeScalars.filter { scalar in
            let cat = scalar.properties.generalCategory
            return cat != .control && cat != .format
        }
        let cleaned = String(String.UnicodeScalarView(scalars))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        if cleaned.count > 64 {
            return String(cleaned.prefix(64))
        }
        return cleaned
    }

    private func applyPushToTalkEnabled(_ enabled: Bool) {
        let wasEnabled = pushToTalkController.isEnabled
        PushToTalkController.persistEnabled(enabled)
        pushToTalkController.setEnabled(enabled)
        syncPushToTalkShortcutWithSafetyMonitor()
        if !wasEnabled && enabled && !isVoiceMuted && !pushToTalkController.isPressed {
            pttReleaseWorkItem?.cancel()
            pttReleaseWorkItem = nil
            clearPendingVoiceStart()
            isVoiceMuted = true
            audioEngine.setMuted(true)
            syncLocalSpeechListening()
            releaseMicCaptureImmediately()
            screenCaptureEngine.stopBurst()
            hostClient?.sendMicToggle(muted: true)
            dispatchMicState(muted: true, starting: false)
            updateStatusBar()
        }
    }

    private func syncListeningModeToServerIfConnected(_ mode: VoiceListeningMode) {
        guard let client = hostClient else { return }
        guard case .connected = client.connectionState else { return }
        listeningModeSyncTask?.cancel()
        listeningModeSyncTask = Task { @MainActor [weak self, weak client] in
            guard let self, let client else { return }
            let ok = await client.applyListeningMode(mode, wakeWord: nil)
            guard !Task.isCancelled else { return }
            if ok, self.pendingListeningModeSync == mode {
                self.pendingListeningModeSync = nil
            }
        }
    }

    private func syncLocalSpeechListening() {
        let shouldListen = !isVoiceMuted && (isSessionActive || pendingVoiceStart)
        localSpeechFastpath.setListening(shouldListen)
    }

    private func syncAXSnapshotMonitor() {
        let isConnected: Bool
        if case .connected = hostClient?.connectionState {
            isConnected = true
        } else {
            isConnected = false
        }
        let enabled = isConnected && permissionsManager.accessibility == .granted
        if isConnected {
            hostClient?.sendAXStatus(accessibility: "\(permissionsManager.accessibility)", enabled: enabled)
        }
        if isConnected && !enabled {
            fputs("[adk-computer-use-mac] WARNING: Accessibility permission is NOT granted (status=\(permissionsManager.accessibility)) — AX controls scanning disabled (re-toggle Accessibility in System Settings -> Privacy & Security after app rebuild).\n", stderr)
        }
        axSnapshotMonitor.setEnabled(enabled)
    }

    private func scheduleScreenCaptureRestart(delay: TimeInterval? = nil) {
        captureRestartWorkItem?.cancel()
        captureRestartWorkItem = nil
        guard !screenCaptureEngine.isStoppedByUser else {
            return
        }
        guard captureRestartAttempts < Self.maxCaptureRestartAttempts else {
            dispatchHudEvent([
                "type": "capture_error",
                "reason": "restart_exhausted",
                "error": "Screen capture failed to restart after \(Self.maxCaptureRestartAttempts) attempts.",
            ])
            return
        }
        captureRestartAttempts += 1
        let effectiveDelay = delay ?? min(1.0 * pow(2.0, Double(captureRestartAttempts - 1)), 16.0)
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                guard let self,
                      !self.captureStarted,
                      !self.screenCaptureEngine.isStoppedByUser,
                      self.permissionsManager.screenRecording == .granted
                else {
                    return
                }
                self.startScreenCapture()
            }
        }
        captureRestartWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + effectiveDelay, execute: work)
    }

    private func startScreenCapture(userInitiated: Bool = false) {
        guard !captureStarted else { return }
        if !userInitiated && screenCaptureEngine.isStoppedByUser {
            return
        }
        captureRestartWorkItem?.cancel()
        captureRestartWorkItem = nil
        captureStarted = true
        Task { [weak self] in
            guard let self else { return }
            do {
                try await self.screenCaptureEngine.start(userInitiated: userInitiated)
                self.captureRestartAttempts = 0
                self.overlayManager?.targetDisplayID = self.screenCaptureEngine.currentDisplayID
                self.pushHostCapabilities()
                // Never release suppression directly after start(); audit all running
                // denylisted apps across Spaces first before allowing frame emission.
                if self.screenCaptureEngine.isEmissionSuppressed || self.vaultRefreshRestartedForEpisode {
                    self.refreshFilterAndReleaseSuppression(requestImmediateFrameOnRelease: true)
                }
            } catch {
                self.captureStarted = false
                self.pushHostCapabilities()
                if PermissionsManager.isUserStoppedError(error)
                    || (error as? ScreenCaptureError) == .stoppedByUser
                {
                    self.captureRestartAttempts = 0
                    self.updateStatusBar()
                } else if PermissionsManager.isExplicitPermissionError(error) {
                    self.permissionsManager.markScreenRecordingRevoked(
                        reason: "Screen capture failed: \(error.localizedDescription)"
                    )
                    self.dispatchHudEvent([
                        "type": "capture_error",
                        "error": error.localizedDescription,
                    ])
                } else {
                    self.scheduleScreenCaptureRestart()
                }
            }
        }
    }

    private func startAudioEngineAsync(
        onSuccess: @escaping @MainActor () -> Void,
        onFailure: @escaping @MainActor () -> Void
    ) {
        if audioStarted && audioEngine.isCaptureRunning {
            onSuccess()
            return
        }
        // Coalesce concurrent start requests onto any already-running start task instead
        // of canceling it and dropping earlier completion handlers (e.g. `sendMicToggle`).
        pendingAudioStartSuccessCallbacks.append(onSuccess)
        pendingAudioStartFailureCallbacks.append(onFailure)
        guard audioStartTask == nil else {
            return
        }
        audioStartGeneration &+= 1
        let gen = audioStartGeneration
        audioStartTask = Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                try await self.audioEngine.startAsync()
                guard self.audioStartGeneration == gen, !Task.isCancelled else {
                    if self.audioStartTask == nil && !self.audioStarted {
                        self.audioEngine.stopCapture()
                    }
                    return
                }
                self.audioStarted = true
                self.audioStartTask = nil
                let callbacks = self.pendingAudioStartSuccessCallbacks
                self.pendingAudioStartSuccessCallbacks.removeAll()
                self.pendingAudioStartFailureCallbacks.removeAll()
                for cb in callbacks {
                    cb()
                }
            } catch {
                guard self.audioStartGeneration == gen, !Task.isCancelled else { return }
                self.audioStarted = false
                self.audioStartTask = nil
                let callbacks = self.pendingAudioStartFailureCallbacks
                self.pendingAudioStartSuccessCallbacks.removeAll()
                self.pendingAudioStartFailureCallbacks.removeAll()
                self.pushHudJSON([
                    "type": "audio_error",
                    "error": error.localizedDescription,
                ])
                for cb in callbacks {
                    cb()
                }
            }
        }
    }

    private func ensureAudioPlaybackStarted() {
        guard voiceOutputEnabled else { return }
        guard !audioEngine.isEngineRunning else { return }
        guard audioPlaybackStartTask == nil else { return }
        audioPlaybackStartTask = Task { @MainActor [weak self] in
            guard let self else { return }
            defer { self.audioPlaybackStartTask = nil }
            do {
                try await self.audioEngine.startPlaybackOnlyAsync()
            } catch {
                guard !Task.isCancelled else { return }
                self.pushHudJSON([
                    "type": "audio_error",
                    "error": error.localizedDescription,
                ])
            }
        }
    }

    private func refreshCachedUIState() {
        let hudFrame = hudPanel?.currentVisibleCGFrame
        let overlayRects = overlayManager?.currentInteractiveCGRects() ?? []
        var otherFrames: [CGRect] = []
        for window in NSApp.windows {
            guard window.isVisible, !(window is OverlayWindow), !(window is KeyablePanel) else { continue }
            otherFrames.append(DisplayGeometry.appKitRectToCG(window.frame))
        }
        cachedUIState.update(
            hudFrameCG: hudFrame,
            otherWindowFramesCG: otherFrames,
            overlayInteractiveRectsCG: overlayRects,
            composerFocused: isAnyComposerFocused
        )
    }

    private func isCGPointInsideComputerUseUI(_ cgPoint: CGPoint) -> Bool {
        if let hudPanel, hudPanel.isPhysicalHit(at: cgPoint) {
            return true
        }
        return isCGPointInsideNonHudComputerUseUI(cgPoint)
    }

    private func isCGPointInsideNonHudComputerUseUI(_ cgPoint: CGPoint) -> Bool {
        if let overlayManager, overlayManager.containsInteractiveCGPoint(cgPoint) {
            return true
        }
        for window in NSApp.windows {
            guard window.isVisible, !(window is OverlayWindow), !(window is KeyablePanel) else { continue }
            if DisplayGeometry.appKitRectToCG(window.frame).contains(cgPoint) {
                return true
            }
        }
        return false
    }

    /// Parks the unfocused, non-safety-gate HUD (pill or docked window) while a pointer
    /// action targets a point behind it. Refuses targets on active safety cards or other
    /// visible ADK Computer Use windows without parking.
    private func runWithHudAutoPark(
        targets: [CGPoint],
        action: @escaping @Sendable () async throws -> Void
    ) async throws {
        refreshCachedUIState()
        for pt in targets {
            if isCGPointInsideNonHudComputerUseUI(pt) {
                throw InputInjectionError.targetInsideComputerUseWindow
            }
        }
        if let hudPanel {
            if targets.contains(where: { hudPanel.containsCGPoint($0) }) {
                try await hudPanel.parkTemporarily(avoiding: targets) {
                    try await action()
                }
            } else {
                // Force the entire HUD panel into click-through mode during every
                // synthetic pointer action so neither floating captions nor the
                // minimized orb can ever swallow an agent click.
                try await hudPanel.withSyntheticClickThrough {
                    try await action()
                }
            }
        } else {
            try await action()
        }
    }

    // MARK: - Action Execution

    private func executeAction(_ action: ComputerUseAction) async -> ActionExecutionOutcome {
        refreshCachedUIState()
        if action.kind != "wait" && action.kind != "inspect_ax" {
            screenCaptureEngine.triggerBurst(duration: ScreenCaptureEngine.defaultBurstDurationSeconds)
        }
        let injector = inputInjector
        let captureEngine = screenCaptureEngine
        let defaultDisplayID = captureEngine.currentDisplayID
        let preFrameSequence = captureEngine.latestFrameSequence
        let actionTask = Task<ActionExecutionOutcome, Never>.detached(priority: .userInitiated) {
            let startTime = ProcessInfo.processInfo.systemUptime
            func elapsedMs() -> Double {
                (ProcessInfo.processInfo.systemUptime - startTime) * 1000.0
            }

            do {
                let targetDisplay: CGDirectDisplayID = action.displayId.map { CGDirectDisplayID($0) } ?? defaultDisplayID
                let pace = action.pace
                let modifiers = InputInjector.eventFlags(for: action.modifiers)

                func resolvePoint(x: Double?, y: Double?) -> (point: CGPoint, normX: Double, normY: Double)? {
                    guard let x, let y else { return nil }
                    return injector.resolveCGPoint(
                        x: x,
                        y: y,
                        coordScale: action.coordScale,
                        displayId: targetDisplay
                    )
                }

                func computeInlinePostPhash(
                    normX: Double,
                    normY: Double,
                    afterSequence: UInt64? = nil,
                    force: Bool = false
                ) async -> String {
                    if action.skipVisualVerify && !force {
                        return ""
                    }
                    return await captureEngine.waitAndComputePostPhash(
                        afterSequence: afterSequence ?? preFrameSequence,
                        normalizedX: normX,
                        normalizedY: normY,
                        displayId: targetDisplay,
                        sizePx: 128,
                        timeoutMs: 80
                    ) ?? ""
                }

                // Move cursor FIRST, then sample post-move frame sequence and 128 px
                // baseline crop dHash immediately before mouse-down so cursor arrival
                // never produces false-positive visual_change=true on no-op clicks.
                func preparePointerBaseline(
                    for target: (point: CGPoint, normX: Double, normY: Double)
                ) async throws -> (axInfo: AXElementInfo?, preClickSeq: UInt64, prePhash: String) {
                    if BackgroundAXExecutor.isEnabled {
                        let preClickSeq = captureEngine.latestFrameSequence
                        let prePhash: String
                        if action.skipVisualVerify {
                            prePhash = ""
                        } else if let cachedImage = try? await captureEngine.latestImageOrCapture(displayId: targetDisplay) {
                            prePhash = ScreenCaptureEngine.computeCropDHash(
                                from: cachedImage,
                                normalizedX: target.normX,
                                normalizedY: target.normY,
                                sizePx: 128
                            )
                        } else {
                            prePhash = ""
                        }
                        return (nil, preClickSeq, prePhash)
                    }

                    let startLoc = CGEvent(source: nil)?.location
                    let needsMoveWait = startLoc.map {
                        hypot(target.point.x - $0.x, target.point.y - $0.y) >= 1.5
                    } ?? true
                    let movedAXInfo = try await injector.moveCursor(to: target.point, pace: pace)
                    let seqAfterMove = captureEngine.latestFrameSequence
                    if action.skipVisualVerify {
                        return (movedAXInfo, seqAfterMove, "")
                    }
                    if needsMoveWait,
                       let arrivedHash = await captureEngine.waitAndComputePostPhash(
                           afterSequence: seqAfterMove,
                           normalizedX: target.normX,
                           normalizedY: target.normY,
                           displayId: targetDisplay,
                           sizePx: 128,
                           timeoutMs: 45
                       )
                    {
                        return (movedAXInfo, captureEngine.latestFrameSequence, arrivedHash)
                    }
                    let preClickSeq = captureEngine.latestFrameSequence
                    let prePhash: String
                    if let cachedImage = try? await captureEngine.latestImageOrCapture(displayId: targetDisplay) {
                        prePhash = ScreenCaptureEngine.computeCropDHash(
                            from: cachedImage,
                            normalizedX: target.normX,
                            normalizedY: target.normY,
                            sizePx: 128
                        )
                    } else {
                        prePhash = ""
                    }
                    return (movedAXInfo, preClickSeq, prePhash)
                }

                let resolved = resolvePoint(x: action.x, y: action.y)

                // Commit-time anti-stale verification whenever expectedDHash / verify_crop_phash is supplied.
                if let expectedDHash = action.expectedDHash, let resolved {
                    try await injector.verifyTargetNotStale(
                        normalizedX: resolved.normX,
                        normalizedY: resolved.normY,
                        displayId: targetDisplay,
                        expectedDHash: expectedDHash,
                        maxHammingDistance: action.maxDHashDistance ?? InputInjector.defaultMaxDHashDistance
                    )
                }

                switch action.kind {
                case "move", "pre_move":
                    guard let pt = resolved?.point else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    let axInfo = try await injector.moveCursor(to: pt, pace: pace)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "", axInfo: axInfo)

                case "hover":
                    guard let resolved else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    let axInfo = try await injector.moveCursor(to: resolved.point, pace: pace)
                    let postPhash = await computeInlinePostPhash(normX: resolved.normX, normY: resolved.normY)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: postPhash, axInfo: axInfo)

                case "click":
                    guard let resolved else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    var preinspectedAXInfo: AXElementInfo?
                    if modifiers.isEmpty {
                        // Animate pointer before AXPress outside .fast (unless background AX is on)
                        // so balanced/deliberate move visibly while keeping AXPress drift/uncertain guards.
                        if pace != .fast && !BackgroundAXExecutor.isEnabled {
                            _ = try await injector.moveCursor(to: resolved.point, pace: pace)
                        }
                        let axAttempt = try injector.tryFastAXPress(
                            at: resolved.point,
                            normalizedX: resolved.normX,
                            normalizedY: resolved.normY,
                            displayId: targetDisplay
                        )
                        switch axAttempt.outcome {
                        case .pressed:
                            let postPhash = await computeInlinePostPhash(normX: resolved.normX, normY: resolved.normY)
                            return ActionExecutionOutcome(
                                ok: true,
                                error: nil,
                                latencyMs: elapsedMs(),
                                postPhash: postPhash,
                                axInfo: axAttempt.axInfo,
                                axPressStatus: "pressed",
                                axStateChanged: axAttempt.axStateChanged
                            )
                        case .uncertain:
                            // Never fall back to a duplicate CGEvent click on `.uncertain`
                            // (e.g. modal button whose AXPress timed out / returned .cannotComplete).
                            let postPhash = await computeInlinePostPhash(normX: resolved.normX, normY: resolved.normY, force: true)
                            return ActionExecutionOutcome(
                                ok: true,
                                error: nil,
                                latencyMs: elapsedMs(),
                                postPhash: postPhash,
                                axInfo: axAttempt.axInfo,
                                axPressStatus: "uncertain",
                                axStateChanged: axAttempt.axStateChanged
                            )
                        case .drifted:
                            // Never fall back to a stale coordinate click when the control moved;
                            // immediately refresh the AX snapshot so the next retry has fresh bounds.
                            Task { @MainActor [weak self] in
                                self?.axSnapshotMonitor.resetDigestAndRefresh(immediate: true)
                            }
                            return ActionExecutionOutcome(
                                ok: false,
                                error: "target moved; rescan needed",
                                latencyMs: elapsedMs(),
                                postPhash: "",
                                axInfo: axAttempt.axInfo,
                                axPressStatus: "drifted"
                            )
                        case .notEligible:
                            preinspectedAXInfo = axAttempt.axInfo
                        }
                    }
                    let baseline = try await preparePointerBaseline(for: resolved)
                    let axInfo = try await injector.click(
                        at: resolved.point,
                        button: .left,
                        count: 1,
                        modifiers: modifiers,
                        pace: pace,
                        preinspectedAXInfo: baseline.axInfo ?? preinspectedAXInfo
                    )
                    let postPhash = await computeInlinePostPhash(
                        normX: resolved.normX,
                        normY: resolved.normY,
                        afterSequence: baseline.preClickSeq
                    )
                    return ActionExecutionOutcome(
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs(),
                        postPhash: postPhash,
                        axInfo: axInfo,
                        prePhash: baseline.prePhash
                    )

                case "double_click":
                    guard let resolved else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    let baseline = try await preparePointerBaseline(for: resolved)
                    let axInfo = try await injector.click(
                        at: resolved.point,
                        button: .left,
                        count: 2,
                        modifiers: modifiers,
                        pace: pace,
                        preinspectedAXInfo: baseline.axInfo
                    )
                    let postPhash = await computeInlinePostPhash(
                        normX: resolved.normX,
                        normY: resolved.normY,
                        afterSequence: baseline.preClickSeq
                    )
                    return ActionExecutionOutcome(
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs(),
                        postPhash: postPhash,
                        axInfo: axInfo,
                        prePhash: baseline.prePhash
                    )

                case "triple_click":
                    guard let resolved else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    let baseline = try await preparePointerBaseline(for: resolved)
                    let axInfo = try await injector.click(
                        at: resolved.point,
                        button: .left,
                        count: 3,
                        modifiers: modifiers,
                        pace: pace,
                        preinspectedAXInfo: baseline.axInfo
                    )
                    let postPhash = await computeInlinePostPhash(
                        normX: resolved.normX,
                        normY: resolved.normY,
                        afterSequence: baseline.preClickSeq
                    )
                    return ActionExecutionOutcome(
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs(),
                        postPhash: postPhash,
                        axInfo: axInfo,
                        prePhash: baseline.prePhash
                    )

                case "right_click":
                    guard let resolved else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    let baseline = try await preparePointerBaseline(for: resolved)
                    let axInfo = try await injector.click(
                        at: resolved.point,
                        button: .right,
                        count: 1,
                        modifiers: modifiers,
                        pace: pace,
                        preinspectedAXInfo: baseline.axInfo
                    )
                    let postPhash = await computeInlinePostPhash(
                        normX: resolved.normX,
                        normY: resolved.normY,
                        afterSequence: baseline.preClickSeq
                    )
                    return ActionExecutionOutcome(
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs(),
                        postPhash: postPhash,
                        axInfo: axInfo,
                        prePhash: baseline.prePhash
                    )

                case "drag":
                    guard let start = resolved?.point,
                          let endResolved = resolvePoint(x: action.toX, y: action.toY)
                    else {
                        return ActionExecutionOutcome(ok: false, error: "Missing drag start/end coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    // Compare the drop point with itself before and after the drag.
                    var prePhash = ""
                    if !action.skipVisualVerify,
                       let image = try? await captureEngine.latestImageOrCapture(displayId: targetDisplay)
                    {
                        prePhash = ScreenCaptureEngine.computeCropDHash(
                            from: image,
                            normalizedX: endResolved.normX,
                            normalizedY: endResolved.normY,
                            sizePx: 128
                        )
                    }
                    try await injector.drag(from: start, to: endResolved.point, pace: pace)
                    let postPhash = await computeInlinePostPhash(
                        normX: endResolved.normX,
                        normY: endResolved.normY,
                        afterSequence: captureEngine.latestFrameSequence
                    )
                    return ActionExecutionOutcome(
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs(),
                        postPhash: postPhash,
                        prePhash: prePhash
                    )

                case "scroll":
                    try await injector.scroll(
                        at: resolved?.point,
                        deltaX: action.deltaX ?? 0,
                        deltaY: action.deltaY ?? 0,
                        pace: pace
                    )
                    let postPhash: String
                    if let resolved {
                        postPhash = await computeInlinePostPhash(normX: resolved.normX, normY: resolved.normY)
                    } else {
                        postPhash = ""
                    }
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: postPhash)

                case "type", "type_text":
                    guard let text = action.text else {
                        return ActionExecutionOutcome(ok: false, error: "Missing text to type.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    try await injector.typeText(text, pace: pace)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "")

                case "key_combo", "press_key", "hotkey":
                    var comboFlags = modifiers
                    var resolvedKeyCode: CGKeyCode?
                    if let code = action.keyCode {
                        resolvedKeyCode = CGKeyCode(code)
                    } else if let keyName = action.key,
                              let parsed = InputInjector.parseKeyCombo(keyName, additionalModifiers: modifiers)
                    {
                        resolvedKeyCode = parsed.keyCode
                        comboFlags = parsed.modifiers
                    } else if let lastKey = action.modifiers?.last, let code = InputInjector.keyCode(for: lastKey) {
                        resolvedKeyCode = code
                    }
                    guard let keyCode = resolvedKeyCode else {
                        return ActionExecutionOutcome(ok: false, error: "Missing or unrecognized key/key_code.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    try await injector.pressKeyCombo(keyCode: keyCode, modifiers: comboFlags)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "")

                case "open_app":
                    try await injector.openApp(bundleId: action.bundleId, appName: action.appName)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "")

                case "open_url":
                    guard let rawURL = action.url, !rawURL.isEmpty else {
                        return ActionExecutionOutcome(ok: false, error: "Missing url.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    try await injector.openURL(rawURL)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "")

                case "capture_clip":
                    let clip = try await injector.captureClip(
                        mode: action.clipMode,
                        displayId: targetDisplay,
                        region: action.region,
                        durationSeconds: action.durationS
                    )
                    return ActionExecutionOutcome(
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs(),
                        postPhash: "",
                        clipPath: clip.clipPath,
                        clipB64: clip.clipB64
                    )

                case "wait":
                    let waitMs = max(0, min(action.durationMs ?? 500, 10_000))
                    try await Task.sleep(nanoseconds: UInt64(waitMs) * 1_000_000)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "")

                case "wait_for_change":
                    let finalHash = try await AppDelegate.executeWaitForChangeAction(
                        action: action,
                        resolved: resolved,
                        targetDisplay: targetDisplay,
                        preFrameSequence: preFrameSequence,
                        captureEngine: captureEngine,
                        injector: injector
                    )
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: finalHash)

                case "inspect_ax":
                    guard let pt = resolved?.point else {
                        return ActionExecutionOutcome(ok: false, error: "Missing x/y coordinates.", latencyMs: elapsedMs(), postPhash: "")
                    }
                    let axInfo = injector.inspectAXElement(at: pt)
                    return ActionExecutionOutcome(ok: true, error: nil, latencyMs: elapsedMs(), postPhash: "", axInfo: axInfo)

                default:
                    return ActionExecutionOutcome(
                        ok: false,
                        error: "Unsupported action kind: \(action.kind)",
                        latencyMs: elapsedMs(),
                        postPhash: ""
                    )
                }
            } catch {
                return ActionExecutionOutcome(
                    ok: false,
                    error: error.localizedDescription,
                    latencyMs: elapsedMs(),
                    postPhash: ""
                )
            }
        }
        let outcome = await withTaskCancellationHandler {
            await actionTask.value
        } onCancel: {
            actionTask.cancel()
        }
        if outcome.ok && action.kind != "wait" && action.kind != "inspect_ax" {
            screenCaptureEngine.triggerBurst(duration: ScreenCaptureEngine.defaultBurstDurationSeconds)
        }
        // Return type/key acks immediately and send the post-type AX summary asynchronously
        // as a follow-up ax_info frame (preflight secure-field & denylist checks remain synchronous).
        if outcome.ok,
           (action.kind == "type" || action.kind == "type_text"
            || action.kind == "key_combo" || action.kind == "press_key" || action.kind == "hotkey")
        {
            Task.detached(priority: .utility) { [weak self] in
                let summary = injector.inspectFrontmostSummary()
                Task { @MainActor [weak self] in
                    self?.hostClient?.sendAXInfo(summary)
                }
            }
        }
        if action.kind == "capture_clip", outcome.ok, let clipPath = outcome.clipPath, !clipPath.isEmpty {
            let filename = URL(fileURLWithPath: clipPath).lastPathComponent
            let clipMode = action.clipMode
                ?? (clipPath.lowercased().hasSuffix(".mp4") ? "recording" : (action.region != nil ? "region" : "screenshot"))
            hudPanel?.dispatchEvent([
                "type": "clip_saved",
                "clip_path": clipPath,
                "filename": filename,
                "mode": clipMode,
            ])
        }
        return outcome
    }

    private final class WaitForChangeSeqBox: @unchecked Sendable {
        private let lock = NSLock()
        private var _lastSeq: UInt64
        init(_ initial: UInt64) { _lastSeq = initial }
        var lastSeq: UInt64 {
            get {
                lock.lock()
                defer { lock.unlock() }
                return _lastSeq
            }
            set {
                lock.lock()
                defer { lock.unlock() }
                _lastSeq = newValue
            }
        }
    }

    private nonisolated static func executeWaitForChangeAction(
        action: ComputerUseAction,
        resolved: (point: CGPoint, normX: Double, normY: Double)?,
        targetDisplay: CGDirectDisplayID,
        preFrameSequence: UInt64,
        captureEngine: ScreenCaptureEngine,
        injector: InputInjector
    ) async throws -> String {
        let spec = action.waitForChange ?? WaitForChangeSpec(
            timeoutMs: WaitForChangeSpec.defaultTimeoutMs,
            minWaitMs: 0,
            pollMs: WaitForChangeSpec.defaultPollMs,
            radiusPx: WaitForChangeSpec.defaultRadiusPx,
            minHammingDistance: WaitForChangeSpec.defaultMinHammingDistance,
            thenClick: false,
            clickX: nil,
            clickY: nil,
            thenKey: nil,
            stepClickX: nil,
            stepClickY: nil,
            stepKey: nil,
            maxSteps: 20
        )
        let watchNormX: Double
        let watchNormY: Double
        if let resolved {
            watchNormX = resolved.normX
            watchNormY = resolved.normY
        } else if let reg = action.region {
            let scale = reg.scale > 0 ? reg.scale : 1000.0
            watchNormX = min(max((reg.x + reg.width * 0.5) / scale, 0.0), 1.0)
            watchNormY = min(max((reg.y + reg.height * 0.5) / scale, 0.0), 1.0)
        } else {
            watchNormX = 0.5
            watchNormY = 0.5
        }
        let sizePx = spec.cropSizePx
        let seqBox = WaitForChangeSeqBox(captureEngine.latestFrameSequence)
        let sampleFrame: @Sendable (Bool) async -> String? = { isBaseline in
            if isBaseline {
                if let cached = await captureEngine.waitAndComputePostPhash(
                    afterSequence: 0,
                    normalizedX: watchNormX,
                    normalizedY: watchNormY,
                    displayId: targetDisplay,
                    sizePx: sizePx,
                    timeoutMs: 40
                ) {
                    seqBox.lastSeq = max(seqBox.lastSeq, captureEngine.latestFrameSequence)
                    return cached
                }
                return try? await captureEngine.captureCropDHash(
                    normalizedX: watchNormX,
                    normalizedY: watchNormY,
                    displayId: targetDisplay,
                    sizePx: sizePx
                )
            }
            if let streamHash = await captureEngine.waitAndComputePostPhash(
                afterSequence: seqBox.lastSeq,
                normalizedX: watchNormX,
                normalizedY: watchNormY,
                displayId: targetDisplay,
                sizePx: sizePx,
                timeoutMs: spec.pollMs
            ) {
                seqBox.lastSeq = max(seqBox.lastSeq, captureEngine.latestFrameSequence)
                return streamHash
            }
            return try? await captureEngine.captureCropDHash(
                normalizedX: watchNormX,
                normalizedY: watchNormY,
                displayId: targetDisplay,
                sizePx: sizePx
            )
        }
        let stepAction: (@Sendable () async throws -> Void)?
        if spec.hasStepAction {
            stepAction = {
                if let sx = spec.stepClickX, let sy = spec.stepClickY {
                    let stepResolved = injector.resolveCGPoint(
                        x: sx,
                        y: sy,
                        coordScale: action.coordScale,
                        displayId: targetDisplay
                    )
                    _ = try await injector.click(at: stepResolved.point, button: .left, count: 1, modifiers: [], pace: .fast)
                } else if let stepKey = spec.stepKey,
                          let parsed = InputInjector.parseKeyCombo(stepKey, additionalModifiers: [])
                {
                    let forbiddenMods: CGEventFlags = [.maskCommand, .maskControl, .maskAlternate]
                    if !parsed.modifiers.intersection(forbiddenMods).isEmpty {
                        throw InputInjectionError.abortedByUser("modifier hotkey not permitted in wait_for_change step_key")
                    }
                    try await injector.pressKeyCombo(keyCode: parsed.keyCode, modifiers: parsed.modifiers)
                }
            }
        } else {
            stepAction = nil
        }
        let waitResult = try await runWaitForChangeLoop(
            spec: spec,
            sampleFrame: sampleFrame,
            onStep: stepAction,
            checkAbort: {
                if let reason = injector.shouldAbortAction?() {
                    throw InputInjectionError.abortedByUser(reason)
                }
            }
        )

        if waitResult.changed {
            let followClickX = spec.clickX ?? action.x
            let followClickY = spec.clickY ?? action.y
            let sameAsStepper: Bool = {
                guard let sx = spec.stepClickX, let sy = spec.stepClickY,
                      let cx = followClickX, let cy = followClickY
                else { return false }
                return abs(cx - sx) <= 25.0 && abs(cy - sy) <= 25.0
            }()
            if spec.thenClick && !sameAsStepper,
               let cx = followClickX, let cy = followClickY
            {
                let followResolved = injector.resolveCGPoint(
                    x: cx,
                    y: cy,
                    coordScale: action.coordScale,
                    displayId: targetDisplay
                )
                _ = try await injector.click(at: followResolved.point, button: .left, count: 1, modifiers: [], pace: .fast)
            } else if let thenKey = spec.thenKey,
                      let parsed = InputInjector.parseKeyCombo(thenKey, additionalModifiers: [])
            {
                let forbiddenMods: CGEventFlags = [.maskCommand, .maskControl, .maskAlternate]
                if !parsed.modifiers.intersection(forbiddenMods).isEmpty {
                    throw InputInjectionError.abortedByUser("modifier hotkey not permitted in wait_for_change then_key")
                }
                try await injector.pressKeyCombo(keyCode: parsed.keyCode, modifiers: parsed.modifiers)
            }
            captureEngine.requestImmediateFrame()
        }
        if !waitResult.postPhash.isEmpty {
            return waitResult.postPhash
        }
        return await captureEngine.waitAndComputePostPhash(
            afterSequence: preFrameSequence,
            normalizedX: watchNormX,
            normalizedY: watchNormY,
            displayId: targetDisplay,
            sizePx: sizePx,
            timeoutMs: 80
        ) ?? ""
    }

    struct WaitForChangeResult: Sendable, Equatable {
        let changed: Bool
        let postPhash: String
        let polls: Int
    }

    /// Bounded visual-change polling loop for `wait_for_change` actions.
    ///
    /// Captures a baseline crop dHash, honors optional `minWaitMs`, and polls every `pollMs`
    /// (default `45 ms`) up to `timeoutMs` (clamped `100...5000 ms`, default `1500 ms`) until
    /// Hamming distance reaches `minHammingDistance` or the timeout expires. Respects Swift
    /// `Task` cancellation and abort checks on every iteration.
    nonisolated static func runWaitForChangeLoop(
        spec: WaitForChangeSpec,
        sampleFrame: @Sendable (_ isBaseline: Bool) async -> String?,
        onStep: (@Sendable () async throws -> Void)? = nil,
        checkAbort: (@Sendable () throws -> Void)? = nil,
        sleepMs: @Sendable (Int) async throws -> Void = { ms in
            try await Task.sleep(for: .milliseconds(ms), tolerance: .zero)
        },
        nowMs: @Sendable () -> Int64 = {
            Int64(ProcessInfo.processInfo.systemUptime * 1000.0)
        }
    ) async throws -> WaitForChangeResult {
        try Task.checkCancellation()
        try checkAbort?()

        let startMs = nowMs()
        let deadlineMs = startMs + Int64(spec.timeoutMs)
        let minReadyMs = startMs + Int64(spec.minWaitMs)

        var baseHex = await sampleFrame(true) ?? ""
        var baseVal = ScreenCaptureEngine.parseDHashHex(baseHex)
        var latestHex = baseHex
        var polls = 0

        if spec.minWaitMs > 0 {
            var remaining = minReadyMs - nowMs()
            while remaining > 0 {
                try Task.checkCancellation()
                try checkAbort?()
                let chunk = Int(min(remaining, Int64(spec.pollMs)))
                try await sleepMs(max(1, chunk))
                remaining = minReadyMs - nowMs()
            }
        }

        if let onStep, spec.hasStepAction {
            var prevVal = baseVal
            for _ in 0..<spec.maxSteps {
                if nowMs() >= deadlineMs { break }
                try Task.checkCancellation()
                try checkAbort?()
                try await onStep()
                try await sleepMs(spec.pollMs)
                polls += 1
                if let currHex = await sampleFrame(false), !currHex.isEmpty {
                    latestHex = currHex
                    if let currVal = ScreenCaptureEngine.parseDHashHex(currHex) {
                        if let prev = prevVal,
                           ScreenCaptureEngine.hammingDistance(prev, currVal) >= spec.minHammingDistance
                        {
                            return WaitForChangeResult(changed: true, postPhash: currHex, polls: polls)
                        }
                        prevVal = currVal
                    }
                }
            }
            return WaitForChangeResult(changed: false, postPhash: latestHex, polls: polls)
        }

        while nowMs() < deadlineMs {
            try Task.checkCancellation()
            try checkAbort?()
            let tickStart = nowMs()
            let currHex = await sampleFrame(false)
            polls += 1
            if let currHex, !currHex.isEmpty {
                latestHex = currHex
                if let currVal = ScreenCaptureEngine.parseDHashHex(currHex) {
                    if let base = baseVal {
                        if ScreenCaptureEngine.hammingDistance(base, currVal) >= spec.minHammingDistance {
                            return WaitForChangeResult(changed: true, postPhash: currHex, polls: polls)
                        }
                    } else {
                        baseHex = currHex
                        baseVal = currVal
                    }
                }
            }
            let elapsedTick = nowMs() - tickStart
            let remaining = deadlineMs - nowMs()
            if remaining <= 0 {
                break
            }
            let sleepNeeded = Int(min(remaining, max(Int64(0), Int64(spec.pollMs) - elapsedTick)))
            if sleepNeeded > 0 {
                try await sleepMs(sleepNeeded)
            }
        }

        return WaitForChangeResult(changed: false, postPhash: latestHex, polls: polls)
    }

    private func pushHudJSON(_ dict: [String: Any]) {
        dispatchHudEvent(dict)
    }
}
