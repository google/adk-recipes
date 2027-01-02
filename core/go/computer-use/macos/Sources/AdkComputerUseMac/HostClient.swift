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
import Foundation
import SwiftUI

enum HostConnectionState: Equatable, Sendable {
    case disconnected(String?)
    case reconnecting(attempt: Int, reason: String?)
    case pairing
    case connecting
    case authenticating
    case connected(sessionId: String)

    var label: String {
        switch self {
        case .disconnected(let reason):
            return reason.map { "Disconnected: \($0)" } ?? "Disconnected"
        case .reconnecting(let attempt, let reason):
            if let reason, !reason.isEmpty {
                return "Reconnecting (attempt \(attempt)): \(reason)"
            }
            return "Reconnecting (attempt \(attempt))"
        case .pairing:
            return "Waiting for pairing confirmation"
        case .connecting:
            return "Connecting"
        case .authenticating:
            return "Authenticating"
        case .connected:
            return "Connected"
        }
    }

    var wireState: String {
        switch self {
        case .disconnected: return "disconnected"
        case .reconnecting: return "reconnecting"
        case .pairing: return "pairing"
        case .connecting: return "connecting"
        case .authenticating: return "authenticating"
        case .connected: return "connected"
        }
    }

    var isReconnecting: Bool {
        if case .reconnecting = self { return true }
        return false
    }
}

struct WaitForChangeSpec: Sendable, Equatable {
    static let defaultTimeoutMs = 1500
    static let minTimeoutMs = 100
    static let maxTimeoutMs = 5000
    static let defaultPollMs = 45
    static let minPollMs = 25
    static let maxPollMs = 250
    static let defaultRadiusPx = 64
    static let defaultMinHammingDistance = 4

    let timeoutMs: Int
    let minWaitMs: Int
    let pollMs: Int
    let radiusPx: Int
    let minHammingDistance: Int
    let thenClick: Bool
    let clickX: Double?
    let clickY: Double?
    let thenKey: String?
    let stepClickX: Double?
    let stepClickY: Double?
    let stepKey: String?
    let maxSteps: Int

    var cropSizePx: Int { radiusPx * 2 }
    var hasStepAction: Bool {
        (stepClickX != nil && stepClickY != nil) || !(stepKey?.isEmpty ?? true)
    }
}

struct ComputerUseAction: Sendable {
    let id: String
    let kind: String
    let frameId: Int?
    let deadlineMs: Int64?
    let ttlMs: Int64?
    let receivedUptime: TimeInterval
    let displayId: UInt32?
    let x: Double?
    let y: Double?
    let toX: Double?
    let toY: Double?
    let coordScale: Double // 1000.0 for 0..1000 grid, 1.0 for 0..1 normalized, 0.0 for absolute CG pts
    let deltaX: Int?
    let deltaY: Int?
    let text: String?
    let key: String?
    let keyCode: UInt16?
    let modifiers: [String]?
    let pace: MotionPace
    let expectedDHash: String?
    let maxDHashDistance: Int?
    let bundleId: String?
    let appName: String?
    let url: String?
    let clipMode: String?
    let region: NormalizedRegion?
    let durationMs: Int?
    let durationS: Double?
    let waitForChange: WaitForChangeSpec?
    let skipVisualVerify: Bool

    static func parse(
        from dict: [String: Any],
        isCommandEnvelope: Bool,
        defaultPace: MotionPace = .balanced,
        envelopeTtlMs: Int64? = nil
    ) -> ComputerUseAction? {
        guard let id = dict["id"] as? String, !id.isEmpty,
              let kind = dict["kind"] as? String, !kind.isEmpty
        else {
            return nil
        }

        let nestedArgs = dict["args"] as? [String: Any]
        let args = nestedArgs ?? dict
        let x = Self.doubleVal(args["x"])
        let y = Self.doubleVal(args["y"])
        let toX = Self.doubleVal(args["to_x"]) ?? Self.doubleVal(args["x2"])
        let toY = Self.doubleVal(args["to_y"]) ?? Self.doubleVal(args["y2"])

        let coordScale: Double
        if let normalized = dict["normalized"] as? Bool, !normalized {
            coordScale = 0.0
        } else if isCommandEnvelope || (x ?? 0) > 1.0 || (y ?? 0) > 1.0 || (toX ?? 0) > 1.0 || (toY ?? 0) > 1.0 {
            coordScale = 1000.0
        } else {
            coordScale = 1.0
        }

        let speedRaw = (dict["speed"] as? String)
            ?? (dict["pace"] as? String)
            ?? (args["speed"] as? String)
            ?? (args["pace"] as? String)
        let pace = speedRaw.flatMap { MotionPace(rawValue: $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()) }
            ?? defaultPace

        let mods = (args["modifiers"] as? [String]) ?? (args["keys"] as? [String])
        let durationMs: Int?
        let durationS: Double?
        if let secs = Self.doubleVal(args["duration_s"]) ?? Self.doubleVal(args["seconds"]) {
            durationS = secs
            durationMs = Int((secs * 1000.0).rounded())
        } else if let ms = Self.intVal(args["duration_ms"]) {
            durationMs = ms
            durationS = Double(ms) / 1000.0
        } else {
            durationMs = nil
            durationS = nil
        }

        let region = Self.parseRegion(args: args, x: x, y: y, toX: toX, toY: toY, coordScale: coordScale)
        let waitForChange: WaitForChangeSpec? = (kind == "wait_for_change")
            ? Self.parseWaitForChange(args: args, fallbackDurationMs: durationMs)
            : nil
        let skipVisualVerify = (dict["skip_visual_verify"] as? Bool) ?? false

        return ComputerUseAction(
            id: id,
            kind: kind,
            frameId: Self.intVal(dict["frame_id"]),
            deadlineMs: Self.int64Val(dict["deadline_ms"]),
            ttlMs: Self.int64Val(args["ttl_ms"] ?? dict["ttl_ms"]) ?? envelopeTtlMs,
            receivedUptime: ProcessInfo.processInfo.systemUptime,
            displayId: Self.intVal(args["display_id"] ?? dict["display_id"]).map { UInt32(clamping: $0) },
            x: x,
            y: y,
            toX: toX,
            toY: toY,
            coordScale: coordScale,
            deltaX: Self.intVal(args["delta_x"] ?? args["dx"]),
            deltaY: Self.intVal(args["delta_y"] ?? args["dy"]),
            text: args["text"] as? String,
            key: args["key"] as? String,
            keyCode: Self.intVal(args["key_code"]).map { UInt16(clamping: $0) },
            modifiers: mods,
            pace: pace,
            expectedDHash: (dict["verify_crop_phash"] as? String) ?? (dict["expected_dhash"] as? String),
            maxDHashDistance: Self.intVal(dict["max_dhash_distance"]),
            bundleId: args["bundle_id"] as? String,
            appName: (args["app_name"] as? String) ?? (args["app"] as? String) ?? (args["name"] as? String),
            url: args["url"] as? String,
            clipMode: (args["mode"] as? String) ?? (args["clip_mode"] as? String) ?? (nestedArgs?["kind"] as? String),
            region: region,
            durationMs: durationMs,
            durationS: durationS,
            waitForChange: waitForChange,
            skipVisualVerify: skipVisualVerify
        )
    }

    private static func parseWaitForChange(
        args: [String: Any],
        fallbackDurationMs: Int?
    ) -> WaitForChangeSpec {
        let rawTimeout = Self.intVal(args["timeout_ms"]) ?? fallbackDurationMs ?? WaitForChangeSpec.defaultTimeoutMs
        let timeoutMs = min(max(rawTimeout, WaitForChangeSpec.minTimeoutMs), WaitForChangeSpec.maxTimeoutMs)
        let rawMinWait = Self.intVal(args["min_wait_ms"]) ?? 0
        let minWaitMs = min(max(rawMinWait, 0), timeoutMs)
        let rawPoll = Self.intVal(args["poll_ms"]) ?? WaitForChangeSpec.defaultPollMs
        let pollMs = min(max(rawPoll, WaitForChangeSpec.minPollMs), WaitForChangeSpec.maxPollMs)
        let rawRadius = Self.intVal(args["radius"]) ?? WaitForChangeSpec.defaultRadiusPx
        let radiusPx = min(max(rawRadius, 16), 200)
        let rawMinHamming = Self.intVal(args["min_hamming"]) ?? WaitForChangeSpec.defaultMinHammingDistance
        let minHamming = min(max(rawMinHamming, 1), 32)
        let thenClick = (args["then_click"] as? Bool) ?? false
        let clickX = Self.doubleVal(args["click_x"])
        let clickY = Self.doubleVal(args["click_y"])
        let thenKey = Self.cleanKeyArg(args["then_key"] as? String)
        let stepClickX = Self.doubleVal(args["step_click_x"])
        let stepClickY = Self.doubleVal(args["step_click_y"])
        let stepKey = Self.cleanKeyArg(args["step_key"] as? String)
        let rawMaxSteps = Self.intVal(args["max_steps"]) ?? 20
        let maxSteps = min(max(rawMaxSteps, 1), 60)

        return WaitForChangeSpec(
            timeoutMs: timeoutMs,
            minWaitMs: minWaitMs,
            pollMs: pollMs,
            radiusPx: radiusPx,
            minHammingDistance: minHamming,
            thenClick: thenClick,
            clickX: clickX,
            clickY: clickY,
            thenKey: thenKey,
            stepClickX: stepClickX,
            stepClickY: stepClickY,
            stepKey: stepKey,
            maxSteps: maxSteps
        )
    }

