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

import Foundation
import Network
import Testing
@testable import AdkComputerUseMac

@Suite("Voice Lifecycle & HostClient Audio Streaming")
struct VoiceLifecycleAndHostClientAudioTests {

    // MARK: - Voice Lifecycle State Machine Regression Tests

    @Test("mic_state(false) before session_active(true) followed by state(session_active: false) never kills mic")
    func outOfOrderMicStateAndIdleStateBroadcastDoesNotReleaseMic() {
        var state = VoiceLifecycleState()

        // 1. User or auto-start begins voice listening (`enableVoiceListening`).
        state.beginVoiceStart()
        state.completeVoiceStart()
        #expect(state.pendingVoiceStart == true)
        #expect(state.isVoiceMuted == false)
        #expect(state.isSessionActive == false)

        // 2. Server sends `mic_state(muted: false)` BEFORE `session_state(active: true)`.
        let micAction = state.handleMicStateChanged(muted: false)
        #expect(micAction == .applyUnmute(clearPendingVoiceStart: false))
        #expect(state.pendingVoiceStart == true)
        #expect(state.isVoiceMuted == false)

        // 3. Intervening `state(session_active: false)` arrives while StartSession is still connecting.
        let sessionAction = state.handleSessionActiveChanged(active: false)
        #expect(sessionAction == .none)
        #expect(state.isVoiceMuted == false)
        #expect(state.pendingVoiceStart == true)

        // 4. Stale `mic_state(muted: true)` while still pending start is also ignored.
        #expect(state.handleMicStateChanged(muted: true) == .ignoreWhilePendingStart)
        #expect(state.isVoiceMuted == false)

        // 5. Session finally connects (`session_active: true`) -> clears pending flag while staying unmuted.
        let activeAction = state.handleSessionActiveChanged(active: true)
        #expect(activeAction == .clearPendingVoiceStart)
        #expect(state.isSessionActive == true)
        #expect(state.pendingVoiceStart == false)
        #expect(state.isVoiceMuted == false)
    }

    @Test("Mute -> unmute -> genuine session stop transitions behave deterministically")
    func muteUnmuteAndGenuineSessionEndTransitions() {
        var state = VoiceLifecycleState()

        // Start and connect session.
        state.beginVoiceStart()
        state.completeVoiceStart()
        #expect(state.handleSessionActiveChanged(active: true) == .clearPendingVoiceStart)
        #expect(state.isVoiceMuted == false)

        // User mutes manually, then unmutes again while session is active.
        state.handleUserMute()
        #expect(state.isVoiceMuted == true)
        #expect(state.pendingVoiceStart == false)

        state.beginVoiceStart()
        state.completeVoiceStart()
        #expect(state.handleMicStateChanged(muted: false) == .applyUnmute(clearPendingVoiceStart: true))
        #expect(state.isVoiceMuted == false)
        #expect(state.pendingVoiceStart == false)

        // Genuine session teardown (`true -> false`) MUST mute and release mic.
        #expect(state.handleSessionActiveChanged(active: false) == .muteAndReleaseMic)
        #expect(state.isSessionActive == false)
        #expect(state.isVoiceMuted == true)

        // Subsequent redundant `session_active: false` broadcasts are no-ops.
        #expect(state.handleSessionActiveChanged(active: false) == .none)
    }

    // MARK: - Local Loopback WebSocket Audio Streaming Test

    /// Minimal RFC 6455 loopback `/host` server backed by `Network.framework` to verify
    /// real `HostClient` HMAC auth, `auth_ok` settings ordering, and binary `0x01` audio delivery.
    private final class LoopbackHostWebSocketServer: @unchecked Sendable {
        private let queue = DispatchQueue(label: "test.computer_use.loopback.ws")
        private let lock = NSLock()
        private var listener: NWListener?
        private var connections: [NWConnection] = []
        private var _receivedAudioFrames: [Data] = []
        private var _receivedMicToggles: [Bool] = []

        var receivedAudioFrames: [Data] {
            lock.lock()
            defer { lock.unlock() }
            return _receivedAudioFrames
        }

