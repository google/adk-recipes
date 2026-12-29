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
import AVFoundation
import CoreGraphics
import Foundation
import QuartzCore
import ScreenCaptureKit
import Speech
import SwiftUI

enum PermissionStep: Int, CaseIterable, Codable, Sendable {
    case screenRecording = 0
    case accessibility = 1
    case microphone = 2
    case shortcut = 3

    var title: String {
        switch self {
        case .screenRecording: return "Screen Recording"
        case .accessibility: return "Accessibility"
        case .microphone: return "Microphone"
        case .shortcut: return "Global Shortcut"
        }
    }

    var subtitle: String {
        switch self {
        case .screenRecording:
            return "Allows ADK Computer Use to view your displays and verify UI targets before acting."
        case .accessibility:
            return "Allows ADK Computer Use to move the cursor, click, type, and listen for emergency stops."
        case .microphone:
            return "Allows natural voice conversations with hardware echo cancellation."
        case .shortcut:
            return "Press Option+Space anytime to show or hide ADK Computer Use, even during secure input."
        }
    }
}

enum PermissionStatus: String, Codable, Sendable {
    case unknown
    case notDetermined
    case granted
    case denied
}

enum VoiceListeningMode: String, CaseIterable, Codable, Sendable {
    case smart = "smart"
    case wakeWord = "wake_word"
    case pushToTalk = "push_to_talk"

    var title: String {
        switch self {
        case .smart:
            return "Smart filter"
        case .wakeWord:
            return "Wake phrase (\"Hey ADK\")"
        case .pushToTalk:
            return "Push-to-Talk"
        }
    }

    var subtitle: String {
        switch self {
        case .smart:
            return "Acts when you speak to it; filters room chatter automatically."
        case .wakeWord:
            return "Stays quiet until you say \"Hey ADK\", then stays awake for follow-ups."
        case .pushToTalk:
            return "Hold ⌃⇧Space to speak instead of always-on mic."
        }
    }

    var pickerLabel: String {
        switch self {
        case .smart:
            return "Smart filter"
        case .wakeWord:
            return "Wake phrase"
        case .pushToTalk:
            return "Push-to-Talk"
        }
    }

    var pickerSubtitle: String {
        switch self {
        case .smart:
            return subtitle
        case .wakeWord:
            return "Say \"Hey ADK\" to wake, then keep speaking for follow-ups."
        case .pushToTalk:
            return subtitle
        }
    }

    var serverVoiceActivation: String {
        switch self {
        case .wakeWord:
            return "wake_word"
        case .smart, .pushToTalk:
            return "smart"
        }
    }

    var serverPushToTalk: Bool {
        self == .pushToTalk
    }

    static func fromServer(voiceActivation: String, pushToTalk: Bool) -> VoiceListeningMode {
        if pushToTalk {
            return .pushToTalk
        }
        switch voiceActivation.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() {
        case "wake_word":
            return .wakeWord
        case "push_to_talk":
            return .pushToTalk
        default:
            return .smart
        }
    }
}

struct PermissionSnapshot: Codable, Equatable, Sendable {
    let screenRecording: PermissionStatus
    let accessibility: PermissionStatus
    let microphone: PermissionStatus
    let shortcutConfigured: Bool
    let currentStep: PermissionStep

    enum CodingKeys: String, CodingKey {
        case screenRecording = "screen_recording"
        case accessibility
        case microphone
        case shortcutConfigured = "shortcut_configured"
        case currentStep = "current_step"
    }
}

@MainActor
final class PermissionsManager: NSObject, ObservableObject, NSWindowDelegate {
    @Published private(set) var screenRecording: PermissionStatus = .unknown
    @Published private(set) var accessibility: PermissionStatus = .unknown
    @Published private(set) var microphone: PermissionStatus = .unknown
    @Published private(set) var speechRecognition: PermissionStatus = .unknown
    @Published private(set) var shortcutConfigured: Bool = false
    @Published private(set) var shortcutDisplayLabel: String = "⌥Space"
    @Published private(set) var shortcutRegistrationAttempted: Bool = false
    @Published var listeningMode: VoiceListeningMode {
        didSet {
            UserDefaults.standard.set(listeningMode.rawValue, forKey: Keys.listeningMode)
            guard !isSyncingListeningModeFromServer else { return }
            if oldValue != listeningMode {
                markListeningModeConfirmed()
                onListeningModeChanged?(listeningMode)
            }
        }
    }
    @Published private(set) var hasSelectedListeningMode: Bool
    @Published private(set) var currentStep: PermissionStep = .screenRecording
    @Published private(set) var lastVerificationMessage: String?