    private static func cleanKeyArg(_ raw: String?) -> String? {
        guard let raw else { return nil }
        if raw == " " { return raw }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    private static func parseRegion(
        args: [String: Any],
        x: Double?,
        y: Double?,
        toX: Double?,
        toY: Double?,
        coordScale: Double
    ) -> NormalizedRegion? {
        if let reg = args["region"] as? [String: Any],
           let rx = Self.doubleVal(reg["x"]) ?? Self.doubleVal(reg["x1"]),
           let ry = Self.doubleVal(reg["y"]) ?? Self.doubleVal(reg["y1"])
        {
            let rw = Self.doubleVal(reg["w"]) ?? Self.doubleVal(reg["width"])
                ?? Self.doubleVal(reg["x2"]).map { $0 - rx }
            let rh = Self.doubleVal(reg["h"]) ?? Self.doubleVal(reg["height"])
                ?? Self.doubleVal(reg["y2"]).map { $0 - ry }
            if let rw, let rh, rw > 0, rh > 0 {
                let scale: Double = (rx > 1.0 || ry > 1.0 || rw > 1.0 || rh > 1.0) ? 1000.0 : (coordScale > 0 ? coordScale : 1000.0)
                return NormalizedRegion(x: rx, y: ry, width: rw, height: rh, scale: scale)
            }
        }
        if let rx = x, let ry = y {
            if let rw = Self.doubleVal(args["w"]) ?? Self.doubleVal(args["width"]),
               let rh = Self.doubleVal(args["h"]) ?? Self.doubleVal(args["height"]),
               rw > 0, rh > 0
            {
                let scale: Double = (rx > 1.0 || ry > 1.0 || rw > 1.0 || rh > 1.0) ? 1000.0 : (coordScale > 0 ? coordScale : 1000.0)
                return NormalizedRegion(x: rx, y: ry, width: rw, height: rh, scale: scale)
            }
            if let x2 = toX, let y2 = toY, x2 > rx, y2 > ry {
                let scale = coordScale > 0 ? coordScale : 1000.0
                return NormalizedRegion(x: rx, y: ry, width: x2 - rx, height: y2 - ry, scale: scale)
            }
        }
        return nil
    }

    private static func doubleVal(_ v: Any?) -> Double? {
        guard let n = v as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID() else { return nil }
        let d = n.doubleValue
        return d.isFinite ? d : nil
    }

    private static func intVal(_ v: Any?) -> Int? {
        guard let n = v as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID() else { return nil }
        return n.intValue
    }

    static func parseInt64(_ v: Any?) -> Int64? {
        int64Val(v)
    }

    private static func int64Val(_ v: Any?) -> Int64? {
        guard let n = v as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID() else { return nil }
        return n.int64Value
    }
}

struct ActionExecutionOutcome: Sendable {
    let ok: Bool
    let error: String?
    let latencyMs: Double
    let postPhash: String
    let prePhash: String
    let axInfo: AXElementInfo?
    let clipPath: String?
    let clipB64: String?
    let axPressStatus: String?
    let axStateChanged: Bool

    init(
        ok: Bool,
        error: String?,
        latencyMs: Double,
        postPhash: String,
        axInfo: AXElementInfo? = nil,
        clipPath: String? = nil,
        clipB64: String? = nil,
        axPressStatus: String? = nil,
        axStateChanged: Bool = false,
        prePhash: String = ""
    ) {
        self.ok = ok
        self.error = error
        self.latencyMs = latencyMs
        self.postPhash = postPhash
        self.prePhash = prePhash
        self.axInfo = axInfo
        self.clipPath = clipPath
        self.clipB64 = clipB64
        self.axPressStatus = axPressStatus
        self.axStateChanged = axStateChanged
    }
}

struct ListeningModeSettings: Equatable, Sendable {
    static let defaultVoiceActivation = "smart"
    static let defaultWakeWord = "Hey ADK"

    let voiceActivation: String
    let wakeWord: String
    let pushToTalk: Bool
}

@MainActor
final class PairingViewModel: ObservableObject {
    @Published var code: String = "------"
    @Published var statusText: String = "Starting pairing handshake..."
    @Published var isError: Bool = false
    @Published var serverLabel: String = ""
}

/// Manages dual WebSocket connections (`/host` and `/frames`),
/// native pairing sheet, HMAC-SHA256 challenge auth, action dedupe/deadlines, drop-oldest frame
/// backpressure, and a 2-second server heartbeat watchdog.
@MainActor
final class HostClient: NSObject, NSWindowDelegate {
    static let serverHeartbeatTimeoutSeconds: TimeInterval = 2.0
    static let clientHeartbeatIntervalSeconds: TimeInterval = 1.0
    static let watchdogMaxTickDriftSeconds: TimeInterval = 1.0
    nonisolated static let maxInFlightAudioSends = 10
    static let maxSeenActionIds = 1024
    nonisolated static let frameBinaryPrefix: UInt8 = 0x02
    nonisolated static let frameWithHashBinaryPrefix: UInt8 = 0x03

    var onConnectionStateChanged: (@MainActor (HostConnectionState) -> Void)?
    var onExecuteAction: (@MainActor (ComputerUseAction) async -> ActionExecutionOutcome)?
    var onCaptureCropPHash: (@MainActor (_ normalizedX: Double, _ normalizedY: Double, _ displayId: UInt32?) async -> String)?
    var onLocateText: (@MainActor (_ query: String, _ displayId: UInt32?) async -> TextSnapResult?)?
    var onRequestFrame: (@MainActor () -> Void)?
    var onResumeRequested: (@MainActor () -> Void)?
    var onQueryFocusedAXInfo: (@Sendable () -> AXElementInfo?)?
    var onSettingsReceived: (@MainActor ([String: Any]) -> Void)?
    var onListeningModeUpdated: (@MainActor (ListeningModeSettings) -> Void)?
    var onOverlayMessage: (@MainActor (String) -> Void)?
    var onHudMessage: (@MainActor (String) -> Void)?
    var onServerError: (@MainActor (String) -> Void)?
    var onSessionActiveChanged: (@MainActor (Bool) -> Void)?
    var onSoftYieldActiveChanged: (@MainActor (Bool) -> Void)?
    var onServerModeChanged: (@MainActor (String) -> Void)?
    /// Returns `true` when the mic state transition was accepted by `VoiceLifecycleState`
    /// and should be forwarded to the HUD; `false` when ignored (e.g. stale mute during start).
    var onMicStateChanged: (@MainActor (Bool) -> Bool)?
    var onIncomingAudioPCM: (@MainActor (Data) -> Void)?
    var onAudioFlushRequested: (@MainActor () -> Void)?
    var defaultActionSpeed: ActionSpeed = .fast

    private(set) var connectionState: HostConnectionState = .disconnected(nil) {
        didSet {
            if oldValue != connectionState {
                onConnectionStateChanged?(connectionState)
            }
        }
    }

    let serverURL: URL
    private let keychain: KeychainStore
    private let urlSession: URLSession

    private var credentials: PairingCredentials?
    private var isLocalMode: Bool = false
    private var hostSocket: URLSessionWebSocketTask?
    private var framesSocket: URLSessionWebSocketTask?
    private var isHostAuthenticated: Bool = false
    private var isFramesAuthenticated: Bool = false
    private var serverSupportsFrameHash: Bool = false

    // Heartbeat & reconnect timers.
    private var lastServerHeartbeat: TimeInterval = 0
    private var lastWatchdogTickUptime: TimeInterval = 0
    private var serverClockOffsetMs: Int64?
    // Thread-safe audio send state so 20ms audio packets bypass @MainActor hops.
    private final class AudioSendState: @unchecked Sendable {
        private let lock = NSLock()
        private var socket: URLSessionWebSocketTask?
        private var authenticated: Bool = false
        private var inFlight: Int = 0

        var inFlightCount: Int {
            lock.lock()
            defer { lock.unlock() }
            return inFlight
        }

        func update(socket: URLSessionWebSocketTask?, authenticated: Bool, resetInFlight: Bool = false) {
            lock.lock()
            self.socket = socket
            self.authenticated = authenticated
            if resetInFlight {
                self.inFlight = 0
            }
            lock.unlock()
        }

        func beginSend(maxInFlight: Int) -> URLSessionWebSocketTask? {
            lock.lock()
            defer { lock.unlock() }
            guard authenticated, let socket, inFlight < maxInFlight else {
                return nil
            }
            inFlight += 1
            return socket
        }

        func endSend(socket: URLSessionWebSocketTask) -> Bool {
            lock.lock()
            defer { lock.unlock() }
            guard self.socket === socket else {
                return false
            }
            inFlight = max(0, inFlight - 1)
            return true
        }
    }

    private nonisolated let audioSendState = AudioSendState()
    var debugInFlightAudioSends: Int { audioSendState.inFlightCount }
    private var watchdogTimer: Timer?
    private var heartbeatTimer: Timer?
    private var reconnectWorkItem: DispatchWorkItem?
    private var framesReconnectWorkItem: DispatchWorkItem?
    private var reconnectAttempt: Int = 0
    private var shouldStayConnected: Bool = false

    // Action dedupe and sequential execution queue.
    private var seenActionIds: Set<String> = []
    private var seenActionOrder: [String] = []
    private var pendingActions: [ComputerUseAction] = []
    private var activeActionId: String?
    private var activeActionTask: Task<Void, Never>?
    private var priorCanceledActionTask: Task<Void, Never>?
    private var activeActionToken: UInt64 = 0
    private var desiredMicMuted: Bool = true
    private var hasHudReady: Bool = false
    private var lastForwardedBannerKey: String?

    // Drop-oldest backpressure for binary frames.
    private static let frameAXQueryMinIntervalSeconds: TimeInterval = 0.20
    private static let frameSendWatchdogTimeoutSeconds: TimeInterval = 4.0
    private var pendingFrame: CapturedFrame?
    private var isSendingFrame: Bool = false
    private var frameSendStartedAt: TimeInterval = 0
    private var isFrameAXQueryInFlight: Bool = false
    private var lastFrameAXQueryUptime: TimeInterval = 0
    private var frameAXQueryGeneration: UInt64 = 0

    // Native pairing window & polling task.
    private var pairingWindow: NSWindow?
    private var pairingViewModel = PairingViewModel()
    private var pairingTask: Task<Void, Never>?

