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

import AVFoundation
import CoreAudio
import Foundation

enum AudioEngineError: Error, LocalizedError {
    case formatCreationFailed
    case converterCreationFailed
    case microphoneNotAuthorized

    var errorDescription: String? {
        switch self {
        case .formatCreationFailed:
            return "Failed to create required PCM audio format."
        case .converterCreationFailed:
            return "Failed to create AVAudioConverter for 16 kHz capture."
        case .microphoneNotAuthorized:
            return "Microphone permission has not been granted."
        }
    }
}

/// Voice audio engine for 16 kHz capture and optional 24 kHz playback.
/// Captures 16 kHz s16le mono PCM in 20 ms (640-byte) chunks prefixed with `0x01`.
/// Enables macOS hardware Voice Processing (system-wide acoustic echo cancellation)
/// by default so Mac speaker playback (YouTube, music, video) does not leak into
/// the microphone, with automatic fallback to plain AUHAL if a Bluetooth/split
/// audio device rejects VPIO. Set `ADK_COMPUTER_USE_VOICE_PROCESSING=0` to force off.
final class AudioEngine: @unchecked Sendable {
    static let captureSampleRate: Double = 16_000
    static let playbackSampleRate: Double = 24_000
    static let captureChunkBytes: Int = 640 // 20 ms @ 16 kHz * 2 bytes/sample (50 pkt/s)
    static let audioPacketPrefix: UInt8 = 0x01

    private static var voiceProcessingDisabledByEnv: Bool {
        let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_VOICE_PROCESSING"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        return raw == "0" || raw == "false" || raw == "no"
    }

    var onAudioChunk: (@Sendable (Data) -> Void)?
    var onAudioLevel: (@Sendable (Double) -> Void)?
    var onError: (@Sendable (Error) -> Void)?
    /// Fired once when Stage 4 capture-only fallback engages on a split/incompatible output
    /// device; reset automatically if a real hardware configuration change restores playback.
    var onPlaybackDegraded: (@Sendable (String) -> Void)?

    enum CaptureFallbackStage: Equatable, Sendable {
        case vpio
        case plainAUHAL
        case captureOnlyAUHAL
    }

    struct AudioHardwareSignature: Equatable, Hashable, Sendable {
        let inputDeviceID: AudioDeviceID
        let outputDeviceID: AudioDeviceID
        let inputSampleRate: Double
        let outputSampleRate: Double
    }

    private struct TapFlushWaiter {
        let id: UInt64
        let timeoutWork: DispatchWorkItem
        let completion: @Sendable () -> Void
    }

    private var engine = AVAudioEngine()
    private var playerNode = AVAudioPlayerNode()
    private let audioQueue = DispatchQueue(label: "com.google.adk.computer-use.mac.audio", qos: .userInteractive)
    private let stateLock = NSLock()

    private var captureFormat: AVAudioFormat?
    private var playbackFormat: AVAudioFormat?
    private var converter: AVAudioConverter?
    private var captureAccumulator = Data()
    private var pendingPlaybackChunks: [Data] = []
    private var pendingPlaybackBytes: Int = 0
    private static let maxPendingPlaybackBytes: Int = 192_000 // ~4 s @ 24 kHz s16le mono
    private var lastLevelReportTime: TimeInterval = 0
    private var lastReportedLevel: Double = -1.0
    private var shouldRun: Bool = false
    private var wantsCapture: Bool = false
    private var playbackEnabled: Bool = false
    private var isRunning: Bool = false
    private var isInputAttached: Bool = false
    private var isPlaybackAttached: Bool = false
    private var vpioActive: Bool = false
    private var playbackDegraded: Bool = false
    private var didNotifyPlaybackDegraded: Bool = false
    private var lastHardwareSignature: AudioHardwareSignature?
    private var cachedCaptureStageByHardware: [AudioHardwareSignature: CaptureFallbackStage] = [:]
    private var didLogTapBufferFormat: Bool = false
    private var nextTapFlushWaiterID: UInt64 = 0
    private var tapFlushWaiters: [TapFlushWaiter] = []
    private var isMuted: Bool = true
    private var lastVPIOTeardownTime: TimeInterval = 0
    private var tapGeneration: UInt64 = 0
    private var tapWatchdogWorkItem: DispatchWorkItem?
    private var tapWatchdogRetriedForGeneration: Bool = false
    private var reconfigWorkItem: DispatchWorkItem?
    private var configObserver: NSObjectProtocol?
    private var observedEngineID: ObjectIdentifier?

    // Lock-protected mirrors for deadlock-free reads from MainActor / NotificationCenter threads.
    private var _isRunningMirror: Bool = false
    private var _isInputAttachedMirror: Bool = false
    private var _playbackEnabledMirror: Bool = false
    private var _playbackDegradedMirror: Bool = false
    private var _tapCallbackCount: UInt64 = 0
    private var _lastObservedTapFrameLength: UInt32 = 0
    private var _isReconfiguring: Bool = false
    private var _lastReconfigCompletedTime: TimeInterval = 0

    var isEngineRunning: Bool {
        stateLock.lock()
        let running = _isRunningMirror
        stateLock.unlock()
        return running
    }

    var isCaptureRunning: Bool {
        stateLock.lock()
        let active = _isRunningMirror && _isInputAttachedMirror
        stateLock.unlock()
        return active
    }

    var isPlaybackDegraded: Bool {
        stateLock.lock()
        let degraded = _playbackDegradedMirror
        stateLock.unlock()
        return degraded
    }

    var lastObservedTapFrameLength: UInt32 {
        stateLock.lock()
        let frames = _lastObservedTapFrameLength
        stateLock.unlock()
        return frames
    }

    init() {
        self.captureFormat = AVAudioFormat(
            commonFormat: .pcmFormatInt16,
            sampleRate: Self.captureSampleRate,
            channels: 1,
            interleaved: true
        )
        self.playbackFormat = AVAudioFormat(
            commonFormat: .pcmFormatFloat32,
            sampleRate: Self.playbackSampleRate,
            channels: 1,
            interleaved: false
        )
    }

    deinit {
        removeConfigObserver()
        tapWatchdogWorkItem?.cancel()
        reconfigWorkItem?.cancel()
        for waiter in tapFlushWaiters {
            waiter.timeoutWork.cancel()
        }
    }