    var relaunchArgs: [String] = []
    var onPermissionsChanged: (@MainActor (PermissionSnapshot) -> Void)?
    var onListeningModeChanged: (@MainActor (VoiceListeningMode) -> Void)?
    var onSpeechRecognitionChanged: (@MainActor () -> Void)?
    var onOpenSettingsRequested: (@MainActor () -> Void)?

    nonisolated static let relaunchForwardedEnvKeys: [String] = [
        "ADK_COMPUTER_USE_BACKEND",
        "GOOGLE_GENAI_USE_VERTEXAI",
        "ADK_COMPUTER_USE_PROJECT",
        "GOOGLE_CLOUD_PROJECT",
        "GOOGLE_APPLICATION_CREDENTIALS",
        "ADK_COMPUTER_USE_LOCATION",
        "ADK_COMPUTER_USE_PLANNER_LOCATION",
        "ADK_COMPUTER_USE_DECISIONS_LOCATION",
    ]

    private enum Keys {
        static let requestedScreenRecording = "adkcomputeruse.perm.requested.screenRecording"
        static let requestedAccessibility = "adkcomputeruse.perm.requested.accessibility"
        static let requestedMicrophone = "adkcomputeruse.perm.requested.microphone"
        static let listeningMode = "adkcomputeruse.pref.listeningMode"
        static let hasSelectedListeningMode = "adkcomputeruse.pref.hasSelectedListeningMode"
    }

    private enum SettingsURL {
        static let screenCapture = "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"
        static let accessibility = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
        static let microphone = "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone"
        static let speechRecognition = "x-apple.systempreferences:com.apple.preference.security?Privacy_SpeechRecognition"
    }

    private var pollTimer: Timer?
    private var isVerifyingScreenCapture = false
    private var dummyScreenCheckVerifiedGranted = false
    private var lastScreenCaptureCheckTime: TimeInterval = 0
    private var lastSnapshot: PermissionSnapshot?
    private var onboardingWindow: NSWindow?
    private var autoCloseWhenReady = false
    private var isAutoClosing = false
    private var isSyncingListeningModeFromServer = false
    private var onOnboardingCompleted: (@MainActor () -> Void)?

    override init() {
        let savedListeningMode = UserDefaults.standard.string(forKey: Keys.listeningMode)
            .flatMap(VoiceListeningMode.init(rawValue:)) ?? .smart
        self.listeningMode = savedListeningMode
        self.hasSelectedListeningMode = UserDefaults.standard.bool(forKey: Keys.hasSelectedListeningMode)
        super.init()
        refresh(forceDummyScreenCheck: false)
    }

    /// Updates `listeningMode` from server `settings` without firing `onListeningModeChanged`.
    func syncListeningMode(voiceActivation: String, pushToTalk: Bool) {
        let resolved = VoiceListeningMode.fromServer(
            voiceActivation: voiceActivation,
            pushToTalk: pushToTalk
        )
        guard listeningMode != resolved else { return }
        isSyncingListeningModeFromServer = true
        listeningMode = resolved
        isSyncingListeningModeFromServer = false
    }

    func markListeningModeConfirmed() {
        guard !hasSelectedListeningMode else { return }
        hasSelectedListeningMode = true
        UserDefaults.standard.set(true, forKey: Keys.hasSelectedListeningMode)
    }

    var isOnboardingVisible: Bool {
        onboardingWindow?.isVisible ?? false
    }

    var allRequiredGranted: Bool {
        screenRecording == .granted && accessibility == .granted
    }

    var snapshot: PermissionSnapshot {
        PermissionSnapshot(
            screenRecording: screenRecording,
            accessibility: accessibility,
            microphone: microphone,
            shortcutConfigured: shortcutConfigured,
            currentStep: currentStep
        )
    }