    init(serverURL: URL, keychain: KeychainStore) {
        self.serverURL = serverURL
        self.keychain = keychain
        let config = URLSessionConfiguration.default
        config.waitsForConnectivity = false
        config.timeoutIntervalForRequest = 15
        self.urlSession = URLSession(configuration: config)
        super.init()
    }

    /// Starts in standalone local mode with ephemeral in-memory credentials,
    /// skipping the 6-digit pairing sheet and Keychain completely.
    func startLocal(credentials: PairingCredentials) {
        self.isLocalMode = true
        self.credentials = credentials
        self.shouldStayConnected = true
        cancelPairingFlow()
        connectSockets()
    }

    func start(forcePair: Bool = false) {
        self.isLocalMode = false
        shouldStayConnected = true
        if forcePair {
            startPairingFlow()
            return
        }
        if let stored = try? keychain.load(for: serverURL) {
            credentials = stored
            connectSockets()
        } else {
            startPairingFlow()
        }
    }

    func stop() {
        shouldStayConnected = false
        desiredMicMuted = true
        hasHudReady = false
        lastForwardedBannerKey = nil
        pendingFrame = nil
        cancelPairingFlow()
        reconnectWorkItem?.cancel()
        reconnectWorkItem = nil
        let sentAborts = clearActionQueue(reason: "client stopped")
        teardownSockets(flushDelayMs: sentAborts ? 35 : 0)
        connectionState = .disconnected(nil)
    }

    // MARK: - Pairing Handshake

    func startPairingFlow() {
        cancelPairingFlow()
        teardownSockets()
        connectionState = .pairing

        pairingViewModel.serverLabel = serverURL.absoluteString
        pairingViewModel.code = "------"
        pairingViewModel.statusText = "Requesting pairing code from server..."
        pairingViewModel.isError = false
        showPairingWindow()

        pairingTask = Task { [weak self] in
            guard let self else { return }
            await self.runPairingHandshake()
        }
    }

    func cancelPairingFlow() {
        pairingTask?.cancel()
        pairingTask = nil
        pairingWindow?.delegate = nil
        pairingWindow?.close()
        pairingWindow = nil
    }

    func windowWillClose(_ notification: Notification) {
        guard let closing = notification.object as? NSWindow,
              closing === pairingWindow
        else {
            return
        }
        pairingTask?.cancel()
        pairingTask = nil
        pairingWindow?.delegate = nil
        pairingWindow = nil
        if case .pairing = connectionState {
            connectionState = .disconnected("Pairing canceled")
        }
    }

    private func showPairingWindow() {
        if let existing = pairingWindow {
            existing.makeKeyAndOrderFront(nil)
            NSApp.activate()
            return
        }
        let view = PairingSheetView(
            model: pairingViewModel,
            onRetry: { [weak self] in self?.startPairingFlow() },
            onCancel: { [weak self] in
                self?.cancelPairingFlow()
                self?.connectionState = .disconnected("Pairing canceled")
            }
        )
        let hosting = NSHostingController(rootView: view)
        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 400, height: 280),
            styleMask: [.titled, .closable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.title = "Pair ADK Computer Use"
        window.titlebarAppearsTransparent = true
        window.isReleasedWhenClosed = false
        window.delegate = self
        window.contentViewController = hosting
        window.center()
        window.makeKeyAndOrderFront(nil)
        NSApp.activate()
        pairingWindow = window
    }

    private func runPairingHandshake() async {
        guard let startURL = endpointURL(path: "/api/pair/start") else {
            pairingViewModel.statusText = "Invalid server URL."
            pairingViewModel.isError = true
            return
        }

        var request = URLRequest(url: startURL)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        let body: [String: String] = [
            "device_name": Host.current().localizedName ?? "Mac",
            "platform": "macos",
            "version": "0.1.0",
        ]
        request.httpBody = Self.safeJSONData(body)

        do {
            let (data, response) = try await urlSession.data(for: request)
            guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode),
                  let json = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let pairId = json["pair_id"] as? String,
                  let code = json["code"] as? String
            else {
                pairingViewModel.statusText = "Server did not return a pairing code. Is the ADK Computer Use server running?"
                pairingViewModel.isError = true
                return
            }

            pairingViewModel.code = code
            pairingViewModel.statusText = "Enter this 6-digit code in the ADK Computer Use Control Center to pair this Mac."
            pairingViewModel.isError = false

            try await pollPairingStatus(pairId: pairId)
        } catch is CancellationError {
            return
        } catch {
            pairingViewModel.statusText = "Could not reach \(serverURL.absoluteString): \(error.localizedDescription)"
            pairingViewModel.isError = true
        }
    }

    private func pollPairingStatus(pairId: String) async throws {
        let encodedId = pairId.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? pairId
        let pollPathURL = endpointURL(path: "/api/pair/poll/\(encodedId)")
        var statusComponents = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        statusComponents?.path = "/api/pair/status"
        statusComponents?.queryItems = [URLQueryItem(name: "pair_id", value: pairId)]
        let statusQueryURL = statusComponents?.url
        guard let primaryURL = pollPathURL ?? statusQueryURL else { return }

        var useStatusFallback = (pollPathURL == nil)

        while !Task.isCancelled {
            try await Task.sleep(nanoseconds: 1_000_000_000)
            let targetURL = (useStatusFallback ? statusQueryURL : primaryURL) ?? primaryURL
            let (data, response) = try await urlSession.data(from: targetURL)
            guard let http = response as? HTTPURLResponse else { continue }
            if (http.statusCode == 404 || http.statusCode == 405), !useStatusFallback, let fallback = statusQueryURL {
                // Fall back to `/api/pair/status?pair_id=...` if `/api/pair/poll/{id}` is not mounted.
                let (fbData, fbResp) = try await urlSession.data(from: fallback)
                if let fbHttp = fbResp as? HTTPURLResponse, (200..<300).contains(fbHttp.statusCode) {
                    useStatusFallback = true
                    if handlePairingPollResponse(data: fbData) {
                        return
                    }
                    continue
                }
                pairingViewModel.statusText = "Pairing code expired. Click Retry to generate a new code."
                pairingViewModel.isError = true
                return
            }
            if http.statusCode == 404 || http.statusCode == 410 {
                pairingViewModel.statusText = "Pairing code expired. Click Retry to generate a new code."
                pairingViewModel.isError = true
                return
            }
            guard (200..<300).contains(http.statusCode) else {
                continue
            }
            if handlePairingPollResponse(data: data) {
                return
            }
        }
    }

    private func handlePairingPollResponse(data: Data) -> Bool {
        guard let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let status = json["status"] as? String
        else {
            return false
        }

        if (status == "paired" || status == "approved"),
           let hostId = json["host_id"] as? String,
           let secret = (json["secret"] as? String) ?? (json["token"] as? String)
        {
            let creds = PairingCredentials(hostId: hostId, secret: secret)
            try? keychain.save(creds, for: serverURL)
            self.credentials = creds
            pairingViewModel.statusText = "Paired! Connecting..."
            pairingWindow?.delegate = nil
            pairingWindow?.close()
            pairingWindow = nil
            connectSockets()
            return true
        } else if status == "expired" || status == "rejected" {
            pairingViewModel.statusText = "Pairing \(status). Click Retry to try again."
            pairingViewModel.isError = true
            return true
        }
        return false
    }

    // MARK: - Dual WebSocket Lifecycle

    private func connectSockets() {
        reconnectWorkItem?.cancel()
        reconnectWorkItem = nil
        guard shouldStayConnected, let creds = credentials else { return }
        teardownSockets()

        guard let hostWSURL = websocketURL(path: "/host") else {
            connectionState = .disconnected("Invalid WebSocket URL")
            return
        }

        connectionState = .connecting
        var hostRequest = URLRequest(url: hostWSURL)
        hostRequest.setValue(creds.hostId, forHTTPHeaderField: "X-ADK-CU-Host-Id")
        let socket = urlSession.webSocketTask(with: hostRequest)
        self.hostSocket = socket
        audioSendState.update(socket: socket, authenticated: false, resetInFlight: true)
        socket.resume()

        connectionState = .authenticating
        sendHello(on: socket, creds: creds, includeDisplays: true)
        receiveLoop(on: socket, isFramesSocket: false)
    }

    private func connectFramesSocket() {
        guard shouldStayConnected, let creds = credentials,
              let framesWSURL = websocketURL(path: "/frames")
        else {
            return
        }

        framesSocket?.cancel(with: .goingAway, reason: nil)
        isFramesAuthenticated = false
        serverSupportsFrameHash = false
        isSendingFrame = false
        frameSendStartedAt = 0

        var req = URLRequest(url: framesWSURL)
        req.setValue(creds.hostId, forHTTPHeaderField: "X-ADK-CU-Host-Id")
        let socket = urlSession.webSocketTask(with: req)
        self.framesSocket = socket
        socket.resume()

        sendHello(on: socket, creds: creds, includeDisplays: false)
        receiveLoop(on: socket, isFramesSocket: true)
    }

    private func teardownSockets(flushDelayMs: Int = 0) {
        stopHeartbeatAndWatchdog()
        framesReconnectWorkItem?.cancel()
        framesReconnectWorkItem = nil
        isHostAuthenticated = false
        isFramesAuthenticated = false
        serverSupportsFrameHash = false
        isSendingFrame = false
        frameSendStartedAt = 0
        serverClockOffsetMs = nil
        frameAXQueryGeneration &+= 1
        isFrameAXQueryInFlight = false
        lastFrameAXQueryUptime = 0
        lastForwardedBannerKey = nil

        let closingHostSocket = hostSocket
        hostSocket = nil
        audioSendState.update(socket: nil, authenticated: false, resetInFlight: true)
        if let closingHostSocket {
            if flushDelayMs > 0 {
                // Give just-enqueued abort action_result frames a bounded moment to flush
                // before canceling the detached socket so the server receives them cleanly.
                DispatchQueue.main.asyncAfter(deadline: .now() + .milliseconds(flushDelayMs)) {
                    closingHostSocket.cancel(with: .goingAway, reason: nil)
                }
            } else {
                closingHostSocket.cancel(with: .goingAway, reason: nil)
            }
        }
        framesSocket?.cancel(with: .goingAway, reason: nil)
        framesSocket = nil
        onSessionActiveChanged?(false)
    }