    /// Non-blocking async start (runs audio configuration on `audioQueue` without blocking `@MainActor`).
    func startAsync() async throws {
        guard AVCaptureDevice.authorizationStatus(for: .audio) == .authorized else {
            throw AudioEngineError.microphoneNotAuthorized
        }
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            audioQueue.async { [weak self] in
                guard let self else {
                    continuation.resume(returning: ())
                    return
                }
                do {
                    try self.startCaptureLocked()
                    continuation.resume(returning: ())
                } catch {
                    continuation.resume(throwing: error)
                }
            }
        }
    }

    func start() throws {
        guard AVCaptureDevice.authorizationStatus(for: .audio) == .authorized else {
            throw AudioEngineError.microphoneNotAuthorized
        }
        try audioQueue.sync {
            try startCaptureLocked()
        }
    }

    /// Non-blocking async output-only playback start (runs on `audioQueue` without blocking `@MainActor`).
    func startPlaybackOnlyAsync() async throws {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            audioQueue.async { [weak self] in
                guard let self else {
                    continuation.resume(returning: ())
                    return
                }
                do {
                    try self.startPlaybackOnlyLocked()
                    continuation.resume(returning: ())
                } catch {
                    continuation.resume(throwing: error)
                }
            }
        }
    }

    private func startCaptureLocked() throws {
        shouldRun = true
        wantsCapture = true
        let playbackSatisfied = (isPlaybackAttached == playbackEnabled) || (playbackEnabled && playbackDegraded)
        if isRunning && isInputAttached && engine.isRunning && playbackSatisfied {
            return
        }
        // Persistent VPIO fast-path: if our VPIO (or no-VPIO-by-env / cached AUHAL) engine is already
        // running with the right playback attachment and only the input tap was removed
        // on soft mute, re-attach the input tap directly so playback is uninterrupted
        // and no VPIO teardown/rebuild race can occur.
        let cachedStage = cachedCaptureStageByHardware[captureHardwareSignatureLocked()]
        let vpioMatchesDesired = vpioActive
            || Self.voiceProcessingDisabledByEnv
            || cachedStage == .plainAUHAL
            || cachedStage == .captureOnlyAUHAL
        if isRunning && engine.isRunning && !isInputAttached && playbackSatisfied && vpioMatchesDesired {
            if (try? attachInputTapToRunningEngineLocked()) != nil {
                return
            }
        }
        try configureAndStartLocked(enableCapture: true)
    }

    func cachedFallbackStage(for signature: AudioHardwareSignature) -> CaptureFallbackStage? {
        audioQueue.sync {
            guard signature.inputDeviceID != 0 else { return nil }
            return cachedCaptureStageByHardware[signature]
        }
    }

    func recordFallbackStageForTesting(_ stage: CaptureFallbackStage, for signature: AudioHardwareSignature) {
        audioQueue.sync {
            recordFallbackStageLocked(stage, for: signature)
        }
    }

    func clearFallbackStageCache() {
        audioQueue.sync {
            cachedCaptureStageByHardware.removeAll()
        }
    }

    private func recordFallbackStageLocked(_ stage: CaptureFallbackStage, for signature: AudioHardwareSignature) {
        guard signature.inputDeviceID != 0 else { return }
        cachedCaptureStageByHardware[signature] = stage
    }

    private func startPlaybackOnlyLocked() throws {
        guard playbackEnabled else { return }
        shouldRun = true
        if isRunning && (isPlaybackAttached || playbackDegraded) && engine.isRunning {
            return
        }
        try configureAndStartLocked(enableCapture: false)
    }

    /// Enables or disables 24 kHz output playback dynamically (e.g. when `voice_output` changes).
    /// When disabled, no output/mixer nodes are attached and playback/flush calls are dropped cleanly.
    func setPlaybackEnabled(_ enabled: Bool) {
        stateLock.lock()
        _playbackEnabledMirror = enabled
        stateLock.unlock()

        audioQueue.async { [weak self] in
            guard let self else { return }
            guard self.playbackEnabled != enabled else { return }
            self.playbackEnabled = enabled

            if !enabled {
                self.clearPendingPlaybackChunksLocked()
                self.setPlaybackDegradedLocked(false)
                if self.isPlaybackAttached {
                    self.playerNode.stop()
                    self.playerNode.reset()
                }
                guard self.shouldRun else { return }
                if self.wantsCapture && AVCaptureDevice.authorizationStatus(for: .audio) == .authorized {
                    do {
                        try self.configureAndStartLocked(enableCapture: true)
                    } catch {
                        self.setRunningStateLocked(running: false, inputAttached: false)
                        self.ensureConfigObserver(for: self.engine)
                        self.onError?(error)
                    }
                } else {
                    self.shouldRun = false
                    self.stopEngineOnlyLocked()
                }
                return
            }

            guard self.shouldRun, self.isRunning, !self.isPlaybackAttached else { return }
            let enableCapture = self.wantsCapture
                && AVCaptureDevice.authorizationStatus(for: .audio) == .authorized
            do {
                try self.configureAndStartLocked(enableCapture: enableCapture)
            } catch {
                self.setRunningStateLocked(running: false, inputAttached: false)
                self.ensureConfigObserver(for: self.engine)
                self.onError?(error)
            }
        }
    }

    /// Asynchronously releases microphone capture hardware without blocking the
    /// caller (e.g. `@MainActor` during `Esc x2` emergency stop).
    /// When `playbackEnabled && isRunning && !forceHardwareRelease`, only removes
    /// the input tap so any in-flight AI voice playback is not cut off; when
    /// `!playbackEnabled || forceHardwareRelease` (e.g. emergency stop after flush),
    /// stops/replaces the engine so hardware mic & VPIO turn off immediately.
    func stopCapture(forceHardwareRelease: Bool = false) {
        audioQueue.async { [weak self] in
            guard let self else { return }
            self.reconfigWorkItem?.cancel()
            self.reconfigWorkItem = nil
            self.tapWatchdogWorkItem?.cancel()
            self.tapWatchdogWorkItem = nil
            self.tapGeneration &+= 1
            self.wantsCapture = false
            self.isMuted = true
            self.completeTapFlushWaitersLocked()
            self.captureAccumulator.removeAll(keepingCapacity: false)
            self.lastReportedLevel = -1.0

            if forceHardwareRelease {
                self.shouldRun = false
                if self.isInputAttached || self.isRunning || self.vpioActive || self.engine.isRunning {
                    self.replaceEngineLocked(disableVoiceProcessing: true)
                } else {
                    self.setRunningStateLocked(running: false, inputAttached: false)
                }
                return
            }

            // Soft mute: keep the running playback engine alive only when playback is enabled,
            // so VPIO and mic hardware release on mute/idle when playback is off (clearing the
            // macOS orange mic indicator and Bluetooth AirPods HFP profile).
            if self.isRunning && self.engine.isRunning && self.playbackEnabled {
                if self.isInputAttached {
                    self.engine.inputNode.removeTap(onBus: 0)
                }
                self.converter = nil
                self.setRunningStateLocked(running: true, inputAttached: false)
                return
            }

            if !self.playbackEnabled {
                self.shouldRun = false
                if self.isInputAttached || self.isRunning || self.vpioActive || self.engine.isRunning {
                    self.replaceEngineLocked(disableVoiceProcessing: true)
                } else {
                    self.setRunningStateLocked(running: false, inputAttached: false)
                }
                return
            }

            if self.isInputAttached || self.vpioActive || self.engine.isRunning {
                self.replaceEngineLocked(disableVoiceProcessing: true)
            } else {
                self.setRunningStateLocked(running: false, inputAttached: false)
            }
        }
    }

    func stop() {
        audioQueue.sync {
            reconfigWorkItem?.cancel()
            reconfigWorkItem = nil
            shouldRun = false
            wantsCapture = false
            clearPendingPlaybackChunksLocked()
            stopEngineOnlyLocked()
        }
    }

    private func stopEngineOnlyLocked() {
        removeConfigObserver()
        tapWatchdogWorkItem?.cancel()
        tapWatchdogWorkItem = nil
        completeTapFlushWaitersLocked()
        guard isRunning || isInputAttached || isPlaybackAttached || vpioActive || engine.isRunning else {
            vpioActive = false
            lastHardwareSignature = nil
            setRunningStateLocked(running: false, inputAttached: false)
            return
        }
        let hadInput = isInputAttached
        let hadVPIO = vpioActive || (hadInput && engine.inputNode.isVoiceProcessingEnabled)
        if hadInput {
            engine.inputNode.removeTap(onBus: 0)
        }
        if isPlaybackAttached {
            playerNode.stop()
        }
        if engine.isRunning {
            engine.stop()
        }
        if hadVPIO {
            try? engine.inputNode.setVoiceProcessingEnabled(false)
            lastVPIOTeardownTime = ProcessInfo.processInfo.systemUptime
            vpioActive = false
        }
        isPlaybackAttached = false
        lastHardwareSignature = nil
        captureAccumulator.removeAll(keepingCapacity: false)
        converter = nil
        lastReportedLevel = -1.0
        setRunningStateLocked(running: false, inputAttached: false)
    }

    private func replaceEngineLocked(disableVoiceProcessing: Bool = true) {
        removeConfigObserver()
        tapWatchdogWorkItem?.cancel()
        tapWatchdogWorkItem = nil
        completeTapFlushWaitersLocked()
        let hadInput = isInputAttached
        let hadVPIO = vpioActive || (hadInput && engine.inputNode.isVoiceProcessingEnabled)
        if hadInput {
            engine.inputNode.removeTap(onBus: 0)
        }
        if isPlaybackAttached {
            playerNode.stop()
        }
        if isRunning || engine.isRunning {
            engine.stop()
        }
        if disableVoiceProcessing && hadVPIO {
            try? engine.inputNode.setVoiceProcessingEnabled(false)
        }
        if hadVPIO {
            lastVPIOTeardownTime = ProcessInfo.processInfo.systemUptime
        }
        vpioActive = false
        lastHardwareSignature = nil
        engine.reset()
        engine = AVAudioEngine()
        playerNode = AVAudioPlayerNode()
        converter = nil
        isPlaybackAttached = false
        setRunningStateLocked(running: false, inputAttached: false)
    }

    private func ensureConfigObserver(for targetEngine: AVAudioEngine) {
        let targetID = ObjectIdentifier(targetEngine)
        stateLock.lock()
        if configObserver != nil && observedEngineID == targetID {
            stateLock.unlock()
            return
        }
        let oldObserver = configObserver
        configObserver = nil
        observedEngineID = nil
        stateLock.unlock()

        if let oldObserver {
            NotificationCenter.default.removeObserver(oldObserver)
        }

        let observer = NotificationCenter.default.addObserver(
            forName: .AVAudioEngineConfigurationChange,
            object: targetEngine,
            queue: nil
        ) { [weak self] note in
            let engineRunning = (note.object as? AVAudioEngine)?.isRunning ?? false
            self?.handleConfigurationChange(engineRunning: engineRunning)
        }
        stateLock.lock()
        if configObserver == nil {
            configObserver = observer
            observedEngineID = targetID
            stateLock.unlock()
        } else {
            stateLock.unlock()
            NotificationCenter.default.removeObserver(observer)
        }
    }

    private func removeConfigObserver() {
        stateLock.lock()
        let observer = configObserver
        configObserver = nil
        observedEngineID = nil
        stateLock.unlock()
        if let observer {
            NotificationCenter.default.removeObserver(observer)
        }
    }

    private func setRunningStateLocked(running: Bool, inputAttached: Bool) {
        isRunning = running
        isInputAttached = inputAttached
        stateLock.lock()
        _isRunningMirror = running
        _isInputAttachedMirror = inputAttached
        stateLock.unlock()
    }

    private func setPlaybackDegradedLocked(_ degraded: Bool) {
        playbackDegraded = degraded
        if degraded {
            clearPendingPlaybackChunksLocked()
        } else {
            didNotifyPlaybackDegraded = false
        }
        stateLock.lock()
        _playbackDegradedMirror = degraded
        stateLock.unlock()
    }

    private static func defaultAudioDeviceID(selector: AudioObjectPropertySelector) -> AudioDeviceID {
        var deviceID = AudioDeviceID(0)
        var size = UInt32(MemoryLayout<AudioDeviceID>.size)
        var address = AudioObjectPropertyAddress(
            mSelector: selector,
            mScope: kAudioObjectPropertyScopeGlobal,
            mElement: kAudioObjectPropertyElementMain
        )
        let status = AudioObjectGetPropertyData(
            AudioObjectID(kAudioObjectSystemObject),
            &address,
            0,
            nil,
            &size,
            &deviceID
        )
        return status == noErr ? deviceID : 0
    }

    private static func nominalSampleRate(for deviceID: AudioDeviceID) -> Double {
        guard deviceID != 0 else { return 0 }
        var rate: Float64 = 0
        var size = UInt32(MemoryLayout<Float64>.size)
        var address = AudioObjectPropertyAddress(
            mSelector: kAudioDevicePropertyNominalSampleRate,
            mScope: kAudioObjectPropertyScopeGlobal,
            mElement: kAudioObjectPropertyElementMain
        )
        let status = AudioObjectGetPropertyData(
            deviceID,
            &address,
            0,
            nil,
            &size,
            &rate
        )
        return status == noErr ? rate : 0
    }

    /// Reads the default input/output hardware device IDs and nominal sample rates
    /// directly via CoreAudio HAL without EVER touching `engine.outputNode` or
    /// `engine.inputNode` (calling `engine.outputNode` on a running capture-only
    /// `AVAudioEngine` mutates the graph and silently kills input tap callbacks!).
    private func captureHardwareSignatureLocked() -> AudioHardwareSignature {
        let inDev = Self.defaultAudioDeviceID(selector: kAudioHardwarePropertyDefaultInputDevice)
        let outDev = Self.defaultAudioDeviceID(selector: kAudioHardwarePropertyDefaultOutputDevice)
        return AudioHardwareSignature(
            inputDeviceID: inDev,
            outputDeviceID: outDev,
            inputSampleRate: Self.nominalSampleRate(for: inDev),
            outputSampleRate: Self.nominalSampleRate(for: outDev)
        )
    }

    private func recordTapCallback() {
        stateLock.lock()
        _tapCallbackCount &+= 1
        stateLock.unlock()
    }

    private func currentTapCallbackCount() -> UInt64 {
        stateLock.lock()
        let count = _tapCallbackCount
        stateLock.unlock()
        return count
    }

    /// Arms a 1.0 s liveness watchdog whenever an input tap is started: if CoreAudio
    /// delivers ZERO tap callbacks while `isRunning && isInputAttached`, automatically
    /// recovers once via a fresh plain-AUHAL rebuild instead of silently streaming 0 bytes.
    private func armTapLivenessWatchdogLocked() {
        tapWatchdogWorkItem?.cancel()
        tapGeneration &+= 1
        let gen = tapGeneration
        let baselineCount = currentTapCallbackCount()
        let work = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.tapWatchdogWorkItem = nil
            guard self.tapGeneration == gen,
                  self.shouldRun,
                  self.wantsCapture,
                  self.isRunning,
                  self.isInputAttached,
                  !self.tapWatchdogRetriedForGeneration
            else {
                return
            }
            guard self.currentTapCallbackCount() == baselineCount else { return }
            self.tapWatchdogRetriedForGeneration = true
            self.stateLock.lock()
            self._isReconfiguring = true
            self.stateLock.unlock()
            defer {
                self.stateLock.lock()
                self._lastReconfigCompletedTime = ProcessInfo.processInfo.systemUptime
                self._isReconfiguring = false
                self.stateLock.unlock()
            }
            // Re-initialize once on a fresh plain-AUHAL engine to recover from a silent CoreAudio stall
            // without re-arming the watchdog loop (`isWatchdogRecovery: true`).
            self.replaceEngineLocked(disableVoiceProcessing: true)
            self.waitForVPIOTeardownSettleIfNeeded(minSettleSeconds: 0.15)
            do {
                try self.startEngineLocked(
                    voiceProcessing: false,
                    enablePlayback: self.playbackEnabled,
                    isWatchdogRecovery: true
                )
                let sig = self.captureHardwareSignatureLocked()
                self.lastHardwareSignature = sig
                self.recordFallbackStageLocked(.plainAUHAL, for: sig)
                self.ensureConfigObserver(for: self.engine)
            } catch {
                if self.playbackEnabled, Self.isRecoverableFormatOrInitError(error) {
                    self.replaceEngineLocked(disableVoiceProcessing: false)
                    usleep(150_000)
                    do {
                        try self.startEngineLocked(
                            voiceProcessing: false,
                            enablePlayback: false,
                            isWatchdogRecovery: true
                        )
                        self.setPlaybackDegradedLocked(true)
                        let sig = self.captureHardwareSignatureLocked()
                        self.lastHardwareSignature = sig
                        self.recordFallbackStageLocked(.captureOnlyAUHAL, for: sig)
                        self.ensureConfigObserver(for: self.engine)
                        return
                    } catch {
                        self.setRunningStateLocked(running: false, inputAttached: false)
                        self.ensureConfigObserver(for: self.engine)
                        self.onError?(error)
                        return
                    }
                }
                self.setRunningStateLocked(running: false, inputAttached: false)
                self.ensureConfigObserver(for: self.engine)
                self.onError?(error)
            }
        }
        tapWatchdogWorkItem = work
        audioQueue.asyncAfter(deadline: .now() + 1.0, execute: work)
    }

    private func attachInputTapToRunningEngineLocked() throws {
        guard let captureFormat else {
            throw AudioEngineError.formatCreationFailed
        }
        let busFormat = engine.inputNode.outputFormat(forBus: 0)
        let hwFormat = engine.inputNode.inputFormat(forBus: 0)
        let effectiveInputFormat: AVAudioFormat
        if busFormat.sampleRate > 0 && busFormat.channelCount > 0 {
            effectiveInputFormat = busFormat
        } else if hwFormat.sampleRate > 0 && hwFormat.channelCount > 0 {
            effectiveInputFormat = hwFormat
        } else {
            throw AudioEngineError.formatCreationFailed
        }

        let converterInputFormat: AVAudioFormat
        if effectiveInputFormat.channelCount > 1 {
            guard let monoFormat = Self.makeMonoFloatFormat(sampleRate: effectiveInputFormat.sampleRate) else {
                throw AudioEngineError.formatCreationFailed
            }
            converterInputFormat = monoFormat
        } else {
            converterInputFormat = effectiveInputFormat
        }
        guard let newConverter = AVAudioConverter(from: converterInputFormat, to: captureFormat) else {
            throw AudioEngineError.converterCreationFailed
        }
        self.converter = newConverter
        self.captureAccumulator.removeAll(keepingCapacity: true)
        self.didLogTapBufferFormat = false

        engine.inputNode.removeTap(onBus: 0)
        engine.inputNode.installTap(onBus: 0, bufferSize: 1024, format: nil) { [weak self] buffer, _ in
            guard let self else { return }
            self.recordTapCallback()
            guard let copied = Self.copyPCMBuffer(buffer) else { return }
            self.processCapturedBuffer(copied)
        }
        tapWatchdogRetriedForGeneration = false
        setRunningStateLocked(running: true, inputAttached: true)
        armTapLivenessWatchdogLocked()
    }

    /// Waits for the next incoming audio tap buffer to be processed and delivered
    /// via `onAudioChunk` (capped at `maxWaitMs`) before invoking `completion`.
    /// Prevents PTT release from truncating the final word sitting in CoreAudio's tap buffer.
    func flushNextTapBuffer(
        maxWaitMs: Int = 120,
        completion: @escaping @Sendable () -> Void
    ) {
        let clampedMs = min(max(maxWaitMs, 0), 500)
        audioQueue.async { [weak self] in
            guard let self else {
                completion()
                return
            }
            guard self.isRunning, self.isInputAttached, !self.isMuted, clampedMs > 0 else {
                completion()
                return
            }
            self.nextTapFlushWaiterID &+= 1
            let waiterID = self.nextTapFlushWaiterID
            let timeoutWork = DispatchWorkItem { [weak self] in
                guard let self else { return }
                if let idx = self.tapFlushWaiters.firstIndex(where: { $0.id == waiterID }) {
                    let expired = self.tapFlushWaiters.remove(at: idx)
                    expired.completion()
                }
            }
            self.tapFlushWaiters.append(
                TapFlushWaiter(id: waiterID, timeoutWork: timeoutWork, completion: completion)
            )
            self.audioQueue.asyncAfter(
                deadline: .now() + .milliseconds(clampedMs),
                execute: timeoutWork
            )
        }
    }

    private func completeTapFlushWaitersLocked() {
        guard !tapFlushWaiters.isEmpty else { return }
        let waiters = tapFlushWaiters
        tapFlushWaiters.removeAll(keepingCapacity: false)
        for waiter in waiters {
            waiter.timeoutWork.cancel()
            waiter.completion()
        }
    }

    func setMuted(_ muted: Bool) {
        audioQueue.async {
            self.isMuted = muted
            if muted {
                self.completeTapFlushWaitersLocked()
                self.captureAccumulator.removeAll(keepingCapacity: true)
                self.lastReportedLevel = -1.0
            }
        }
    }

    /// Enqueues incoming 24 kHz s16le mono PCM bytes for immediate playback when playback is enabled.
    /// Buffers chunks in a bounded pre-roll queue while async playback startup or reconfiguration is
    /// in flight so opening syllables are not dropped.
    func enqueuePlayback(pcm24kS16LE data: Data) {
        guard !data.isEmpty else { return }
        stateLock.lock()
        let allowed = _playbackEnabledMirror
        stateLock.unlock()
        guard allowed else { return }

        audioQueue.async { [weak self] in
            guard let self,
                  self.playbackEnabled,
                  !self.playbackDegraded
            else {
                return
            }
            if self.isPlaybackAttached && self.isRunning && self.engine.isRunning {
                self.flushPendingPlaybackChunksLocked()
                self.schedulePCMChunkLocked(data)
            } else {
                self.pendingPlaybackChunks.append(data)
                self.pendingPlaybackBytes += data.count
                while self.pendingPlaybackBytes > Self.maxPendingPlaybackBytes && !self.pendingPlaybackChunks.isEmpty {
                    let dropped = self.pendingPlaybackChunks.removeFirst()
                    self.pendingPlaybackBytes = max(0, self.pendingPlaybackBytes - dropped.count)
                }
            }
        }
    }

    private func schedulePCMChunkLocked(_ data: Data) {
        guard playbackEnabled,
              isPlaybackAttached,
              isRunning,
              engine.isRunning,
              let playbackFormat
        else {
            return
        }
        let sampleCount = data.count / MemoryLayout<Int16>.size
        guard sampleCount > 0,
              let buffer = AVAudioPCMBuffer(
                pcmFormat: playbackFormat,
                frameCapacity: AVAudioFrameCount(sampleCount)
              ),
              let channel = buffer.floatChannelData?[0]
        else {
            return
        }

        buffer.frameLength = AVAudioFrameCount(sampleCount)
        data.withUnsafeBytes { rawBuffer in
            guard let base = rawBuffer.baseAddress else { return }
            let scale: Float = 1.0 / 32768.0
            for i in 0..<sampleCount {
                let lo = UInt16(base.load(fromByteOffset: i * 2, as: UInt8.self))
                let hi = UInt16(base.load(fromByteOffset: i * 2 + 1, as: UInt8.self))
                let sample = Int16(bitPattern: lo | (hi << 8))
                channel[i] = Float(sample) * scale
            }
        }

        playerNode.scheduleBuffer(buffer, completionHandler: nil)
        if !playerNode.isPlaying {
            guard engine.isRunning else { return }
            playerNode.play()
        }
    }

    private func flushPendingPlaybackChunksLocked() {
        guard !pendingPlaybackChunks.isEmpty else { return }
        let queued = pendingPlaybackChunks
        pendingPlaybackChunks.removeAll(keepingCapacity: false)
        pendingPlaybackBytes = 0
        for chunk in queued {
            schedulePCMChunkLocked(chunk)
        }
    }

    private func clearPendingPlaybackChunksLocked() {
        pendingPlaybackChunks.removeAll(keepingCapacity: false)
        pendingPlaybackBytes = 0
    }

    /// Immediately flushes queued playback buffers on user barge-in when playback is enabled.
    func flush() {
        stateLock.lock()
        let allowed = _playbackEnabledMirror
        stateLock.unlock()
        guard allowed else { return }

        audioQueue.async { [weak self] in
            guard let self else { return }
            self.clearPendingPlaybackChunksLocked()
            guard self.playbackEnabled,
                  self.isPlaybackAttached,
                  self.isRunning
            else {
                return
            }
            self.playerNode.stop()
            self.playerNode.reset()
            guard self.engine.isRunning else { return }
            self.playerNode.play()
        }
    }

    // MARK: - Internal Configuration

    private static func isRecoverableFormatOrInitError(_ error: Error) -> Bool {
        if case AudioEngineError.formatCreationFailed = error {
            return true
        }
        let nsErr = error as NSError
        // -10868: kAudioUnitErr_FormatNotSupported
        // -10875: kAudioUnitErr_FailedInitialization
        // -10851: kAudioUnitErr_InvalidPropertyValue
        // -10877: kAudioUnitErr_InvalidElement
        let recoverableCodes: Set<Int> = [-10868, -10875, -10851, -10877]
        return recoverableCodes.contains(nsErr.code)
    }

    private func waitForVPIOTeardownSettleIfNeeded(minSettleSeconds: TimeInterval = 0.15) {
        guard lastVPIOTeardownTime > 0 else { return }
        let elapsed = ProcessInfo.processInfo.systemUptime - lastVPIOTeardownTime
        let remaining = minSettleSeconds - elapsed
        if remaining > 0.005 {
            usleep(useconds_t(min(remaining, 0.25) * 1_000_000.0))
        }
    }

    private func configureAndStartLocked(enableCapture: Bool) throws {
        stateLock.lock()
        _isReconfiguring = true
        stateLock.unlock()
        defer {
            stateLock.lock()
            _lastReconfigCompletedTime = ProcessInfo.processInfo.systemUptime
            _isReconfiguring = false
            stateLock.unlock()
        }

        if !enableCapture && !playbackEnabled {
            stopEngineOnlyLocked()
            return
        }

        replaceEngineLocked(disableVoiceProcessing: true)
        waitForVPIOTeardownSettleIfNeeded(minSettleSeconds: 0.12)

        if !enableCapture {
            do {
                try startPlaybackOnlyEngineLocked()
                setPlaybackDegradedLocked(false)
                lastHardwareSignature = captureHardwareSignatureLocked()
                ensureConfigObserver(for: engine)
                return
            } catch {
                guard Self.isRecoverableFormatOrInitError(error) else { throw error }
                replaceEngineLocked(disableVoiceProcessing: false)
                usleep(150_000)
                try startPlaybackOnlyEngineLocked()
                setPlaybackDegradedLocked(false)
                lastHardwareSignature = captureHardwareSignatureLocked()
                ensureConfigObserver(for: engine)
                return
            }
        }

        // Stage 1: Enable macOS hardware Voice Processing (AEC) by default so system
        // speaker playback (YouTube, music, browser video) is cancelled from the
        // mic signal even in silent capture-only mode. Automatically falls back
        // to plain AUHAL on Bluetooth/AirPods/split devices if VPIO fails to start,
        // and caches the working fallback stage per AudioHardwareSignature so
        // subsequent cold PTT starts skip 150-500 ms failure sleeps.
        let preStartSig = captureHardwareSignatureLocked()
        let cachedStage: CaptureFallbackStage? = (preStartSig.inputDeviceID != 0)
            ? cachedCaptureStageByHardware[preStartSig]
            : nil

        if cachedStage == .captureOnlyAUHAL, playbackEnabled {
            do {
                try startEngineLocked(
                    voiceProcessing: false,
                    enablePlayback: false
                )
                setPlaybackDegradedLocked(true)
                let sig = captureHardwareSignatureLocked()
                lastHardwareSignature = sig
                recordFallbackStageLocked(.captureOnlyAUHAL, for: sig)
                ensureConfigObserver(for: engine)
                if !didNotifyPlaybackDegraded {
                    didNotifyPlaybackDegraded = true
                    onPlaybackDegraded?(
                        "Voice playback is unavailable on the current audio output device; continuing with microphone capture only."
                    )
                }
                return
            } catch {
                cachedCaptureStageByHardware.removeValue(forKey: preStartSig)
                replaceEngineLocked(disableVoiceProcessing: false)
            }
        }

        let skipVPIOFromCache = (cachedStage == .plainAUHAL || cachedStage == .captureOnlyAUHAL)
        let useVP = !Self.voiceProcessingDisabledByEnv && !skipVPIOFromCache
        var lastError: Error?

        if useVP {
            do {
                try startEngineLocked(
                    voiceProcessing: true,
                    enablePlayback: playbackEnabled
                )
                setPlaybackDegradedLocked(false)
                let sig = captureHardwareSignatureLocked()
                lastHardwareSignature = sig
                recordFallbackStageLocked(.vpio, for: sig)
                ensureConfigObserver(for: engine)
                return
            } catch {
                lastError = error
                // Tear down the failed VPIO engine and let coreaudiod finish destroying
                // the VPIO aggregate device before opening plain AUHAL (prevents -10868).
                replaceEngineLocked(disableVoiceProcessing: true)
                usleep(150_000)
            }
        }

        // Stage 2: Plain AUHAL with native bus format (`format: nil`).
        do {
            try startEngineLocked(
                voiceProcessing: false,
                enablePlayback: playbackEnabled
            )
            setPlaybackDegradedLocked(false)
            let sig = captureHardwareSignatureLocked()
            lastHardwareSignature = sig
            recordFallbackStageLocked(.plainAUHAL, for: sig)
            ensureConfigObserver(for: engine)
            return
        } catch {
            lastError = error
            guard Self.isRecoverableFormatOrInitError(error) else {
                if skipVPIOFromCache {
                    cachedCaptureStageByHardware.removeValue(forKey: preStartSig)
                }
                throw error
            }
        }

        // Stage 3: Retry plain AUHAL on a brand-new AVAudioEngine after a 200 ms
        // CoreAudio route-settle pause (recovers from transient -10868/-10875 while
        // Bluetooth/USB/VPIO devices finish renegotiating their hardware sample rate).
        replaceEngineLocked(disableVoiceProcessing: false)
        usleep(200_000)
        do {
            try startEngineLocked(
                voiceProcessing: false,
                enablePlayback: playbackEnabled
            )
            setPlaybackDegradedLocked(false)
            let sig = captureHardwareSignatureLocked()
            lastHardwareSignature = sig
            recordFallbackStageLocked(.plainAUHAL, for: sig)
            ensureConfigObserver(for: engine)
            return
        } catch {
            lastError = error
            guard playbackEnabled, Self.isRecoverableFormatOrInitError(error) else {
                if skipVPIOFromCache {
                    cachedCaptureStageByHardware.removeValue(forKey: preStartSig)
                }
                throw error
            }
        }

        // Stage 4: Capture-only AUHAL fallback when split/HDMI/Bluetooth output format
        // prevented attaching 24 kHz playback alongside capture.
        replaceEngineLocked(disableVoiceProcessing: false)
        usleep(150_000)
        do {
            try startEngineLocked(
                voiceProcessing: false,
                enablePlayback: false
            )
            setPlaybackDegradedLocked(true)
            let sig = captureHardwareSignatureLocked()
            lastHardwareSignature = sig
            recordFallbackStageLocked(.captureOnlyAUHAL, for: sig)
            ensureConfigObserver(for: engine)
            if !didNotifyPlaybackDegraded {
                didNotifyPlaybackDegraded = true
                onPlaybackDegraded?(
                    "Voice playback is unavailable on the current audio output device; continuing with microphone capture only."
                )
            }
            return
        } catch {
            if skipVPIOFromCache {
                cachedCaptureStageByHardware.removeValue(forKey: preStartSig)
            }
            throw lastError ?? error
        }
    }

    private func startPlaybackOnlyEngineLocked() throws {
        guard playbackEnabled, let playbackFormat else {
            throw AudioEngineError.formatCreationFailed
        }
        let outFormat = engine.outputNode.outputFormat(forBus: 0)
        guard outFormat.sampleRate > 0, outFormat.channelCount > 0 else {
            throw AudioEngineError.formatCreationFailed
        }
        if playerNode.engine == nil {
            engine.attach(playerNode)
        }
        engine.connect(playerNode, to: engine.mainMixerNode, format: playbackFormat)
        isPlaybackAttached = true
        engine.prepare()
        do {
            try engine.start()
        } catch {
            isPlaybackAttached = false
            throw error
        }
        guard engine.isRunning else {
            isPlaybackAttached = false
            throw AudioEngineError.formatCreationFailed
        }
        playerNode.play()
        setRunningStateLocked(running: true, inputAttached: false)
        flushPendingPlaybackChunksLocked()
    }

    private func startEngineLocked(
        voiceProcessing: Bool,
        enablePlayback: Bool,
        isWatchdogRecovery: Bool = false
    ) throws {
        guard let captureFormat else {
            throw AudioEngineError.formatCreationFailed
        }

        if voiceProcessing {
            try engine.inputNode.setVoiceProcessingEnabled(true)
            // Mark VPIO active immediately so any subsequent throw before `engine.start()`
            // still runs VPIO disable + teardown settle in `replaceEngineLocked`.
            vpioActive = true
            engine.inputNode.isVoiceProcessingBypassed = false
            engine.inputNode.isVoiceProcessingAGCEnabled = true
            // Cancel system speaker bleed without ducking/muffling the user's music or video playback.
            engine.inputNode.voiceProcessingOtherAudioDuckingConfiguration =
                AVAudioVoiceProcessingOtherAudioDuckingConfiguration(
                    enableAdvancedDucking: false,
                    duckingLevel: .min
                )
            // NOTE: Do NOT touch `engine.mainMixerNode` or `engine.outputNode` when
            // `enablePlayback == false` — instantiating an unconnected output node under
            // VPIO fails `kAUInitialize` (-10875) on macOS and breaks input tap delivery!
        }

        if enablePlayback {
            guard let playbackFormat else {
                throw AudioEngineError.formatCreationFailed
            }
            let outFormat = engine.outputNode.outputFormat(forBus: 0)
            guard outFormat.sampleRate > 0, outFormat.channelCount > 0 else {
                throw AudioEngineError.formatCreationFailed
            }
            if playerNode.engine == nil {
                engine.attach(playerNode)
            }
            engine.connect(playerNode, to: engine.mainMixerNode, format: playbackFormat)
            isPlaybackAttached = true
        } else {
            isPlaybackAttached = false
        }

        let busFormat = engine.inputNode.outputFormat(forBus: 0)
        let hwFormat = engine.inputNode.inputFormat(forBus: 0)
        let effectiveInputFormat: AVAudioFormat
        if busFormat.sampleRate > 0 && busFormat.channelCount > 0 {
            effectiveInputFormat = busFormat
        } else if hwFormat.sampleRate > 0 && hwFormat.channelCount > 0 {
            effectiveInputFormat = hwFormat
        } else {
            throw AudioEngineError.formatCreationFailed
        }

        let converterInputFormat: AVAudioFormat
        if effectiveInputFormat.channelCount > 1 {
            guard let monoFormat = Self.makeMonoFloatFormat(sampleRate: effectiveInputFormat.sampleRate) else {
                throw AudioEngineError.formatCreationFailed
            }
            converterInputFormat = monoFormat
        } else {
            converterInputFormat = effectiveInputFormat
        }
        guard let newConverter = AVAudioConverter(from: converterInputFormat, to: captureFormat) else {
            throw AudioEngineError.converterCreationFailed
        }
        self.converter = newConverter
        self.captureAccumulator.removeAll(keepingCapacity: true)
        self.didLogTapBufferFormat = false

        engine.inputNode.removeTap(onBus: 0)
        // Always pass `format: nil` so CoreAudio uses the hardware/VPIO bus's native
        // format without throwing ObjC NSExceptions or -10868/-10875 on non-48kHz/Bluetooth devices.
        engine.inputNode.installTap(onBus: 0, bufferSize: 1024, format: nil) { [weak self] buffer, _ in
            guard let self else { return }
            self.recordTapCallback()
            guard let copied = Self.copyPCMBuffer(buffer) else { return }
            self.processCapturedBuffer(copied)
        }
        isInputAttached = true

        engine.prepare()
        do {
            try engine.start()
        } catch {
            engine.inputNode.removeTap(onBus: 0)
            isInputAttached = false
            if voiceProcessing {
                try? engine.inputNode.setVoiceProcessingEnabled(false)
                lastVPIOTeardownTime = ProcessInfo.processInfo.systemUptime
            }
            vpioActive = false
            isPlaybackAttached = false
            throw error
        }
        guard engine.isRunning else {
            engine.inputNode.removeTap(onBus: 0)
            isInputAttached = false
            vpioActive = false
            isPlaybackAttached = false
            throw AudioEngineError.formatCreationFailed
        }
        vpioActive = voiceProcessing
        if enablePlayback {
            playerNode.play()
        }
        tapWatchdogRetriedForGeneration = isWatchdogRecovery
        setRunningStateLocked(running: true, inputAttached: true)
        if enablePlayback {
            flushPendingPlaybackChunksLocked()
        }
        if !isWatchdogRecovery {
            armTapLivenessWatchdogLocked()
        }
    }

    private static func makeMonoFloatFormat(sampleRate: Double) -> AVAudioFormat? {
        AVAudioFormat(
            commonFormat: .pcmFormatFloat32,
            sampleRate: sampleRate,
            channels: 1,
            interleaved: false
        )
    }

    /// Extracts channel 0 of multi-channel input (e.g. macOS 9-ch Voice Processing
    /// aggregate or multi-ch USB mics) into a 1-ch Float32 buffer at the native rate.
    private static func extractMonoChannel0(_ buffer: AVAudioPCMBuffer) -> AVAudioPCMBuffer? {
        let frameLength = buffer.frameLength
        guard frameLength > 0,
              let monoFormat = makeMonoFloatFormat(sampleRate: buffer.format.sampleRate),
              let monoBuffer = AVAudioPCMBuffer(pcmFormat: monoFormat, frameCapacity: frameLength),
              let dst = monoBuffer.floatChannelData?[0]
        else {
            return nil
        }
        monoBuffer.frameLength = frameLength
        let count = Int(frameLength)
        let channels = Int(buffer.format.channelCount)

        switch buffer.format.commonFormat {
        case .pcmFormatFloat32:
            if !buffer.format.isInterleaved, let src = buffer.floatChannelData?[0] {
                memcpy(dst, src, count * MemoryLayout<Float>.size)
                return monoBuffer
            } else if buffer.format.isInterleaved, let src = buffer.floatChannelData?[0] {
                for i in 0..<count {
                    dst[i] = src[i * channels]
                }
                return monoBuffer
            }
        case .pcmFormatInt16:
            let scale: Float = 1.0 / 32768.0
            if !buffer.format.isInterleaved, let src = buffer.int16ChannelData?[0] {
                for i in 0..<count {
                    dst[i] = Float(src[i]) * scale
                }
                return monoBuffer
            } else if buffer.format.isInterleaved, let src = buffer.int16ChannelData?[0] {
                for i in 0..<count {
                    dst[i] = Float(src[i * channels]) * scale
                }
                return monoBuffer
            }
        case .pcmFormatInt32:
            let scale: Float = 1.0 / 2147483648.0
            if !buffer.format.isInterleaved, let src = buffer.int32ChannelData?[0] {
                for i in 0..<count {
                    dst[i] = Float(src[i]) * scale
                }
                return monoBuffer
            } else if buffer.format.isInterleaved, let src = buffer.int32ChannelData?[0] {
                for i in 0..<count {
                    dst[i] = Float(src[i * channels]) * scale
                }
                return monoBuffer
            }
        default:
            break
        }
        return nil
    }

    private struct UncheckedPCMBufferBox: @unchecked Sendable {
        let buffer: AVAudioPCMBuffer
    }

    /// Synchronously copies a CoreAudio tap buffer before dispatching off the realtime audio thread.
    private static func copyPCMBuffer(_ buffer: AVAudioPCMBuffer) -> AVAudioPCMBuffer? {
        let frameLength = buffer.frameLength
        guard frameLength > 0,
              let copy = AVAudioPCMBuffer(pcmFormat: buffer.format, frameCapacity: frameLength)
        else {
            return nil
        }
        copy.frameLength = frameLength
        let srcList = UnsafeMutableAudioBufferListPointer(buffer.mutableAudioBufferList)
        let dstList = UnsafeMutableAudioBufferListPointer(copy.mutableAudioBufferList)
        let count = min(srcList.count, dstList.count)
        for i in 0..<count {
            let bytes = Int(min(srcList[i].mDataByteSize, dstList[i].mDataByteSize))
            if bytes > 0, let src = srcList[i].mData, let dst = dstList[i].mData {
                memcpy(dst, src, bytes)
                dstList[i].mDataByteSize = UInt32(bytes)
            }
        }
        return copy
    }

    private func processCapturedBuffer(_ buffer: AVAudioPCMBuffer) {
        let box = UncheckedPCMBufferBox(buffer: buffer)
        audioQueue.async { [weak self] in
            let buffer = box.buffer
            guard let self, self.isRunning else {
                return
            }
            if !self.didLogTapBufferFormat {
                self.didLogTapBufferFormat = true
                let frames = buffer.frameLength
                let rate = buffer.format.sampleRate
                let channels = buffer.format.channelCount
                let durationMs = rate > 0 ? (Double(frames) / rate) * 1000.0 : 0
                self.stateLock.lock()
                self._lastObservedTapFrameLength = frames
                self.stateLock.unlock()
                let vpioState: NSString = self.vpioActive ? "on" : "off"
                NSLog(
                    "[AudioEngine] tap buffer observed: frameLength=%u sampleRate=%.0f channels=%u duration=%.1fms vpio=%@",
                    frames,
                    rate,
                    channels,
                    durationMs,
                    vpioState
                )
            }
            defer {
                self.completeTapFlushWaitersLocked()
            }
            guard !self.isMuted,
                  let captureFormat = self.captureFormat
            else {
                return
            }

            let sourceBuffer: AVAudioPCMBuffer
            if buffer.format.channelCount > 1 {
                guard let mono = Self.extractMonoChannel0(buffer) else {
                    return
                }
                sourceBuffer = mono
            } else {
                sourceBuffer = buffer
            }

            if self.converter == nil || self.converter?.inputFormat != sourceBuffer.format {
                guard let rebuilt = AVAudioConverter(from: sourceBuffer.format, to: captureFormat) else {
                    return
                }
                self.converter = rebuilt
            }
            guard let converter = self.converter else { return }

            let ratio = captureFormat.sampleRate / max(sourceBuffer.format.sampleRate, 1.0)
            let outCapacity = AVAudioFrameCount(ceil(Double(sourceBuffer.frameLength) * ratio)) + 32
            guard let converted = AVAudioPCMBuffer(pcmFormat: captureFormat, frameCapacity: outCapacity) else {
                return
            }

            var provided = false
            var conversionError: NSError?
            let status = converter.convert(to: converted, error: &conversionError) { _, outStatus in
                if provided {
                    outStatus.pointee = .noDataNow
                    return nil
                }
                provided = true
                outStatus.pointee = .haveData
                return sourceBuffer
            }

            guard status != .error,
                  conversionError == nil,
                  converted.frameLength > 0,
                  let int16Data = converted.int16ChannelData?[0]
            else {
                return
            }

            let frameCount = Int(converted.frameLength)
            let now = ProcessInfo.processInfo.systemUptime
            if now - self.lastLevelReportTime >= 0.065, frameCount > 0 {
                self.lastLevelReportTime = now
                var sumSq: Double = 0
                for i in 0..<frameCount {
                    let s = Double(int16Data[i]) / 32768.0
                    sumSq += s * s
                }
                let rms = sqrt(sumSq / Double(frameCount))
                let rawLevel = min(1.0, max(0.0, rms * 4.5))
                let level = rawLevel < 0.01 ? 0.0 : rawLevel
                let prev = self.lastReportedLevel
                let zeroChanged = (level == 0.0) != (prev == 0.0)
                if prev < 0 || zeroChanged || abs(level - prev) >= 0.01 {
                    self.lastReportedLevel = level
                    self.onAudioLevel?(level)
                }
            }

            let byteCount = frameCount * MemoryLayout<Int16>.size
            self.captureAccumulator.append(
                UnsafeBufferPointer(
                    start: UnsafeRawPointer(int16Data).assumingMemoryBound(to: UInt8.self),
                    count: byteCount
                )
            )

            while self.captureAccumulator.count >= Self.captureChunkBytes {
                var packet = Data(capacity: 1 + Self.captureChunkBytes)
                packet.append(Self.audioPacketPrefix)
                packet.append(self.captureAccumulator.prefix(Self.captureChunkBytes))
                self.captureAccumulator.removeFirst(Self.captureChunkBytes)
                self.onAudioChunk?(packet)
            }
        }
    }

    private func handleConfigurationChange(engineRunning: Bool) {
        let now = ProcessInfo.processInfo.systemUptime
        stateLock.lock()
        let ignoreSelfNotification = _isReconfiguring
            || ((now - _lastReconfigCompletedTime) < 0.15 && _isRunningMirror && engineRunning)
        stateLock.unlock()
        if ignoreSelfNotification {
            return
        }

        audioQueue.async { [weak self] in
            guard let self, self.shouldRun else { return }
            self.reconfigWorkItem?.cancel()
            let work = DispatchWorkItem { [weak self] in
                guard let self, self.shouldRun else { return }
                self.reconfigWorkItem = nil
                // Skip rebuild when the engine is still running and default input/output
                // device IDs + sample formats are completely unchanged (spurious AVAudioEngine notice).
                let currentSig = self.captureHardwareSignatureLocked()
                if self.isRunning,
                   self.engine.isRunning,
                   let prevSig = self.lastHardwareSignature,
                   prevSig == currentSig
                {
                    return
                }
                // A real device/format change occurred: clear cached fallback stages and
                // Stage-4 degradation so VPIO and playback get a fresh attempt on the new route.
                self.cachedCaptureStageByHardware.removeAll()
                self.setPlaybackDegradedLocked(false)
                let enableCapture = self.wantsCapture
                    && AVCaptureDevice.authorizationStatus(for: .audio) == .authorized
                do {
                    try self.configureAndStartLocked(enableCapture: enableCapture)
                } catch {
                    self.setRunningStateLocked(running: false, inputAttached: false)
                    self.ensureConfigObserver(for: self.engine)
                    self.onError?(error)
                }
            }
            self.reconfigWorkItem = work
            self.audioQueue.asyncAfter(deadline: .now() + 0.2, execute: work)
        }
    }
}