    func startPolling() {
        guard pollTimer == nil else { return }
        refresh(forceDummyScreenCheck: false)
        pollTimer = Timer.scheduledTimer(withTimeInterval: 1.5, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.refresh(forceDummyScreenCheck: false)
            }
        }
    }

    func stopPolling() {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    func markScreenRecordingRevoked(reason: String) {
        dummyScreenCheckVerifiedGranted = false
        screenRecording = .denied
        lastVerificationMessage = reason
        recomputeCurrentStep()
        emitIfChanged()
    }

    func refresh(forceDummyScreenCheck: Bool = false) {
        // 1. Accessibility
        if AXIsProcessTrusted() {
            accessibility = .granted
        } else {
            let requested = UserDefaults.standard.bool(forKey: Keys.requestedAccessibility)
            accessibility = requested ? .denied : .notDetermined
        }

        // 2. Microphone
        switch AVCaptureDevice.authorizationStatus(for: .audio) {
        case .authorized:
            microphone = .granted
        case .notDetermined:
            microphone = .notDetermined
        case .denied, .restricted:
            microphone = .denied
        @unknown default:
            microphone = .unknown
        }

        // 3. Optional Speech Recognition (read-only status check; never prompts automatically)
        let previousSpeechRecognition = speechRecognition
        switch SFSpeechRecognizer.authorizationStatus() {
        case .authorized:
            speechRecognition = .granted
        case .notDetermined:
            speechRecognition = .notDetermined
        case .denied, .restricted:
            speechRecognition = .denied
        @unknown default:
            speechRecognition = .unknown
        }
        if speechRecognition != previousSpeechRecognition {
            onSpeechRecognitionChanged?()
        }

        // 4. Screen Recording (preflight + periodic 320x240 SCScreenshotManager verification)
        let preflight = CGPreflightScreenCaptureAccess()
        if !preflight {
            if !dummyScreenCheckVerifiedGranted {
                let requested = UserDefaults.standard.bool(forKey: Keys.requestedScreenRecording)
                screenRecording = requested ? .denied : .notDetermined
            }
        } else {
            if screenRecording == .unknown || screenRecording == .notDetermined {
                screenRecording = .granted
            }
        }

        let now = ProcessInfo.processInfo.systemUptime
        // Never trigger SCShareableContent TCC prompts on launch when preflight is false,
        // and stop probing every 15s once Screen Recording has been verified granted (avoids
        // macOS 15 purple indicator flicker and periodic re-consent loops).
        let needsOneTimeVerify = preflight
            && !dummyScreenCheckVerifiedGranted
            && (lastScreenCaptureCheckTime == 0 || (now - lastScreenCaptureCheckTime >= 15.0))
        let shouldVerify = forceDummyScreenCheck || needsOneTimeVerify
        if shouldVerify && !isVerifyingScreenCapture {
            isVerifyingScreenCapture = true
            lastScreenCaptureCheckTime = now
            Task { [weak self] in
                let outcome = await Self.performDummyScreenCaptureCheck()
                await MainActor.run {
                    guard let self else { return }
                    self.isVerifyingScreenCapture = false
                    switch outcome {
                    case .granted:
                        self.dummyScreenCheckVerifiedGranted = true
                        self.screenRecording = .granted
                        self.lastVerificationMessage = nil
                    case .denied:
                        self.dummyScreenCheckVerifiedGranted = false
                        let requested = UserDefaults.standard.bool(forKey: Keys.requestedScreenRecording)
                        if preflight || requested {
                            self.screenRecording = .denied
                            self.lastVerificationMessage = "Screen Recording permission needs re-approval in System Settings."
                        } else {
                            self.screenRecording = .notDetermined
                        }
                    case .transientFailure:
                        // Display sleep / lid-close / transient SCK error: do not falsely revoke.
                        break
                    }
                    self.recomputeCurrentStep()
                    self.emitIfChanged()
                }
            }
        }

        recomputeCurrentStep()
        emitIfChanged()
    }

    private enum ScreenCaptureCheckOutcome: Sendable {
        case granted
        case denied
        case transientFailure
    }

    /// Performs a lightweight 320x240 SCScreenshotManager capture to verify live ScreenCaptureKit access.
    private nonisolated static func performDummyScreenCaptureCheck() async -> ScreenCaptureCheckOutcome {
        do {
            let content = try await SCShareableContent.excludingDesktopWindows(
                false,
                onScreenWindowsOnly: true
            )
            guard let display = content.displays.first else {
                return .transientFailure
            }
            let filter = SCContentFilter(display: display, excludingWindows: [])
            let config = SCStreamConfiguration()
            config.width = 320
            config.height = 240
            config.showsCursor = false
            let image = try await SCScreenshotManager.captureImage(
                contentFilter: filter,
                configuration: config
            )
            return (image.width > 0 && image.height > 0) ? .granted : .transientFailure
        } catch {
            return isExplicitPermissionError(error) ? .denied : .transientFailure
        }
    }

    nonisolated static func isExplicitPermissionError(_ error: Error) -> Bool {
        if let scError = error as? SCStreamError {
            return scError.code == .userDeclined
        }
        let nsError = error as NSError
        if nsError.domain == SCStreamError.errorDomain {
            return nsError.code == SCStreamError.Code.userDeclined.rawValue
        }
        let desc = nsError.localizedDescription.lowercased()
        return desc.contains("declined")
            || desc.contains("permission")
            || desc.contains("not authorized")
            || desc.contains("tcc")
    }

    nonisolated static func isUserStoppedError(_ error: Error) -> Bool {
        ScreenCaptureEngine.isUserStoppedError(error)
    }

    func requestOrOpenScreenRecording() {
        // Register adk-computer-use.app in TCC before opening System Settings so
        // macOS 15+ includes the bundle ID in Screen & System Audio Recording
        // instead of snapshotting a stale list.
        UserDefaults.standard.set(true, forKey: Keys.requestedScreenRecording)
        _ = CGRequestScreenCaptureAccess()
        Task { [weak self] in
            _ = try? await SCShareableContent.excludingDesktopWindows(
                false,
                onScreenWindowsOnly: true
            )
            await MainActor.run { [weak self] in
                guard let self else { return }
                self.refresh(forceDummyScreenCheck: true)
                if self.screenRecording != .granted {
                    self.openSystemSettings(SettingsURL.screenCapture)
                }
            }
        }
    }

    func requestOrOpenAccessibility() {
        let alreadyRequested = UserDefaults.standard.bool(forKey: Keys.requestedAccessibility)
        if !alreadyRequested {
            UserDefaults.standard.set(true, forKey: Keys.requestedAccessibility)
            let options = ["AXTrustedCheckOptionPrompt": true] as CFDictionary
            _ = AXIsProcessTrustedWithOptions(options)
            refresh(forceDummyScreenCheck: false)
        } else {
            openSystemSettings(SettingsURL.accessibility)
        }
    }

    func requestOrOpenMicrophone() {
        let status = AVCaptureDevice.authorizationStatus(for: .audio)
        if status == .notDetermined {
            UserDefaults.standard.set(true, forKey: Keys.requestedMicrophone)
            AVCaptureDevice.requestAccess(for: .audio) { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.refresh(forceDummyScreenCheck: false)
                }
            }
        } else {
            openSystemSettings(SettingsURL.microphone)
        }
    }

    func requestOrOpenSpeechRecognition() {
        let status = SFSpeechRecognizer.authorizationStatus()
        if status == .notDetermined {
            SFSpeechRecognizer.requestAuthorization { [weak self] _ in
                Task { @MainActor [weak self] in
                    self?.refresh(forceDummyScreenCheck: false)
                }
            }
        } else {
            openSystemSettings(SettingsURL.speechRecognition)
        }
    }

    func updateShortcutRegistration(registered: Bool, displayLabel: String) {
        shortcutRegistrationAttempted = true
        shortcutDisplayLabel = displayLabel
        if shortcutConfigured != registered {
            shortcutConfigured = registered
            recomputeCurrentStep()
            emitIfChanged()
        }
    }

    func revealAppInFinder() {
        NSWorkspace.shared.activateFileViewerSelecting([Bundle.main.bundleURL])
    }

    nonisolated static func buildRelaunchOpenArguments(
        appPath: String,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        relaunchArgs: [String] = []
    ) -> [String] {
        var openArgs: [String] = ["-n"]
        for key in relaunchForwardedEnvKeys {
            if let value = environment[key], !value.isEmpty {
                openArgs.append(contentsOf: ["--env", "\(key)=\(value)"])
            }
        }
        openArgs.append(appPath)
        if !relaunchArgs.isEmpty {
            openArgs.append("--args")
            openArgs.append(contentsOf: relaunchArgs)
        }
        return openArgs
    }

    func relaunchApp() {
        let appPath = Bundle.main.bundleURL.path
        let pid = String(ProcessInfo.processInfo.processIdentifier)
        let openArgs = Self.buildRelaunchOpenArguments(
            appPath: appPath,
            environment: ProcessInfo.processInfo.environment,
            relaunchArgs: relaunchArgs
        )
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: "/bin/sh")
        var shArgs = [
            "-c",
            #"pid="$1"; shift; while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done; exec /usr/bin/open "$@""#,
            "_",
            pid,
        ]
        shArgs.append(contentsOf: openArgs)
        proc.arguments = shArgs
        try? proc.run()
        NSApp.terminate(nil)
    }

    func openSystemSettings(_ urlString: String) {
        guard let url = URL(string: urlString) else { return }
        NSWorkspace.shared.open(url)
    }

    func showOnboardingWindow(
        autoCloseWhenReady: Bool = false,
        onCompleted: (@MainActor () -> Void)? = nil
    ) {
        self.autoCloseWhenReady = autoCloseWhenReady
        if let onCompleted {
            self.onOnboardingCompleted = onCompleted
        }

        if let existing = onboardingWindow {
            existing.alphaValue = 1.0
            existing.makeKeyAndOrderFront(nil)
            NSApp.activate()
            if autoCloseWhenReady && allRequiredGranted && hasSelectedListeningMode {
                autoCloseOnboardingSmoothly()
            }
            return
        }

        let view = PermissionsOnboardingView(manager: self) { [weak self] in
            guard let self else { return }
            if self.allRequiredGranted {
                self.markListeningModeConfirmed()
            }
            self.finishOnboardingWindow()
        }
        let hosting = NSHostingController(rootView: view)
        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 520, height: 700),
            styleMask: [.titled, .closable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.minSize = NSSize(width: 520, height: 560)
        window.title = "ADK Computer Use Setup"
        window.titlebarAppearsTransparent = true
        window.isReleasedWhenClosed = false
        window.delegate = self
        window.contentViewController = hosting
        window.center()
        window.makeKeyAndOrderFront(nil)
        NSApp.activate()
        onboardingWindow = window
        isAutoClosing = false

        if autoCloseWhenReady && allRequiredGranted && hasSelectedListeningMode {
            autoCloseOnboardingSmoothly()
        }
    }

    func closeOnboardingWindow() {
        onOnboardingCompleted = nil
        autoCloseWhenReady = false
        isAutoClosing = false
        onboardingWindow?.delegate = nil
        onboardingWindow?.close()
        onboardingWindow = nil
    }

    private func finishOnboardingWindow() {
        let handler = onOnboardingCompleted
        onOnboardingCompleted = nil
        autoCloseWhenReady = false
        isAutoClosing = false
        onboardingWindow?.delegate = nil
        onboardingWindow?.close()
        onboardingWindow = nil
        handler?()
    }

    private func autoCloseOnboardingSmoothly() {
        guard let win = onboardingWindow, !isAutoClosing else { return }
        isAutoClosing = true
        NSAnimationContext.runAnimationGroup(
            { context in
                context.duration = 0.25
                context.timingFunction = CAMediaTimingFunction(name: .easeOut)
                win.animator().alphaValue = 0.0
            },
            completionHandler: { [weak self] in
                Task { @MainActor [weak self] in
                    self?.finishOnboardingWindow()
                }
            }
        )
    }

    func windowWillClose(_ notification: Notification) {
        if allRequiredGranted {
            markListeningModeConfirmed()
        }
        let handler = onOnboardingCompleted
        onOnboardingCompleted = nil
        autoCloseWhenReady = false
        isAutoClosing = false
        onboardingWindow?.delegate = nil
        onboardingWindow = nil
        handler?()
    }

    private func recomputeCurrentStep() {
        if screenRecording != .granted {
            currentStep = .screenRecording
        } else if accessibility != .granted {
            currentStep = .accessibility
        } else if microphone != .granted {
            currentStep = .microphone
        } else {
            currentStep = .shortcut
        }
    }

    private func emitIfChanged() {
        let current = snapshot
        if current != lastSnapshot {
            lastSnapshot = current
            onPermissionsChanged?(current)
        }
        if autoCloseWhenReady && allRequiredGranted && hasSelectedListeningMode && onboardingWindow != nil && !isAutoClosing {
            autoCloseOnboardingSmoothly()
        }
    }
}