    private func scheduleReconnect(reason: String) {
        let sentAborts = clearActionQueue(reason: reason)
        teardownSockets(flushDelayMs: sentAborts ? 35 : 0)

        guard shouldStayConnected else {
            connectionState = .disconnected(reason)
            return
        }
        reconnectWorkItem?.cancel()
        reconnectAttempt += 1
        connectionState = .reconnecting(attempt: reconnectAttempt, reason: reason)
        let baseDelay = min(10.0, pow(2.0, Double(min(reconnectAttempt - 1, 4))))
        let delay = baseDelay * Double.random(in: 0.8...1.2)
        let work = DispatchWorkItem { [weak self] in
            Task { @MainActor [weak self] in
                self?.connectSockets()
            }
        }
        reconnectWorkItem = work
        DispatchQueue.main.asyncAfter(deadline: .now() + delay, execute: work)
    }

    // MARK: - Heartbeat & 2-Second Server Watchdog

    private func startHeartbeatAndWatchdog() {
        stopHeartbeatAndWatchdog()
        let now = ProcessInfo.processInfo.systemUptime
        lastServerHeartbeat = now
        lastWatchdogTickUptime = now

        let hbTimer = Timer(
            timeInterval: Self.clientHeartbeatIntervalSeconds,
            repeats: true
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.sendControlJSON([
                    "type": "heartbeat",
                    "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
                ])
                self?.checkFrameSendWatchdog()
            }
        }
        RunLoop.main.add(hbTimer, forMode: .common)
        heartbeatTimer = hbTimer