        var receivedMicToggles: [Bool] {
            lock.lock()
            defer { lock.unlock() }
            return _receivedMicToggles
        }

        private final class OnceFlag: @unchecked Sendable {
            private let lock = NSLock()
            private var fired = false
            func tryFire() -> Bool {
                lock.lock()
                defer { lock.unlock() }
                if fired { return false }
                fired = true
                return true
            }
        }

        func start() async throws -> UInt16 {
            let wsOptions = NWProtocolWebSocket.Options()
            wsOptions.autoReplyPing = true
            let params = NWParameters.tcp
            params.defaultProtocolStack.applicationProtocols.insert(wsOptions, at: 0)

            let listener = try NWListener(using: params, on: .any)
            self.listener = listener

            return try await withCheckedThrowingContinuation { continuation in
                let once = OnceFlag()

                listener.stateUpdateHandler = { state in
                    switch state {
                    case .ready:
                        if let port = listener.port?.rawValue, port > 0, once.tryFire() {
                            continuation.resume(returning: port)
                        }
                    case .failed(let err):
                        if once.tryFire() {
                            continuation.resume(throwing: err)
                        }
                    default:
                        break
                    }
                }

                listener.newConnectionHandler = { [weak self] conn in
                    self?.acceptConnection(conn)
                }

                listener.start(queue: queue)
            }
        }

        func stop() {
            lock.lock()
            let conns = connections
            connections.removeAll()
            lock.unlock()
            for conn in conns {
                conn.cancel()
            }
            listener?.cancel()
            listener = nil
        }

        private func acceptConnection(_ conn: NWConnection) {
            lock.lock()
            connections.append(conn)
            lock.unlock()
            conn.start(queue: queue)
            receiveNext(on: conn)
        }

        private func receiveNext(on conn: NWConnection) {
            conn.receiveMessage { [weak self] data, context, _, error in
                guard let self, error == nil else { return }
                if let data,
                   let wsMeta = context?.protocolMetadata(definition: NWProtocolWebSocket.definition) as? NWProtocolWebSocket.Metadata
                {
                    switch wsMeta.opcode {
                    case .binary:
                        if data.first == AudioEngine.audioPacketPrefix {
                            self.lock.lock()
                            self._receivedAudioFrames.append(data)
                            self.lock.unlock()
                        }
                    case .text:
                        self.handleTextFrame(data, on: conn)
                    default:
                        break
                    }
                }
                self.receiveNext(on: conn)
            }
        }

        private func handleTextFrame(_ data: Data, on conn: NWConnection) {
            guard let json = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
                  let type = json["type"] as? String
            else {
                return
            }
            switch type {
            case "hello":
                sendTextJSON(["type": "challenge", "challenge": "test-nonce-123"], on: conn)
            case "auth":
                sendTextJSON([
                    "type": "auth_ok",
                    "session_id": "test-session",
                    "server_time_ms": Int64(Date().timeIntervalSince1970 * 1000),
                    "settings": [
                        "voice_output": false,
                        "action_speed": "fast",
                    ],
                ], on: conn)
            case "mic_toggle":
                if let muted = json["muted"] as? Bool {
                    lock.lock()
                    _receivedMicToggles.append(muted)
                    lock.unlock()
                    sendTextJSON(["type": "mic_state", "muted": muted], on: conn)
                }
            case "heartbeat":
                sendTextJSON([
                    "type": "pong",
                    "server_time_ms": Int64(Date().timeIntervalSince1970 * 1000),
                ], on: conn)
            default:
                break
            }
        }

        private func sendTextJSON(_ dict: [String: Any], on conn: NWConnection) {
            guard let payload = try? JSONSerialization.data(withJSONObject: dict) else { return }
            let meta = NWProtocolWebSocket.Metadata(opcode: .text)
            let ctx = NWConnection.ContentContext(identifier: "ws-text", metadata: [meta])
            conn.send(content: payload, contentContext: ctx, isComplete: true, completion: .idempotent)
        }
    }