private struct PermissionsOnboardingView: View {
    @ObservedObject var manager: PermissionsManager
    let onDone: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack(spacing: 14) {
                LuminousOrbBadge(size: 36)
                VStack(alignment: .leading, spacing: 3) {
                    Text("Set up ADK Computer Use permissions")
                        .font(.system(size: 18, weight: .semibold))
                    Text("Grant Screen Recording and Accessibility so ADK Computer Use can see your screen and assist safely.")
                        .font(.system(size: 12.5))
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }

            ScrollView(.vertical, showsIndicators: true) {
                VStack(spacing: 10) {
                    PermissionRow(
                        stepNumber: 1,
                        title: PermissionStep.screenRecording.title,
                        subtitle: PermissionStep.screenRecording.subtitle,
                        status: manager.screenRecording,
                        actionTitle: manager.screenRecording == .notDetermined ? "Grant" : "Open Settings",
                        secondaryTitle: "Reveal App in Finder",
                        action: { manager.requestOrOpenScreenRecording() },
                        secondaryAction: { manager.revealAppInFinder() }
                    )

                    PermissionRow(
                        stepNumber: 2,
                        title: PermissionStep.accessibility.title,
                        subtitle: PermissionStep.accessibility.subtitle,
                        status: manager.accessibility,
                        actionTitle: manager.accessibility == .notDetermined ? "Grant" : "Open Settings",
                        secondaryTitle: "Reveal App in Finder",
                        action: { manager.requestOrOpenAccessibility() },
                        secondaryAction: { manager.revealAppInFinder() }
                    )

                    PermissionRow(
                        stepNumber: 3,
                        title: PermissionStep.microphone.title,
                        subtitle: PermissionStep.microphone.subtitle,
                        status: manager.microphone,
                        actionTitle: manager.microphone == .notDetermined ? "Grant" : "Open Settings",
                        action: { manager.requestOrOpenMicrophone() }
                    )

                    ShortcutStatusRow(
                        stepNumber: 4,
                        displayLabel: manager.shortcutDisplayLabel,
                        isRegistered: manager.shortcutConfigured,
                        registrationAttempted: manager.shortcutRegistrationAttempted,
                        onOpenSettings: manager.onOpenSettingsRequested == nil
                            ? nil
                            : { manager.onOpenSettingsRequested?() }
                    )

                    ListeningModeRow(
                        stepNumber: 5,
                        selection: $manager.listeningMode,
                        isConfirmed: manager.hasSelectedListeningMode
                    )

                    OptionalSpeechRow(
                        status: manager.speechRecognition,
                        action: { manager.requestOrOpenSpeechRecognition() }
                    )
                }
            }

            if let message = manager.lastVerificationMessage {
                Text(message)
                    .font(.caption)
                    .foregroundStyle(.orange)
                    .fixedSize(horizontal: false, vertical: true)
            } else if manager.screenRecording != .granted {
                VStack(alignment: .leading, spacing: 3) {
                    Text("After toggling Screen Recording ON in System Settings, click Relaunch to finish.")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                    Text("Already ON after an update? Remove ADK Computer Use (\u{2013}), re-add ~/Applications/adk-computer-use.app (+), and click Relaunch.")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            } else if !manager.allRequiredGranted {
                Text("Toggle Accessibility ON in System Settings so ADK Computer Use can act and listen for emergency stops.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            Spacer(minLength: 4)

            HStack {
                Button("Refresh") {
                    manager.refresh(forceDummyScreenCheck: true)
                }
                Button("Relaunch") {
                    manager.relaunchApp()
                }
                Spacer()
                Button(manager.allRequiredGranted ? "Done" : "Skip for Now") {
                    onDone()
                }
                .keyboardShortcut(.defaultAction)
                .buttonStyle(.borderedProminent)
            }
        }
        .padding(.horizontal, 24)
        .padding(.top, 32)
        .padding(.bottom, 18)
        .frame(minWidth: 520, idealWidth: 520, minHeight: 560, idealHeight: 700)
    }
}

private struct ShortcutStatusRow: View {
    let stepNumber: Int
    let displayLabel: String
    let isRegistered: Bool
    let registrationAttempted: Bool
    let onOpenSettings: (() -> Void)?

    var body: some View {
        HStack(alignment: .center, spacing: 12) {
            Image(systemName: iconName)
                .font(.title3)
                .foregroundStyle(iconColor)

            VStack(alignment: .leading, spacing: 3) {
                Text(PermissionStep.shortcut.title)
                    .font(.system(size: 13.5, weight: .semibold))
                Text(subtitleText)
                    .font(.system(size: 12))
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            Spacer(minLength: 8)

            if isRegistered {
                Text("Ready (\(displayLabel))")
                    .font(.caption.weight(.medium))
                    .foregroundStyle(.green)
            } else if registrationAttempted {
                if let onOpenSettings {
                    Button("Conflict — customize in Settings", action: onOpenSettings)
                        .controlSize(.small)
                } else {
                    Text("Conflict — customize in Settings")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(.orange)
                }
            } else {
                Text("Checking…")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 10)
        .background(Color.primary.opacity(0.04))
        .clipShape(RoundedRectangle(cornerRadius: 8))
    }

    private var iconName: String {
        if isRegistered {
            return "checkmark.circle.fill"
        }
        if registrationAttempted {
            return "exclamationmark.triangle.fill"
        }
        return "\(stepNumber).circle"
    }

    private var iconColor: Color {
        if isRegistered {
            return .green
        }
        if registrationAttempted {
            return .orange
        }
        return .secondary
    }

    private var subtitleText: String {
        if registrationAttempted && !isRegistered {
            return "\(displayLabel) could not be registered because another app already uses it."
        }
        return "Press \(displayLabel) anytime to show or hide ADK Computer Use, even during secure input."
    }
}

private struct OptionalSpeechRow: View {
    let status: PermissionStatus
    let action: () -> Void

    var body: some View {
        HStack(alignment: .center, spacing: 12) {
            Image(systemName: status == .granted ? "checkmark.circle.fill" : "waveform.circle")
                .font(.title3)
                .foregroundStyle(status == .granted ? .green : .secondary)

            VStack(alignment: .leading, spacing: 3) {
                Text("On-device Speech Shortcuts (Optional)")
                    .font(.system(size: 13.5, weight: .semibold))
                Text("Enables fast local voice shortcuts and app pre-opening using Apple Speech Recognition.")
                    .font(.system(size: 12))
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            Spacer(minLength: 8)

            if status == .granted {
                Text("Enabled")
                    .font(.caption.weight(.medium))
                    .foregroundStyle(.green)
            } else {
                Button(status == .notDetermined ? "Enable" : "Open Settings", action: action)
                    .controlSize(.small)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 10)
        .background(Color.primary.opacity(0.04))
        .clipShape(RoundedRectangle(cornerRadius: 8))
    }
}

private struct PermissionRow: View {
    let stepNumber: Int
    let title: String
    let subtitle: String
    let status: PermissionStatus
    let actionTitle: String
    var secondaryTitle: String? = nil
    let action: () -> Void
    var secondaryAction: (() -> Void)? = nil

    var body: some View {
        HStack(alignment: .center, spacing: 12) {
            Image(systemName: status == .granted ? "checkmark.circle.fill" : "\(stepNumber).circle")
                .font(.title3)
                .foregroundStyle(status == .granted ? .green : .secondary)

            VStack(alignment: .leading, spacing: 3) {
                Text(title).font(.system(size: 13.5, weight: .semibold))
                Text(subtitle)
                    .font(.system(size: 12))
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            Spacer(minLength: 8)

            if status != .granted {
                VStack(alignment: .trailing, spacing: 4) {
                    Button(actionTitle, action: action)
                        .controlSize(.small)
                    if let secondaryTitle, let secondaryAction {
                        Button(secondaryTitle, action: secondaryAction)
                            .buttonStyle(.link)
                            .font(.caption2)
                    }
                }
            } else {
                Text("Granted")
                    .font(.caption.weight(.medium))
                    .foregroundStyle(.green)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 10)
        .background(Color.primary.opacity(0.04))
        .clipShape(RoundedRectangle(cornerRadius: 8))
    }
}

private struct ListeningModeRow: View {
    let stepNumber: Int
    @Binding var selection: VoiceListeningMode
    let isConfirmed: Bool

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: isConfirmed ? "checkmark.circle.fill" : "\(stepNumber).circle")
                .font(.title3)
                .foregroundStyle(isConfirmed ? .green : .secondary)
                .padding(.top, 2)

            VStack(alignment: .leading, spacing: 6) {
                Text("Listening Mode")
                    .font(.system(size: 13.5, weight: .semibold))

                Picker("Listening Mode", selection: $selection) {
                    ForEach(VoiceListeningMode.allCases, id: \.self) { mode in
                        Text(mode.pickerLabel).tag(mode)
                    }
                }
                .pickerStyle(.segmented)
                .labelsHidden()

                Text(selection.pickerSubtitle)
                    .font(.system(size: 12))
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 10)
        .background(Color.primary.opacity(0.04))
        .clipShape(RoundedRectangle(cornerRadius: 8))
    }
}