        let wdTimer = Timer(timeInterval: 0.25, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.checkServerHeartbeatWatchdog()
            }
        }
        RunLoop.main.add(wdTimer, forMode: .common)
        watchdogTimer = wdTimer
    }

    private func stopHeartbeatAndWatchdog() {
        heartbeatTimer?.invalidate()
        heartbeatTimer = nil
        watchdogTimer?.invalidate()
        watchdogTimer = nil
        lastWatchdogTickUptime = 0
    }

    private func checkServerHeartbeatWatchdog() {
        guard isHostAuthenticated else { return }
        let now = ProcessInfo.processInfo.systemUptime
        let tickDrift = lastWatchdogTickUptime > 0 ? (now - lastWatchdogTickUptime) : 0
        lastWatchdogTickUptime = now
        if tickDrift > Self.watchdogMaxTickDriftSeconds {
            // Main thread was stalled (or Mac woke from sleep): refresh heartbeat instead
            // of falsely tearing down a healthy connection.
            lastServerHeartbeat = now
            return
        }
        let silence = now - lastServerHeartbeat
        if silence > Self.serverHeartbeatTimeoutSeconds {
            // Drop local queue immediately when server goes quiet for >2s.
            scheduleReconnect(reason: "Server heartbeat timeout (>2s)")
        }
    }

    // MARK: - Receive Loop & Protocol Dispatch

    private func receiveLoop(on socket: URLSessionWebSocketTask, isFramesSocket: Bool) {
        socket.receive { [weak self] result in
            Task { @MainActor [weak self] in
                guard let self else { return }
                let expected = isFramesSocket ? self.framesSocket : self.hostSocket
                guard socket === expected else { return }

                switch result {
                case .success(let message):
                    self.handleSocketMessage(message, socket: socket, isFramesSocket: isFramesSocket)
                    self.receiveLoop(on: socket, isFramesSocket: isFramesSocket)

                case .failure(let error):
                    if isFramesSocket {
                        self.isFramesAuthenticated = false
                        self.serverSupportsFrameHash = false
                        self.isSendingFrame = false
                        self.frameSendStartedAt = 0
                        if self.shouldStayConnected && self.isHostAuthenticated {
                            self.framesReconnectWorkItem?.cancel()
                            let work = DispatchWorkItem { [weak self] in
                                Task { @MainActor [weak self] in
                                    guard let self, self.shouldStayConnected, self.isHostAuthenticated else { return }
                                    self.connectFramesSocket()
                                }
                            }
                            self.framesReconnectWorkItem = work
                            DispatchQueue.main.asyncAfter(deadline: .now() + 1.0, execute: work)
                        }
                    } else {
                        self.scheduleReconnect(reason: error.localizedDescription)
                    }
                }
            }
        }
    }

    private func handleSocketMessage(
        _ message: URLSessionWebSocketTask.Message,
        socket: URLSessionWebSocketTask,
        isFramesSocket: Bool
    ) {
        if !isFramesSocket {
            lastServerHeartbeat = ProcessInfo.processInfo.systemUptime
        }

        switch message {
        case .string(let text):
            handleControlText(text, socket: socket, isFramesSocket: isFramesSocket)

        case .data(let data):
            guard !isFramesSocket, !data.isEmpty else { return }
            // Incoming binary audio on /host (strip optional 0x01/0x02 tag byte).
            if data.count > 1 && (data[0] == 0x01 || data[0] == 0x02) && ((data.count - 1) % 2 == 0) {
                onIncomingAudioPCM?(data.dropFirst())
            } else {
                onIncomingAudioPCM?(data)
            }

        @unknown default:
            break
        }
    }

    private func handleControlText(
        _ text: String,
        socket: URLSessionWebSocketTask,
        isFramesSocket: Bool
    ) {
        guard let data = text.data(using: .utf8),
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let type = json["type"] as? String
        else {
            return
        }

        switch type {
        case "challenge":
            guard let challenge = (json["challenge"] as? String) ?? (json["nonce"] as? String),
                  let creds = credentials
            else {
                return
            }
            let signature = KeychainStore.signChallenge(
                challenge,
                secret: creds.secret,
                hostId: creds.hostId
            )
            sendJSON([
                "type": "auth",
                "host_id": creds.hostId,
                "signature": signature,
            ], on: socket)

        case "auth_ok":
            if isFramesSocket {
                isFramesAuthenticated = true
                serverSupportsFrameHash = (json["frame_hash"] as? Bool) == true
                pumpNextFrame()
            } else {
                isHostAuthenticated = true
                audioSendState.update(socket: hostSocket, authenticated: true, resetInFlight: true)
                reconnectAttempt = 0
                updateServerClockOffset(from: json)
                let shouldResendUnmute = !desiredMicMuted
                let sessionId = (json["session_id"] as? String) ?? "default"
                // Apply initial server settings (voice_output, push_to_talk, voice_activation,
                // wake_word, background_ax) BEFORE emitting `.connected` so `maybeAutoStartVoice()`
                // starts `AudioEngine` once with the final playback/PTT settings instead of racing.
                if let settingsObj = json["settings"] as? [String: Any] {
                    dispatchSettingsPayload(settingsObj)
                }
                connectionState = .connected(sessionId: sessionId)
                startHeartbeatAndWatchdog()
                connectFramesSocket()
                if hasHudReady {
                    sendControlJSON([
                        "type": "hud_ready",
                        "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
                    ])
                }
                if shouldResendUnmute && !desiredMicMuted {
                    sendMicToggle(muted: false)
                }
            }

        case "auth_error":
            if isLocalMode {
                shouldStayConnected = false
                let reason = (json["error"] as? String) ?? "Local server authentication failed"
                clearActionQueue(reason: reason)
                teardownSockets()
                connectionState = .disconnected(reason)
            } else {
                try? keychain.delete(for: serverURL)
                credentials = nil
                startPairingFlow()
            }

        case "heartbeat", "ping":
            if !isFramesSocket {
                updateServerClockOffset(from: json)
                sendControlJSON([
                    "type": "pong",
                    "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
                ])
            }

        case "pong":
            if !isFramesSocket {
                updateServerClockOffset(from: json)
            }

        case "session_state":
            guard !isFramesSocket else { return }
            if let active = (json["active"] as? Bool) ?? (json["session_active"] as? Bool) {
                if !active {
                    desiredMicMuted = true
                }
                onSessionActiveChanged?(active)
            }
            onHudMessage?(text)

        case "state":
            guard !isFramesSocket else { return }
            onSoftYieldActiveChanged?((json["soft_yield_active"] as? Bool) ?? false)
            if let active = json["session_active"] as? Bool {
                onSessionActiveChanged?(active)
            }
            if let mode = json["mode"] as? String {
                onServerModeChanged?(mode)
            }
            onHudMessage?(text)

        case "emergency_stop":
            guard !isFramesSocket else { return }
            clearActionQueue(reason: "emergency stop")
            onSoftYieldActiveChanged?(false)
            onServerModeChanged?("idle")
            onHudMessage?(text)

        case "mic_state":
            guard !isFramesSocket else { return }
            if (json["starting"] as? Bool) == true {
                onHudMessage?(text)
                return
            }
            if let muted = json["muted"] as? Bool {
                let accepted = onMicStateChanged?(muted) ?? true
                if accepted {
                    desiredMicMuted = muted
                    onHudMessage?(text)
                }
            }

        case "action":
            guard !isFramesSocket else { return }
            let envelopeTtlMs = ComputerUseAction.parseInt64(json["ttl_ms"])
            if let commandObj = json["command"] as? [String: Any],
               let action = ComputerUseAction.parse(
                   from: commandObj,
                   isCommandEnvelope: true,
                   defaultPace: defaultActionSpeed,
                   envelopeTtlMs: envelopeTtlMs
               )
            {
                enqueueAction(action)
            } else if let actionObj = json["action"] as? [String: Any],
                      let action = ComputerUseAction.parse(
                          from: actionObj,
                          isCommandEnvelope: false,
                          defaultPace: defaultActionSpeed,
                          envelopeTtlMs: envelopeTtlMs
                      )
            {
                enqueueAction(action)
            } else if let action = ComputerUseAction.parse(
                from: json,
                isCommandEnvelope: false,
                defaultPace: defaultActionSpeed,
                envelopeTtlMs: envelopeTtlMs
            ) {
                enqueueAction(action)
            }

        case "cancel_action":
            guard !isFramesSocket else { return }
            if let cancelId = (json["action_id"] as? String) ?? (json["id"] as? String), !cancelId.isEmpty {
                let beforeCount = pendingActions.count
                pendingActions.removeAll { $0.id == cancelId }
                if pendingActions.count < beforeCount {
                    sendActionResult(id: cancelId, ok: false, error: "canceled by server")
                } else if activeActionId == cancelId {
                    activeActionTask?.cancel()
                }
            }

        case "cancel_actions", "clear_queue":
            clearActionQueue(reason: "canceled by server")

        case "capture_crop_phash":
            guard !isFramesSocket else { return }
            let reqId = (json["request_id"] as? String) ?? (json["id"] as? String) ?? ""
            guard !reqId.isEmpty,
                  let rawX = Self.numberDouble(json["x"]),
                  let rawY = Self.numberDouble(json["y"])
            else {
                return
            }
            let normX = min(max(rawX / 1000.0, 0.0), 1.0)
            let normY = min(max(rawY / 1000.0, 0.0), 1.0)
            let displayId = Self.numberInt(json["display_id"]).map { UInt32(clamping: $0) }
            Task { @MainActor [weak self] in
                guard let self else { return }
                let phash = await self.onCaptureCropPHash?(normX, normY, displayId) ?? ""
                self.sendCropPHash(requestId: reqId, phash: phash)
            }

        case "request_frame":
            guard !isFramesSocket else { return }
            onRequestFrame?()

        case "resume":
            guard !isFramesSocket else { return }
            onResumeRequested?()

        case "locate_text":
            guard !isFramesSocket else { return }
            let reqId = (json["request_id"] as? String) ?? (json["id"] as? String) ?? ""
            guard !reqId.isEmpty else { return }
            let query = (json["query"] as? String) ?? (json["text"] as? String) ?? ""
            let displayId = Self.numberInt(json["display_id"]).map { UInt32(clamping: $0) }
            Task { @MainActor [weak self] in
                guard let self else { return }
                let startTime = ProcessInfo.processInfo.systemUptime
                let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines)
                let result: TextSnapResult?
                if trimmed.isEmpty {
                    result = nil
                } else {
                    result = await self.onLocateText?(trimmed, displayId)
                }
                let elapsedMs = (ProcessInfo.processInfo.systemUptime - startTime) * 1000.0
                self.sendLocateTextResult(
                    requestId: reqId,
                    result: result,
                    fallbackLatencyMs: elapsedMs
                )
            }

        case "settings":
            guard !isFramesSocket else { return }
            dispatchSettingsPayload(json)
            onHudMessage?(text)

        case "ready", "hud_ready":
            guard !isFramesSocket else { return }
            if let settingsObj = json["settings"] as? [String: Any] {
                dispatchSettingsPayload(settingsObj)
            }
            onHudMessage?(text)

        case "safety",
             "safety_resolved",
             "safety_state",
             "transcript",
             "interrupted",
             "fastpath",
             "ambient_ignored",
             "memory_proposal",
             "session_timer",
             "clip_saved",
             "permissions",
             "capture_error",
             "injection_denied",
             "connection_state",
             "reactive_funnel",
             "status_pulse":
            guard !isFramesSocket else { return }
            onHudMessage?(text)

        case "error":
            guard !isFramesSocket else { return }
            let message = (json["message"] as? String) ?? (json["error"] as? String) ?? ""
            onServerError?(message)
            onHudMessage?(text)

        case "overlay":
            guard !isFramesSocket else { return }
            if let payload = json["payload"],
               let payloadData = Self.safeJSONData(payload),
               let payloadStr = String(data: payloadData, encoding: .utf8)
            {
                onOverlayMessage?(payloadStr)
            } else {
                onOverlayMessage?(text)
            }
            forwardOverlayBannerToHudIfNeeded(from: json)

        case "show_numbers":
            guard !isFramesSocket else { return }
            onOverlayMessage?(text)

        case "hud":
            if let payloadDict = json["payload"] as? [String: Any] {
                let payloadType = payloadDict["type"] as? String
                if payloadType == "settings" {
                    dispatchSettingsPayload(payloadDict)
                } else if let nestedSettings = payloadDict["settings"] as? [String: Any] {
                    dispatchSettingsPayload(nestedSettings)
                }
                if payloadType == "state" {
                    onSoftYieldActiveChanged?((payloadDict["soft_yield_active"] as? Bool) ?? false)
                    if let active = payloadDict["session_active"] as? Bool {
                        onSessionActiveChanged?(active)
                    }
                    if let mode = payloadDict["mode"] as? String {
                        onServerModeChanged?(mode)
                    }
                } else if payloadType == "emergency_stop" {
                    clearActionQueue(reason: "emergency stop")
                    onSoftYieldActiveChanged?(false)
                    onServerModeChanged?("idle")
                }
                if payloadType == "mic_state" {
                    if (payloadDict["starting"] as? Bool) == true {
                        if let payloadData = Self.safeJSONData(payloadDict),
                           let payloadStr = String(data: payloadData, encoding: .utf8)
                        {
                            onHudMessage?(payloadStr)
                        } else {
                            onHudMessage?(text)
                        }
                        return
                    }
                    if let muted = payloadDict["muted"] as? Bool {
                        let accepted = onMicStateChanged?(muted) ?? true
                        if accepted {
                            desiredMicMuted = muted
                            if let payloadData = Self.safeJSONData(payloadDict),
                               let payloadStr = String(data: payloadData, encoding: .utf8)
                            {
                                onHudMessage?(payloadStr)
                            } else {
                                onHudMessage?(text)
                            }
                        }
                        return
                    }
                }
                if let payloadData = Self.safeJSONData(payloadDict),
                   let payloadStr = String(data: payloadData, encoding: .utf8)
                {
                    onHudMessage?(payloadStr)
                } else {
                    onHudMessage?(text)
                }
            } else if let payload = json["payload"],
                      let payloadData = Self.safeJSONData(payload),
                      let payloadStr = String(data: payloadData, encoding: .utf8)
            {
                onHudMessage?(payloadStr)
            } else {
                onHudMessage?(text)
            }

        case "audio_flush", "barge_in":
            onAudioFlushRequested?()

        default:
            break
        }
    }

    // MARK: - Action Queue (Dedupe + Deadline Enforcement)

    private func enqueueAction(_ action: ComputerUseAction) {
        // Dedupe by action id, replying with an error so server SendAction never hangs.
        if seenActionIds.contains(action.id) {
            sendActionResult(id: action.id, ok: false, error: "duplicate action id: \(action.id)")
            return
        }
        seenActionIds.insert(action.id)
        seenActionOrder.append(action.id)
        if seenActionOrder.count > Self.maxSeenActionIds {
            let evicted = seenActionOrder.removeFirst()
            seenActionIds.remove(evicted)
        }

        // Drop immediately if past relative ttl_ms or clock-skew-adjusted deadline_ms.
        if isActionExpired(action) {
            sendActionResult(id: action.id, ok: false, error: "expired: action passed deadline_ms before execution.")
            return
        }

        pendingActions.append(action)
        pumpActionQueue()
    }

    private func updateServerClockOffset(from json: [String: Any]) {
        guard let raw = (json["server_time_ms"] as? NSNumber)
            ?? (json["server_ts_ms"] as? NSNumber)
            ?? (json["ts_ms"] as? NSNumber),
              CFGetTypeID(raw) != CFBooleanGetTypeID()
        else {
            return
        }
        let serverMs = raw.int64Value
        guard serverMs > 0 else { return }
        let localMs = Int64(Date().timeIntervalSince1970 * 1000)
        serverClockOffsetMs = serverMs - localMs
    }

    func isActionExpired(_ action: ComputerUseAction) -> Bool {
        if let ttlMs = action.ttlMs {
            if ttlMs <= 0 {
                return true
            }
            let elapsedMs = Int64((ProcessInfo.processInfo.systemUptime - action.receivedUptime) * 1000.0)
            return elapsedMs > ttlMs
        }
        if let deadline = action.deadlineMs, deadline > 0 {
            let localMs = Int64(Date().timeIntervalSince1970 * 1000)
            let adjustedNowMs = localMs + (serverClockOffsetMs ?? 0)
            return adjustedNowMs > deadline
        }
        return false
    }

    @discardableResult
    func clearActionQueue(reason: String) -> Bool {
        let dropped = pendingActions
        pendingActions.removeAll()
        let canceledActiveId = activeActionId
        if let running = activeActionTask {
            running.cancel()
            priorCanceledActionTask = running
        }
        activeActionToken &+= 1
        activeActionTask = nil
        activeActionId = nil
        var sentAny = false
        if let canceledActiveId {
            sendActionResult(id: canceledActiveId, ok: false, error: "aborted: \(reason)")
            sentAny = true
        }
        for action in dropped {
            sendActionResult(id: action.id, ok: false, error: "aborted: \(reason)")
            sentAny = true
        }
        return sentAny
    }

    private func pumpActionQueue() {
        guard activeActionTask == nil, !pendingActions.isEmpty else { return }
        let next = pendingActions.removeFirst()

        if isActionExpired(next) {
            sendActionResult(id: next.id, ok: false, error: "expired: action passed deadline_ms in queue.")
            pumpActionQueue()
            return
        }

        activeActionToken &+= 1
        let token = activeActionToken
        activeActionId = next.id
        let priorTask = priorCanceledActionTask
        priorCanceledActionTask = nil

        activeActionTask = Task { [weak self] in
            guard let self else { return }
            if let priorTask {
                await priorTask.value
                guard self.activeActionToken == token else { return }
            }

            let outcome: ActionExecutionOutcome
            if Task.isCancelled {
                outcome = ActionExecutionOutcome(ok: false, error: "canceled by server", latencyMs: 0, postPhash: "")
            } else if let executor = self.onExecuteAction {
                outcome = await executor(next)
            } else {
                outcome = ActionExecutionOutcome(ok: false, error: "No action executor configured.", latencyMs: 0, postPhash: "")
            }

            guard self.activeActionToken == token else { return }
            self.sendActionResult(
                id: next.id,
                ok: outcome.ok,
                error: outcome.error,
                latencyMs: outcome.latencyMs,
                postPhash: outcome.postPhash,
                axInfo: outcome.axInfo,
                clipPath: outcome.clipPath,
                clipB64: outcome.clipB64,
                axPressStatus: outcome.axPressStatus,
                axStateChanged: outcome.axStateChanged,
                prePhash: outcome.prePhash
            )
            self.activeActionTask = nil
            self.activeActionId = nil
            self.pumpActionQueue()
        }
    }

    // MARK: - Outgoing Control, Audio & Drop-Oldest Frames

    func sendSessionStart(textOnly: Bool = false) {
        sendControlJSON([
            "type": "session_start",
            "text_only": textOnly,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendSessionStop() {
        desiredMicMuted = true
        clearActionQueue(reason: "session stopped")
        sendControlJSON([
            "type": "session_stop",
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendMicToggle(muted: Bool) {
        desiredMicMuted = muted
        sendControlJSON([
            "type": "mic_toggle",
            "muted": muted,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    /// Resets cached desired mic state to muted without transmitting a control frame
    /// (used on disconnect / session teardown so reconnects never auto-unmute stale state).
    func resetDesiredMicMuted() {
        desiredMicMuted = true
    }

    func sendUserText(_ text: String) {
        let clean = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !clean.isEmpty else { return }
        sendControlJSON([
            "type": "user_text",
            "text": clean,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendReviewCancel(actionId: String) {
        guard !actionId.isEmpty else { return }
        sendControlJSON([
            "type": "review_cancel",
            "action_id": actionId,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendReviewSkip(actionId: String, physical: Bool = true) {
        guard !actionId.isEmpty else { return }
        sendControlJSON([
            "type": "review_skip",
            "action_id": actionId,
            "physical": physical,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendCropPHash(requestId: String, phash: String) {
        sendControlJSON([
            "type": "crop_phash",
            "request_id": requestId,
            "phash": phash,
        ])
    }

    func sendLocateTextResult(
        requestId: String,
        result: TextSnapResult?,
        fallbackLatencyMs: Double = 0
    ) {
        var msg: [String: Any] = [
            "type": "locate_text_result",
            "request_id": requestId,
            "found": result?.found ?? false,
            "x": result?.x ?? 0,
            "y": result?.y ?? 0,
            "confidence": Double(result?.confidence ?? 0),
            "latency_ms": result?.latencyMs ?? fallbackLatencyMs,
        ]
        if let matched = result?.matchedText, !matched.isEmpty {
            msg["matched_text"] = matched
        }
        if let candidates = result?.candidates, !candidates.isEmpty {
            msg["candidates"] = candidates.map { c in
                [
                    "x": c.x,
                    "y": c.y,
                    "text": c.matchedText,
                    "quadrant": c.quadrant,
                    "confidence": Double(c.confidence),
                ] as [String: Any]
            }
        }
        sendControlJSON(msg)
    }

    static func parseListeningModeSettings(from settings: [String: Any]) -> ListeningModeSettings? {
        let hasListeningField = settings["voice_activation"] != nil
            || settings["wake_word"] != nil
            || settings["push_to_talk"] != nil
        guard hasListeningField else { return nil }

        let rawVoiceActivation = (settings["voice_activation"] as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        let voiceActivation = (rawVoiceActivation?.isEmpty == false)
            ? rawVoiceActivation!
            : ListeningModeSettings.defaultVoiceActivation

        let rawWakeWord = (settings["wake_word"] as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines)
        let wakeWord = (rawWakeWord?.isEmpty == false)
            ? rawWakeWord!
            : ListeningModeSettings.defaultWakeWord

        let pushToTalk = (settings["push_to_talk"] as? Bool) ?? false

        return ListeningModeSettings(
            voiceActivation: voiceActivation,
            wakeWord: wakeWord,
            pushToTalk: pushToTalk
        )
    }

    static func readLocalAdminToken() -> String? {
        let env = ProcessInfo.processInfo.environment
        if let envToken = env["ADK_COMPUTER_USE_ADMIN_TOKEN"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !envToken.isEmpty
        {
            return envToken
        }
        var candidateDirs: [URL] = []
        if let rawDir = env["ADK_COMPUTER_USE_DATA_DIR"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !rawDir.isEmpty
        {
            candidateDirs.append(
                URL(fileURLWithPath: (rawDir as NSString).expandingTildeInPath, isDirectory: true)
            )
        } else if let xdg = env["XDG_DATA_HOME"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
                  !xdg.isEmpty
        {
            candidateDirs.append(
                URL(fileURLWithPath: (xdg as NSString).expandingTildeInPath, isDirectory: true)
                    .appendingPathComponent("adk-computer-use", isDirectory: true)
            )
        }
        let defaultDir = LocalServerManager.serverDataDirectoryURL
        if !candidateDirs.contains(defaultDir) {
            candidateDirs.append(defaultDir)
        }
        for dir in candidateDirs {
            let tokenURL = dir.appendingPathComponent("admin_token", isDirectory: false)
            if let data = try? Data(contentsOf: tokenURL),
               let raw = String(data: data, encoding: .utf8)
            {
                let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
                if !trimmed.isEmpty {
                    return trimmed
                }
            }
        }
        return nil
    }

    private static func isLoopbackHost(_ url: URL) -> Bool {
        guard let host = url.host?.lowercased() else { return false }
        return host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]"
    }

    /// Persists the chosen listening mode (`smart`, `wake_word`, or `push_to_talk`)
    /// to the Go server via `PATCH /api/settings` with local admin token auth.
    @discardableResult
    func applyListeningMode(
        _ mode: VoiceListeningMode,
        wakeWord: String? = nil
    ) async -> Bool {
        var payload: [String: Any] = [
            "voice_activation": mode.serverVoiceActivation,
            "push_to_talk": mode.serverPushToTalk,
        ]
        if let rawWake = wakeWord?.trimmingCharacters(in: .whitespacesAndNewlines),
           !rawWake.isEmpty
        {
            payload["wake_word"] = rawWake
        }
        return await patchSettings(payload)
    }

    /// Persists the chosen pointer/typing cadence (`fast`, `balanced`, or `deliberate`)
    /// to the Go server via `PATCH /api/settings` with local admin token auth.
    @discardableResult
    func applyActionSpeed(_ speed: ActionSpeed) async -> Bool {
        await patchSettings(["action_speed": speed.rawValue])
    }

    /// Persists initial model backend setup (`aistudio` or `vertex` with project and Live region)
    /// to the Go server via `PATCH /api/settings` with local admin token auth.
    @discardableResult
    func applyBackendSetup(
        backend: String,
        project: String? = nil,
        location: String? = nil
    ) async -> Bool {
        var payload: [String: Any] = ["backend": backend]
        if let rawProject = project?.trimmingCharacters(in: .whitespacesAndNewlines),
           !rawProject.isEmpty
        {
            payload["project"] = rawProject
        }
        if let rawLocation = location?.trimmingCharacters(in: .whitespacesAndNewlines),
           !rawLocation.isEmpty
        {
            payload["location"] = rawLocation
        }
        return await patchSettings(payload)
    }

    private func patchSettings(_ payload: [String: Any]) async -> Bool {
        guard let url = endpointURL(path: "/api/settings") else {
            return false
        }
        guard let body = Self.safeJSONData(payload) else {
            return false
        }

        var request = URLRequest(url: url)
        request.httpMethod = "PATCH"
        request.timeoutInterval = 5.0
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if Self.isLoopbackHost(url), let token = Self.readLocalAdminToken() {
            request.setValue(token, forHTTPHeaderField: "X-ADK-CU-Admin-Token")
        }
        request.httpBody = body

        do {
            let (_, response) = try await urlSession.data(for: request)
            guard let http = response as? HTTPURLResponse else { return false }
            return (200..<300).contains(http.statusCode)
        } catch {
            return false
        }
    }

    private func dispatchSettingsPayload(_ obj: [String: Any]) {
        let settings = (obj["settings"] as? [String: Any]) ?? obj
        onSettingsReceived?(settings)
        if let listening = Self.parseListeningModeSettings(from: settings) {
            onListeningModeUpdated?(listening)
        }
    }

    func sendAXInfo(_ info: AXElementInfo) {
        var msg: [String: Any] = [
            "type": "ax_info",
            "secure_input": info.isSecureField,
        ]
        if let app = info.focusedApp, !app.isEmpty {
            msg["focused_app"] = app
        }
        if let win = info.windowTitle, !win.isEmpty {
            msg["focused_window"] = win
        }
        if let role = info.role, !role.isEmpty {
            msg["ax_role"] = role
        }
        if let label = info.targetLabel, !label.isEmpty {
            msg["target_label"] = label
        }
        if let dialogText = info.dialogText, !dialogText.isEmpty {
            msg["dialog_text"] = dialogText
        }
        if let layer = info.layer, !layer.isEmpty {
            msg["layer"] = layer
        }
        sendControlJSON(msg)
    }

    func sendPreopenHint(_ hint: LocalSpeechFastpath.PreopenHint) {
        let appName = hint.appName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !appName.isEmpty else { return }
        var msg: [String: Any] = [
            "type": "preopen_hint",
            "app": appName,
            "app_name": appName,
            "bundle_id": hint.bundleId,
            "stable_ms": hint.stableMs,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ]
        if !hint.partialText.isEmpty {
            msg["partial_text"] = String(hint.partialText.prefix(160))
        }
        sendControlJSON(msg)
    }

    func sendSpeculativeVoiceText(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        sendControlJSON([
            "type": "speculative_voice_text",
            "text": trimmed,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendAXStatus(accessibility: String, enabled: Bool, detail: String? = nil) {
        var msg: [String: Any] = [
            "type": "ax_status",
            "accessibility": accessibility,
            "enabled": enabled,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ]
        if let detail, !detail.isEmpty {
            msg["detail"] = detail
        }
        sendControlJSON(msg)
    }

    func sendAXControlsSnapshot(_ snapshot: AXControlScanner.AXControlsSnapshot) {
        let encodedControls: [[String: Any]] = snapshot.controls
            .prefix(AXControlScanner.maxSnapshotControls)
            .map { control in
                var item: [String: Any] = [
                    "id": control.id,
                    "label": control.label,
                    "role": control.role,
                    "x": control.x,
                    "y": control.y,
                    "w": control.w,
                    "h": control.h,
                ]
                if let layer = control.layer, !layer.isEmpty {
                    item["layer"] = layer
                }
                if let dialogText = control.dialogText, !dialogText.isEmpty {
                    item["dialog_text"] = dialogText
                }
                return item
            }
        var msg: [String: Any] = [
            "type": "ax_controls_snapshot",
            "app": snapshot.app,
            "controls": encodedControls,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ]
        if let dialogText = snapshot.dialogText, !dialogText.isEmpty {
            msg["dialog_text"] = dialogText
        }
        if let topLayer = snapshot.controls.first(where: { $0.layer != nil })?.layer, !topLayer.isEmpty {
            msg["layer"] = topLayer
        }
        if let cursor = snapshot.cursor {
            msg["cursor_x"] = cursor.x
            msg["cursor_y"] = cursor.y
            if !cursor.role.isEmpty {
                msg["cursor_role"] = cursor.role
            }
            if !cursor.label.isEmpty {
                msg["cursor_label"] = cursor.label
            }
        }
        sendControlJSON(msg)
    }

    func sendHudReady() {
        hasHudReady = true
        lastForwardedBannerKey = nil
        sendControlJSON([
            "type": "hud_ready",
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendOverlayClear(ids: [String]) {
        let cleanIds = ids
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
        guard !cleanIds.isEmpty else { return }
        if cleanIds.contains("banner") {
            lastForwardedBannerKey = nil
        }
        sendControlJSON([
            "type": "overlay_clear",
            "ids": cleanIds,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendComposerFocus() {
        sendControlJSON([
            "type": "composer_focus",
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendOSReactiveEvent(
        source: String,
        kind: String,
        priority: Int,
        dedupeKey: String,
        payload: [String: Any]
    ) {
        let cleanSource = source.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanKind = kind.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !cleanSource.isEmpty, !cleanKind.isEmpty else { return }
        sendControlJSON([
            "type": "os_reactive_event",
            "source": cleanSource,
            "kind": cleanKind,
            "priority": min(max(priority, 1), 100),
            "dedupe_key": dedupeKey,
            "payload": payload,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendEmergencyStop() {
        desiredMicMuted = true
        clearActionQueue(reason: "emergency stop (Esc x2)")
        sendControlJSON([
            "type": "emergency_stop",
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendConfirmResponse(confirmId: String, approved: Bool, physical: Bool) {
        sendControlJSON([
            "type": "confirm_respond",
            "action_id": confirmId,
            "id": confirmId,
            "allow": approved,
            "approved": approved,
            "physical": physical,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ])
    }

    func sendSafetyStatus(_ status: SafetyStatus, reason: String? = nil) {
        var msg: [String: Any] = [
            "type": "safety_state",
            "state": status.state.rawValue,
            "secure_input_enabled": status.secureInputEnabled,
            "screen_locked": status.screenLocked,
            "ts_ms": Int64(Date().timeIntervalSince1970 * 1000),
        ]
        if let reason, !reason.isEmpty {
            msg["reason"] = reason
        }
        sendControlJSON(msg)
    }

    func sendPermissions(_ snapshot: PermissionSnapshot) {
        sendControlJSON([
            "type": "permissions_state",
            "screen_recording": snapshot.screenRecording.rawValue,
            "accessibility": snapshot.accessibility.rawValue,
            "microphone": snapshot.microphone.rawValue,
            "shortcut_configured": snapshot.shortcutConfigured,
            "current_step": snapshot.currentStep.rawValue,
        ])
    }

    static func buildActionResultPayload(
        id: String,
        ok: Bool,
        error: String? = nil,
        latencyMs: Double = 0,
        postPhash: String = "",
        axInfo: AXElementInfo? = nil,
        clipPath: String? = nil,
        clipB64: String? = nil,
        axPressStatus: String? = nil,
        axStateChanged: Bool = false,
        prePhash: String = ""
    ) -> [String: Any] {
        var msg: [String: Any] = [
            "type": "action_result",
            "action_id": id,
            "ok": ok,
            "error": error ?? "",
            "latency_ms": latencyMs,
            "post_phash": postPhash,
        ]
        if !prePhash.isEmpty {
            msg["pre_phash"] = prePhash
        }
        if let axPressStatus, !axPressStatus.isEmpty {
            msg["ax_press"] = axPressStatus
            msg["ax_press_status"] = axPressStatus
        }
        if axStateChanged {
            msg["ax_state_changed"] = true
        }
        if let clipPath, !clipPath.isEmpty {
            msg["clip_path"] = clipPath
        }
        if let clipB64, !clipB64.isEmpty {
            msg["clip_b64"] = clipB64
        }
        if let axInfo {
            if let app = axInfo.focusedApp, !app.isEmpty {
                msg["focused_app"] = app
            }
            if let win = axInfo.windowTitle, !win.isEmpty {
                msg["focused_window"] = win
            }
            if let role = axInfo.role, !role.isEmpty {
                msg["ax_role"] = role
            }
            if let label = axInfo.targetLabel, !label.isEmpty {
                msg["target_label"] = label
            }
            if let dialogText = axInfo.dialogText, !dialogText.isEmpty {
                msg["dialog_text"] = dialogText
            }
            if let layer = axInfo.layer, !layer.isEmpty {
                msg["layer"] = layer
            }
        }
        return msg
    }

    func sendActionResult(
        id: String,
        ok: Bool,
        error: String? = nil,
        latencyMs: Double = 0,
        postPhash: String = "",
        axInfo: AXElementInfo? = nil,
        clipPath: String? = nil,
        clipB64: String? = nil,
        axPressStatus: String? = nil,
        axStateChanged: Bool = false,
        prePhash: String = ""
    ) {
        if let axInfo {
            sendAXInfo(axInfo)
        }
        let msg = Self.buildActionResultPayload(
            id: id,
            ok: ok,
            error: error,
            latencyMs: latencyMs,
            postPhash: postPhash,
            axInfo: axInfo,
            clipPath: clipPath,
            clipB64: clipB64,
            axPressStatus: axPressStatus,
            axStateChanged: axStateChanged,
            prePhash: prePhash
        )
        sendControlJSON(msg)
    }

    func sendUserYield(reason: String) {
        sendControlJSON([
            "type": "user_yield",
            "reason": reason,
        ])
    }

    nonisolated func sendAudioChunk(_ prefixedChunk: Data) {
        guard let socket = audioSendState.beginSend(maxInFlight: Self.maxInFlightAudioSends) else {
            // Backpressure cap or disconnected: drop stale audio chunk instead of unbounded WS send buildup.
            return
        }
        socket.send(.data(prefixedChunk)) { [weak self, state = self.audioSendState] error in
            let isCurrent = state.endSend(socket: socket)
            guard isCurrent, let error else { return }
            Task { @MainActor [weak self] in
                guard let self, socket === self.hostSocket else { return }
                self.scheduleReconnect(reason: "Audio send failed: \(error.localizedDescription)")
            }
        }
    }

    /// Sends binary JPEG frames on `/frames` with drop-oldest backpressure.
    func enqueueFrame(_ frame: CapturedFrame) {
        // Drop-oldest: keep the freshest frame even before /frames authenticates
        // so it flushes immediately on /frames auth_ok.
        pendingFrame = frame
        pumpNextFrame()
    }

    /// Reconnects `/frames` if an in-flight WebSocket binary send stalls past
    /// `frameSendWatchdogTimeoutSeconds` without firing its completion callback.
    private func checkFrameSendWatchdog() {
        guard isSendingFrame, frameSendStartedAt > 0 else { return }
        let stalledFor = ProcessInfo.processInfo.systemUptime - frameSendStartedAt
        guard stalledFor >= Self.frameSendWatchdogTimeoutSeconds else { return }
        NSLog("[adk-computer-use-mac] /frames send stalled for %.1fs — reconnecting frames socket", stalledFor)
        isSendingFrame = false
        frameSendStartedAt = 0
        isFramesAuthenticated = false
        serverSupportsFrameHash = false
        framesSocket?.cancel(with: .abnormalClosure, reason: nil)
        if shouldStayConnected && isHostAuthenticated {
            connectFramesSocket()
        }
    }

    /// Encodes a binary `/frames` packet:
    ///   - 17-byte `0x03` header when `allowFrameHash` is true and `frame.diffHash` is present:
    ///     `[0x03][frameId:4B][width:2B][height:2B][dHash:8B][JPEG]`
    ///   - 9-byte `0x02` header fallback otherwise:
    ///     `[0x02][frameId:4B][width:2B][height:2B][JPEG]`
    nonisolated static func encodeBinaryVideoPacket(
        for frame: CapturedFrame,
        allowFrameHash: Bool = true
    ) -> Data {
        var fidBE = UInt32(truncatingIfNeeded: frame.frameId).bigEndian
        var widthBE = UInt16(clamping: frame.width).bigEndian
        var heightBE = UInt16(clamping: frame.height).bigEndian
        if allowFrameHash, let diffHash = frame.diffHash {
            var packet = Data(capacity: 17 + frame.jpegData.count)
            packet.append(Self.frameWithHashBinaryPrefix)
            withUnsafeBytes(of: &fidBE) { packet.append(contentsOf: $0) }
            withUnsafeBytes(of: &widthBE) { packet.append(contentsOf: $0) }
            withUnsafeBytes(of: &heightBE) { packet.append(contentsOf: $0) }
            var hashBE = diffHash.bigEndian
            withUnsafeBytes(of: &hashBE) { packet.append(contentsOf: $0) }
            packet.append(frame.jpegData)
            return packet
        }
        var packet = Data(capacity: 9 + frame.jpegData.count)
        packet.append(Self.frameBinaryPrefix)
        withUnsafeBytes(of: &fidBE) { packet.append(contentsOf: $0) }
        withUnsafeBytes(of: &widthBE) { packet.append(contentsOf: $0) }
        withUnsafeBytes(of: &heightBE) { packet.append(contentsOf: $0) }
        packet.append(frame.jpegData)
        return packet
    }

    private func pumpNextFrame() {
        checkFrameSendWatchdog()
        guard !isSendingFrame,
              isFramesAuthenticated,
              let socket = framesSocket,
              let frame = pendingFrame
        else {
            return
        }
        pendingFrame = nil
        isSendingFrame = true
        frameSendStartedAt = ProcessInfo.processInfo.systemUptime

        // Send binary JPEG immediately over /frames without blocking on AX IPC.
        let packet = Self.encodeBinaryVideoPacket(for: frame, allowFrameHash: serverSupportsFrameHash)

        socket.send(.data(packet)) { [weak self] error in
            Task { @MainActor [weak self] in
                guard let self, socket === self.framesSocket else { return }
                self.isSendingFrame = false
                self.frameSendStartedAt = 0
                if error != nil {
                    self.isFramesAuthenticated = false
                    self.serverSupportsFrameHash = false
                    socket.cancel(with: .abnormalClosure, reason: nil)
                    if self.shouldStayConnected && self.isHostAuthenticated {
                        self.framesReconnectWorkItem?.cancel()
                        let work = DispatchWorkItem { [weak self] in
                            Task { @MainActor [weak self] in
                                guard let self, self.shouldStayConnected, self.isHostAuthenticated else { return }
                                self.connectFramesSocket()
                            }
                        }
                        self.framesReconnectWorkItem = work
                        DispatchQueue.main.asyncAfter(deadline: .now() + 0.5, execute: work)
                    }
                    return
                }
                self.pumpNextFrame()
            }
        }

        // Emit minimal frame_meta synchronously so FrameMailbox always receives display_time_ms
        // and changed_rect without starving behind .utility AX queries during 24fps bursts.
        sendFrameMeta(frame)
        maybeScheduleFocusedAXRefresh()
    }

    private func sendFrameMeta(_ frame: CapturedFrame) {
        var frameMeta: [String: Any] = [
            "type": "frame_meta",
            "frame_id": frame.frameId,
            "width": frame.width,
            "height": frame.height,
            "ts": Double(frame.timestampMs) / 1000.0,
        ]
        if let displayTimeMs = frame.displayTimeMs, displayTimeMs > 0 {
            frameMeta["display_time_ms"] = displayTimeMs
        }
        if let changedRect = frame.changedRect, changedRect.count == 4 {
            frameMeta["changed_rect"] = changedRect
        }
        if let captureRegion = frame.captureRegion, captureRegion.count == 4 {
            frameMeta["capture_region"] = captureRegion
        }
        sendControlJSON(frameMeta)
    }

    private func maybeScheduleFocusedAXRefresh() {
        guard isHostAuthenticated,
              !isFrameAXQueryInFlight,
              let queryAX = onQueryFocusedAXInfo
        else {
            return
        }
        let now = ProcessInfo.processInfo.systemUptime
        guard lastFrameAXQueryUptime == 0 || (now - lastFrameAXQueryUptime) >= Self.frameAXQueryMinIntervalSeconds else {
            return
        }
        isFrameAXQueryInFlight = true
        lastFrameAXQueryUptime = now
        let gen = frameAXQueryGeneration
        Task { @MainActor [weak self] in
            let ax = await Task.detached(priority: .utility) {
                queryAX()
            }.value
            guard let self, self.frameAXQueryGeneration == gen else { return }
            self.isFrameAXQueryInFlight = false
            guard self.isHostAuthenticated, let ax else { return }
            self.sendAXInfo(ax)
        }
    }

    // MARK: - Helpers

    private func sendHello(
        on socket: URLSessionWebSocketTask,
        creds: PairingCredentials,
        includeDisplays: Bool
    ) {
        var msg: [String: Any] = [
            "type": "hello",
            "host_id": creds.hostId,
            "platform": "macos",
            "version": "0.1.0",
            "capabilities": [
                "capture_crop_phash",
                "verify_crop_phash",
                "request_frame",
                "physical_confirm",
                "ax_info",
                "locate_text",
                "capture_clip",
                "open_url",
            ],
        ]
        if includeDisplays {
            let displays = DisplayGeometry.allDisplayDescriptors()
            if let data = try? JSONEncoder().encode(displays),
               let obj = try? JSONSerialization.jsonObject(with: data)
            {
                msg["displays"] = obj
            }
            let installedApps = AppNameIndex.shared.installedAppDisplayNames(limit: 250)
            if !installedApps.isEmpty {
                msg["installed_apps"] = installedApps
            }
        }
        sendJSON(msg, on: socket)
    }

    private func forwardOverlayBannerToHudIfNeeded(from root: [String: Any]) {
        let payloadDict = (root["payload"] as? [String: Any]) ?? root
        let eventType = payloadDict["type"] as? String

        if eventType == "show_text",
           let banner = payloadDict["banner"] as? [String: Any],
           let text = banner["text"] as? String,
           !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        {
            emitHudBannerShowIfChanged(banner: banner, text: text)
            return
        }

        if eventType == "clear_text" {
            emitHudBannerClearIfChanged()
            return
        }

        if eventType == "clear" {
            if let ids = payloadDict["ids"] as? [String], !ids.isEmpty {
                if ids.contains("banner") {
                    emitHudBannerClearIfChanged()
                }
            } else {
                emitHudBannerClearIfChanged()
            }
            return
        }

        guard let snapshot = payloadDict["snapshot"] as? [String: Any] else {
            return
        }
        if let banner = snapshot["banner"] as? [String: Any],
           let text = banner["text"] as? String,
           !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        {
            emitHudBannerShowIfChanged(banner: banner, text: text)
        } else {
            emitHudBannerClearIfChanged()
        }
    }

    private func emitHudBannerShowIfChanged(banner: [String: Any], text: String) {
        let updatedAt: String
        if let num = Self.numberDouble(banner["updated_at"]) {
            updatedAt = String(num)
        } else if let str = banner["updated_at"] as? String {
            updatedAt = str
        } else {
            updatedAt = ""
        }
        let key = "\(text)|\(updatedAt)"
        guard key != lastForwardedBannerKey else { return }
        lastForwardedBannerKey = key
        let event: [String: Any] = [
            "type": "show_text",
            "banner": banner,
        ]
        if let data = Self.safeJSONData(event),
           let jsonStr = String(data: data, encoding: .utf8)
        {
            onHudMessage?(jsonStr)
        }
    }

    private func emitHudBannerClearIfChanged() {
        guard lastForwardedBannerKey != nil else { return }
        lastForwardedBannerKey = nil
        onHudMessage?(#"{"type":"clear_text"}"#)
    }

    private func sendControlJSON(_ dict: [String: Any]) {
        guard isHostAuthenticated, let socket = hostSocket else { return }
        sendJSON(dict, on: socket)
    }

    private func sendJSON(_ dict: [String: Any], on socket: URLSessionWebSocketTask) {
        guard let data = Self.safeJSONData(dict),
              let text = String(data: data, encoding: .utf8)
        else {
            return
        }
        socket.send(.string(text)) { _ in }
    }

    private static func safeJSONData(_ object: Any) -> Data? {
        guard JSONSerialization.isValidJSONObject(object) else { return nil }
        return try? JSONSerialization.data(withJSONObject: object)
    }

    private static func numberDouble(_ v: Any?) -> Double? {
        guard let n = v as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID() else { return nil }
        let d = n.doubleValue
        return d.isFinite ? d : nil
    }

    private static func numberInt(_ v: Any?) -> Int? {
        guard let n = v as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID() else { return nil }
        return n.intValue
    }

    private func endpointURL(path: String) -> URL? {
        var components = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        components?.path = path
        components?.query = nil
        components?.fragment = nil
        return components?.url
    }

    private func websocketURL(path: String) -> URL? {
        var components = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        let httpScheme = (serverURL.scheme ?? "http").lowercased()
        components?.scheme = (httpScheme == "https") ? "wss" : "ws"
        components?.path = path
        components?.query = nil
        components?.fragment = nil
        return components?.url
    }
}

private struct PairingSheetView: View {
    @ObservedObject var model: PairingViewModel
    let onRetry: () -> Void
    let onCancel: () -> Void

    var body: some View {
        VStack(spacing: 16) {
            Text("Pair ADK Computer Use")
                .font(.title3.weight(.semibold))

            Text(model.serverLabel)
                .font(.caption.monospaced())
                .foregroundStyle(.secondary)

            Text(model.code)
                .font(.system(size: 40, weight: .bold, design: .monospaced))
                .tracking(6)
                .padding(.vertical, 12)
                .padding(.horizontal, 24)
                .background(Color.primary.opacity(0.06))
                .clipShape(RoundedRectangle(cornerRadius: 12))

            Text(model.statusText)
                .font(.subheadline)
                .foregroundStyle(model.isError ? .red : .secondary)
                .multilineTextAlignment(.center)
                .frame(maxWidth: 340)

            Spacer()

            HStack {
                Button("Cancel", action: onCancel)
                Spacer()
                Button("Retry", action: onRetry)
                    .keyboardShortcut(.defaultAction)
            }
        }
        .padding(24)
        .frame(width: 400, height: 280)
    }
}