    @Test("HostClient delivers 0x01 audio frames over loopback WS, drains backpressure counter, and survives mute->unmute")
    @MainActor
    func hostClientAudioChunkDeliveryAndBackpressureDrain() async throws {
        let server = LoopbackHostWebSocketServer()
        let port = try await server.start()
        defer { server.stop() }

        let url = try #require(URL(string: "http://127.0.0.1:\(port)"))
        let client = HostClient(serverURL: url, keychain: KeychainStore())
        defer { client.stop() }

        var events: [String] = []
        client.onSettingsReceived = { _ in
            events.append("settings")
        }
        client.onConnectionStateChanged = { state in
            if case .connected = state {
                events.append("connected")
            }
        }

        client.startLocal(credentials: PairingCredentials(hostId: "test-host", secret: "test-secret"))

        // Wait up to 3 s for WebSocket HMAC auth_ok -> .connected.
        let connectDeadline = ProcessInfo.processInfo.systemUptime + 3.0
        while ProcessInfo.processInfo.systemUptime < connectDeadline {
            if case .connected = client.connectionState {
                break
            }
            try await Task.sleep(for: .milliseconds(20))
        }
        guard case .connected = client.connectionState else {
            Issue.record("HostClient failed to reach .connected (state=\(client.connectionState))")
            return
        }

        // Settings from auth_ok MUST be applied before `.connected` triggers auto-start voice.
        #expect(events.first == "settings")
        #expect(events.contains("connected"))

        // Build a valid 641-byte [0x01][640B 20ms 16kHz s16le PCM] packet.
        var audioPacket = Data(repeating: 0x2A, count: AudioEngine.captureChunkBytes + 1)
        audioPacket[0] = AudioEngine.audioPacketPrefix

        // Burst 1: 12 packets paced lightly so backpressure counter increments and drains cleanly.
        for _ in 0..<12 {
            client.sendAudioChunk(audioPacket)
            try await Task.sleep(for: .milliseconds(5))
        }

        let burst1Deadline = ProcessInfo.processInfo.systemUptime + 2.0
        while ProcessInfo.processInfo.systemUptime < burst1Deadline {
            if server.receivedAudioFrames.count >= 10 && client.debugInFlightAudioSends == 0 {
                break
            }
            try await Task.sleep(for: .milliseconds(20))
        }
        let afterBurst1 = server.receivedAudioFrames.count
        #expect(afterBurst1 >= 10)
        #expect(client.debugInFlightAudioSends == 0)
        #expect(server.receivedAudioFrames.allSatisfy {
            $0.count == AudioEngine.captureChunkBytes + 1 && $0.first == AudioEngine.audioPacketPrefix
        })

        // Simulate mute -> unmute cycle and verify audio frames STILL stream afterward.
        client.sendMicToggle(muted: true)
        try await Task.sleep(for: .milliseconds(30))
        client.sendMicToggle(muted: false)
        try await Task.sleep(for: .milliseconds(30))

        for _ in 0..<6 {
            client.sendAudioChunk(audioPacket)
            try await Task.sleep(for: .milliseconds(5))
        }

        let burst2Deadline = ProcessInfo.processInfo.systemUptime + 2.0
        while ProcessInfo.processInfo.systemUptime < burst2Deadline {
            if server.receivedAudioFrames.count >= afterBurst1 + 6 && client.debugInFlightAudioSends == 0 {
                break
            }
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(server.receivedAudioFrames.count >= afterBurst1 + 6)
        #expect(client.debugInFlightAudioSends == 0)
        #expect(server.receivedMicToggles == [true, false])
    }

    @Test("buildActionResultPayload includes optional pre_phash only when non-empty")
    @MainActor
    func buildActionResultPayloadPrePHashOptional() {
        let withPre = HostClient.buildActionResultPayload(
            id: "act-pre-1",
            ok: true,
            latencyMs: 12.0,
            postPhash: "fedcba9876543210",
            prePhash: "0123456789abcdef"
        )
        #expect(withPre["pre_phash"] as? String == "0123456789abcdef")
        #expect(withPre["post_phash"] as? String == "fedcba9876543210")

        let withoutPre = HostClient.buildActionResultPayload(
            id: "act-pre-2",
            ok: true,
            latencyMs: 9.0,
            postPhash: "fedcba9876543210"
        )
        #expect(withoutPre["pre_phash"] == nil)
    }

    @Test("VoiceLifecycleState stays muted while starting_mic is in flight before completeVoiceStart")
    func voiceLifecycleStaysMutedDuringColdMicStart() {
        var state = VoiceLifecycleState()
        state.beginVoiceStart()
        #expect(state.pendingVoiceStart == true)
        #expect(state.isVoiceMuted == true)

        // Premature PTT release while cold start is still in flight returns cleanly to muted.
        state.handleUserMute()
        #expect(state.pendingVoiceStart == false)
        #expect(state.isVoiceMuted == true)

        // Subsequent cold start that completes unmutes only at completeVoiceStart().
        state.beginVoiceStart()
        #expect(state.isVoiceMuted == true)
        state.completeVoiceStart()
        #expect(state.isVoiceMuted == false)
    }

    @Test("VoiceLifecycleState.handleSessionStartFailed resets pending voice start without disrupting active sessions")
    func voiceLifecycleSessionStartFailureResetsPendingStart() {
        var state = VoiceLifecycleState()
        state.beginVoiceStart()
        state.completeVoiceStart()
        #expect(state.pendingVoiceStart == true)
        #expect(state.isVoiceMuted == false)
        #expect(state.isSessionActive == false)

        // Server error before session_active becomes true must clear pending start and re-mute.
        #expect(state.handleSessionStartFailed() == true)
        #expect(state.pendingVoiceStart == false)
        #expect(state.isVoiceMuted == true)

        // Idempotent when already muted and idle.
        #expect(state.handleSessionStartFailed() == false)

        // Mid-session error after session_active == true must NOT tear down an active voice session.
        state.beginVoiceStart()
        state.completeVoiceStart()
        #expect(state.handleSessionActiveChanged(active: true) == .clearPendingVoiceStart)
        #expect(state.handleSessionStartFailed() == false)
        #expect(state.isVoiceMuted == false)
        #expect(state.isSessionActive == true)
    }

    @Test("AppDelegate.shouldSkipAPIKeyPrompt requires explicit Vertex project or opt-in rather than ambient ADC alone")
    @MainActor
    func shouldSkipAPIKeyPromptRequiresExplicitVertexConfigOrDismissal() {
        #expect(AppDelegate.shouldSkipAPIKeyPrompt(environment: [:], dismissed: false) == false)
        #expect(AppDelegate.shouldSkipAPIKeyPrompt(environment: [:], dismissed: true) == true)
        #expect(AppDelegate.shouldSkipAPIKeyPrompt(environment: ["GOOGLE_CLOUD_PROJECT": "my-proj"], dismissed: false) == true)
        #expect(AppDelegate.shouldSkipAPIKeyPrompt(environment: ["ADK_COMPUTER_USE_PROJECT": "my-proj"], dismissed: false) == true)
        #expect(AppDelegate.shouldSkipAPIKeyPrompt(environment: ["GOOGLE_GENAI_USE_VERTEXAI": "true"], dismissed: false) == true)
        #expect(AppDelegate.shouldSkipAPIKeyPrompt(environment: ["GOOGLE_GENAI_USE_VERTEXAI": "false"], dismissed: false) == false)
    }

    @Test("VertexADCEnvironment parses gcloud INI config, detects ADC, and guards config names")
    func vertexADCEnvironmentDetectionAndParsing() throws {
        let ini = """
        # leading comment
        [compute]
        project = wrong-section

        [core]
        account = user@example.com
        project = demo-vertex-proj
        """
        #expect(VertexADCEnvironment.parseGcloudCoreProject(from: ini) == "demo-vertex-proj")
        #expect(VertexADCEnvironment.parseGcloudCoreProject(from: "[core]\nproject =   \n") == nil)
        #expect(VertexADCEnvironment.isValidGcloudConfigName("default") == true)
        #expect(VertexADCEnvironment.isValidGcloudConfigName("work_2.0-eu") == true)
        #expect(VertexADCEnvironment.isValidGcloudConfigName("../escape") == false)
        #expect(VertexADCEnvironment.isValidGcloudConfigName("a/b") == false)
        #expect(VertexADCEnvironment.isValidProjectID("my-gcp-project") == true)
        #expect(VertexADCEnvironment.isValidProjectID("example.com:my-proj") == true)
        #expect(VertexADCEnvironment.isValidProjectID("a/../b?x") == false)
        #expect(VertexADCEnvironment.isValidProjectID("my proj") == false)
        #expect(VertexADCEnvironment.isValidProjectID("") == false)

        let tmpHome = FileManager.default.temporaryDirectory
            .appendingPathComponent("adk-cu-vertex-env-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: tmpHome) }

        let gcloudDir = tmpHome.appendingPathComponent(".config/gcloud", isDirectory: true)
        let configsDir = gcloudDir.appendingPathComponent("configurations", isDirectory: true)
        try FileManager.default.createDirectory(at: configsDir, withIntermediateDirectories: true)

        // Empty gcloud dir -> defaults to Google AI Studio.
        let empty = VertexADCEnvironment.detect(environment: [:], homeDirectory: tmpHome)
        #expect(empty.hasADC == false)
        #expect(empty.defaultProject == nil)
        #expect(empty.preferredInitialBackend == .aiStudio)

        // With active config + ADC file -> pre-selects Vertex AI with detected project.
        try "work\n".write(
            to: gcloudDir.appendingPathComponent("active_config"),
            atomically: true,
            encoding: .utf8
        )
        try "[core]\nproject = detected-gcp-proj\n".write(
            to: configsDir.appendingPathComponent("config_work"),
            atomically: true,
            encoding: .utf8
        )
        try "{}".write(
            to: gcloudDir.appendingPathComponent("application_default_credentials.json"),
            atomically: true,
            encoding: .utf8
        )
        let detected = VertexADCEnvironment.detect(environment: [:], homeDirectory: tmpHome)
        #expect(detected.hasADC == true)
        #expect(detected.defaultProject == "detected-gcp-proj")
        #expect(detected.preferredInitialBackend == .vertexAI)

        // Explicit env overrides gcloud config file.
        let overridden = VertexADCEnvironment.detect(
            environment: ["GOOGLE_CLOUD_PROJECT": "env-proj"],
            homeDirectory: tmpHome
        )
        #expect(overridden.defaultProject == "env-proj")

        // Path traversal in active_config falls back to config_default.
        try "../bad".write(
            to: gcloudDir.appendingPathComponent("active_config"),
            atomically: true,
            encoding: .utf8
        )
        try "[core]\nproject = fallback-proj\n".write(
            to: configsDir.appendingPathComponent("config_default"),
            atomically: true,
            encoding: .utf8
        )
        let safeFallback = VertexADCEnvironment.detect(environment: [:], homeDirectory: tmpHome)
        #expect(safeFallback.defaultProject == "fallback-proj")

        // ADC lookup matches cloud.google.com/go/auth (raw GOOGLE_APPLICATION_CREDENTIALS or ~/.config/gcloud, not CLOUDSDK_CONFIG).
        let customGcloud = tmpHome.appendingPathComponent("alt-gcloud", isDirectory: true)
        let customConfigs = customGcloud.appendingPathComponent("configurations", isDirectory: true)
        try FileManager.default.createDirectory(at: customConfigs, withIntermediateDirectories: true)
        try "[core]\nproject = custom-cfg-proj\n".write(
            to: customConfigs.appendingPathComponent("config_default"),
            atomically: true,
            encoding: .utf8
        )
        let credFile = tmpHome.appendingPathComponent("sa.json")
        try "{}".write(to: credFile, atomically: true, encoding: .utf8)
        try FileManager.default.removeItem(
            at: gcloudDir.appendingPathComponent("application_default_credentials.json")
        )
        let customADC = VertexADCEnvironment.detect(
            environment: [
                "CLOUDSDK_CONFIG": customGcloud.path,
                "GOOGLE_APPLICATION_CREDENTIALS": credFile.path,
            ],
            homeDirectory: tmpHome
        )
        #expect(customADC.hasADC == true)
        #expect(customADC.defaultProject == "custom-cfg-proj")
    }
}
