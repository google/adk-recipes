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
import Foundation
import Speech

/// Streaming on-device speech-to-text fastpath for speculative local commands.
/// `app/speech.js:32-99`, backed by Apple's `SFSpeechRecognizer` with
/// `requiresOnDeviceRecognition = true`.
///
/// - Consumes 20 ms 16 kHz s16le mono PCM blocks (`640` bytes, with or without
///   `AudioEngine.audioPacketPrefix`).
/// - Maintains a 280 ms (14-block) pre-speech ring buffer, opens a live streaming
///   `SFSpeechAudioBufferRecognitionRequest` immediately at speech onset, appends
///   20 ms audio blocks as they arrive (feeding both read-only `preopen_hint` partial
///   detection and speculative short-command recognition), and calls `endAudio()` on
///   the silence pause instead of batch-decoding after the pause.
/// - Immediately cancels/restarts if speech resumes (`loud`) after `endAudio()`.
/// - Gracefully gated: ONLY runs when `SFSpeechRecognizer.authorizationStatus() == .authorized`
///   and `ADK_COMPUTER_USE_LOCAL_STT` is not disabled (`0`/`false`/`no`). Authorization
///   is requested via `requestAuthorizationIfNeeded` when voice is first enabled,
///   and never affects `AudioEngine`.
final class LocalSpeechFastpath: @unchecked Sendable {
    /// Read-only speculative hint emitted when partial speech stably matches
    /// `"open <allowlisted_installed_app> and ..."` for `>= 600 ms`.
    struct PreopenHint: Sendable, Equatable {
        let appName: String
        let bundleId: String
        let partialText: String
        let stableMs: Int
    }

    static let sampleRate: Double = AudioEngine.captureSampleRate // 16_000 Hz
    static let blockBytes: Int = AudioEngine.captureChunkBytes    // 640 bytes (20 ms)
    static let preSpeechRingBlocks: Int = 14                      // 280 ms
    static let onsetLoudBlocks: Int = 4                           // 80 ms
    static let pauseBlocks: Int = 13                              // 260 ms local STT pause threshold
    static let speculativeLeadBlocks: Int = 7                     // trigger at pauseBlocks - 7 = 6 (120 ms)
    static let maxSpeculativeUtteranceBlocks: Int = 150           // 3.0 s
    static let maxUtteranceBlocks: Int = 1_500                    // 30.0 s
    static let maxSpeculativeAttempts: Int = 2
    static let loudAmplitudeThreshold: Double = 380.0
    static let postCommitWaitSeconds: TimeInterval = 0.45
    static let forceCommitWaitSeconds: TimeInterval = 0.50
    static let preopenStabilitySeconds: TimeInterval = 0.60
    static let maxPreopenStreamBlocks: Int = 250                  // 5.0 s ceiling for live pre-open stream

    private static var disabledByEnv: Bool {
        let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_LOCAL_STT"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        return raw == "0" || raw == "false" || raw == "no"
    }

    var onSpeculativeTranscript: (@Sendable (String, Bool) -> Void)?
    var onSpeechOnset: (@Sendable () -> Void)?
    /// Fired at most once per utterance when partial speech stably matches
    /// `"open <allowlisted_installed_app> and ..."` for `>= 600 ms`.
    var onPreopenHint: (@Sendable (PreopenHint) -> Void)?

    private let queue = DispatchQueue(label: "com.google.adk.computer-use.mac.localstt", qos: .userInitiated)
    private let stateLock = NSLock()
    private var _isEnabledMirror: Bool = false
    private var _wakeWord: String = "Hey ADK"

    // Accessed exclusively on `queue`.
    private var isListening: Bool = false
    private var recognizer: SFSpeechRecognizer?
    private var recognitionFormat: AVAudioFormat?
    private var parts: [Data] = []
    private var loudCount: Int = 0
    private var quietCount: Int = 0
    private var speechActive: Bool = false
    private var attempts: Int = 0

    // In-flight streaming recognition state (accessed exclusively on `queue`).
    private var speculativeGeneration: UInt64 = 0
    private var activeForceCommitToken: UInt64 = 0
    private var pendingForceCommitToken: UInt64 = 0
    private var forceCommitDeadline: TimeInterval = 0
    private var pendingTask: SFSpeechRecognitionTask?
    private var pendingRequest: SFSpeechAudioBufferRecognitionRequest?
    private var pendingTranscript: String?
    private var pendingAudioEnded: Bool = false
    private var pendingFinished: Bool = false
    private var pendingCommitted: Bool = false
    private var streamExceededSpeculativeCap: Bool = false
    private var commitDeadlineWorkItem: DispatchWorkItem?

    // Streaming partial-speech pre-open stability state (accessed exclusively on `queue`).
    private var preopenCandidateBundleId: String?
    private var preopenCandidateAppName: String?
    private var preopenCandidatePartialText: String?
    private var preopenCandidateSinceUptime: TimeInterval = 0
    private var preopenEmittedForUtterance: Bool = false
    private var preopenStabilityWorkItem: DispatchWorkItem?

    init() {
        self.recognitionFormat = AVAudioFormat(
            commonFormat: .pcmFormatFloat32,
            sampleRate: Self.sampleRate,
            channels: 1,
            interleaved: false
        )
    }

    deinit {
        commitDeadlineWorkItem?.cancel()
        preopenStabilityWorkItem?.cancel()
        if !pendingAudioEnded {
            pendingRequest?.endAudio()
        }
        pendingTask?.cancel()
    }

    /// Requests Speech Recognition authorization if currently `.notDetermined`,
    /// returning the resulting authorization state on `@MainActor`.
    static func requestAuthorizationIfNeeded(
        completion: @escaping @MainActor (Bool) -> Void
    ) {
        guard !disabledByEnv else {
            Task { @MainActor in
                completion(false)
            }
            return
        }
        switch SFSpeechRecognizer.authorizationStatus() {
        case .authorized:
            Task { @MainActor in
                completion(true)
            }
        case .notDetermined:
            SFSpeechRecognizer.requestAuthorization { newStatus in
                let authorized = (newStatus == .authorized)
                Task { @MainActor in
                    completion(authorized)
                }
            }
        case .denied, .restricted:
            Task { @MainActor in
                completion(false)
            }
        @unknown default:
            Task { @MainActor in
                completion(false)
            }
        }
    }

    /// Updates the active wake phrase stripped from speculative partial speech
    /// before checking for `"open <app> and ..."` pre-open hints.
    func setWakeWord(_ wakeWord: String) {
        let trimmed = wakeWord.trimmingCharacters(in: .whitespacesAndNewlines)
        let normalized = trimmed.isEmpty ? "Hey ADK" : trimmed
        stateLock.lock()
        _wakeWord = normalized
        stateLock.unlock()
    }

    var currentWakeWord: String {
        stateLock.lock()
        defer { stateLock.unlock() }
        return _wakeWord
    }

    /// Enables or disables local speculative STT tracking (e.g. tied to mic unmute).
    /// Checks `SFSpeechRecognizer.authorizationStatus() == .authorized` without ever
    /// presenting a system authorization dialog.
    func setListening(_ listening: Bool) {
        let canRun = listening
            && !Self.disabledByEnv
            && SFSpeechRecognizer.authorizationStatus() == .authorized

        stateLock.lock()
        _isEnabledMirror = canRun
        stateLock.unlock()

        queue.async { [weak self] in
            guard let self else { return }
            self.isListening = canRun
            if !canRun {
                if self.hasInFlightForceCommitLocked {
                    // Preserve an in-flight PTT forced-commit recognition task until
                    // it resolves or `forceCommitDeadline` elapses.
                    self.resetUtteranceBuffersLocked()
                } else {
                    self.resetLocked()
                }
                return
            }
            if self.recognizer == nil {
                self.recognizer = Self.makeOnDeviceRecognizer()
            }
            if self.recognizer == nil {
                self.isListening = false
                self.stateLock.lock()
                self._isEnabledMirror = false
                self.stateLock.unlock()
            }
        }
    }

    /// Forces an immediate commit of any in-flight speculative recognition or
    /// buffered active utterance (e.g. on Push-to-Talk key release), keeping
    /// the recognition task alive up to 500 ms so a post-release result still delivers.
    func forceCommit() {
        queue.async { [weak self] in
            guard let self, self.isListening else { return }

            if !self.streamExceededSpeculativeCap,
               self.pendingTask != nil || self.pendingFinished
            {
                if self.pendingCommitted && self.pendingForceCommitToken != 0 {
                    return
                }
                self.resetUtteranceBuffersLocked()
                self.clearPreopenCandidateLocked()
                self.activeForceCommitToken &+= 1
                let token = self.activeForceCommitToken
                self.pendingForceCommitToken = token
                self.forceCommitDeadline = ProcessInfo.processInfo.systemUptime + Self.forceCommitWaitSeconds
                if !self.pendingAudioEnded {
                    self.pendingAudioEnded = true
                    self.pendingRequest?.endAudio()
                }
                // Wait for Apple's recognizer to emit `result.isFinal` (up to 500ms)
                // instead of firing half-finished partial text immediately.
                self.commitPendingLocked(forceCommitToken: token)
                return
            }

            if self.speechActive,
               !self.parts.isEmpty,
               self.parts.count <= Self.maxSpeculativeUtteranceBlocks
            {
                let blocks = self.parts
                self.resetUtteranceBuffersLocked()
                self.startStreamingRecognitionLocked(initialBlocks: blocks, endImmediately: true)
                if self.pendingTask != nil {
                    self.activeForceCommitToken &+= 1
                    let token = self.activeForceCommitToken
                    self.pendingForceCommitToken = token
                    self.forceCommitDeadline = ProcessInfo.processInfo.systemUptime + Self.forceCommitWaitSeconds
                    self.commitPendingLocked(forceCommitToken: token)
                }
            }
        }
    }

    /// Resets buffered audio and aborts any in-flight speculative recognition.
    func reset() {
        queue.async { [weak self] in
            self?.resetLocked()
        }
    }

    /// Permanently stops local speculative STT and releases recognition resources.
    func stop() {
        stateLock.lock()
        _isEnabledMirror = false
        stateLock.unlock()

        queue.async { [weak self] in
            guard let self else { return }
            self.isListening = false
            self.resetLocked()
            self.recognizer = nil
        }
    }

    /// Feeds one 20 ms audio packet from `AudioEngine.onAudioChunk` (prefixed with
    /// `0x01`, or raw 640-byte 16 kHz s16le mono PCM). Fast no-op when gated off.
    func pushAudioPacket(_ packet: Data) {
        stateLock.lock()
        let active = _isEnabledMirror
        stateLock.unlock()
        guard active else { return }

        let pcm: Data
        if packet.count == Self.blockBytes + 1, packet.first == AudioEngine.audioPacketPrefix {
            pcm = Data(packet.dropFirst())
        } else if packet.count == Self.blockBytes {
            pcm = packet
        } else {
            return
        }

        queue.async { [weak self] in
            self?.processBlockLocked(pcm)
        }
    }

    // MARK: - Internal State Machine (queue-isolated)

    static let forcedLocaleIdentifier: String = "en-US"

    private static func makeOnDeviceRecognizer() -> SFSpeechRecognizer? {
        guard !disabledByEnv,
              SFSpeechRecognizer.authorizationStatus() == .authorized
        else {
            return nil
        }
        // Hardcode en-US exclusively so local on-device STT never drifts into non-English
        // system locales or misinterprets English speech as Spanish/Italian/French.
        guard let enUS = SFSpeechRecognizer(locale: Locale(identifier: forcedLocaleIdentifier)),
              enUS.supportsOnDeviceRecognition
        else {
            return nil
        }
        return enUS
    }

    private func processBlockLocked(_ block: Data) {
        guard isListening, block.count == Self.blockBytes else { return }
        let loud = Self.isLoud(block)
        parts.append(block)

        if !speechActive {
            if parts.count > Self.preSpeechRingBlocks {
                parts.removeFirst(parts.count - Self.preSpeechRingBlocks)
            }
            loudCount = loud ? (loudCount + 1) : 0
            if loudCount >= Self.onsetLoudBlocks {
                speechActive = true
                quietCount = 0
                attempts = 1
                streamExceededSpeculativeCap = false
                preopenEmittedForUtterance = false
                clearPreopenCandidateLocked()
                // Open the streaming recognition request immediately at speech onset
                // and seed it with the 280 ms pre-speech ring buffer.
                startStreamingRecognitionLocked(initialBlocks: parts, endImmediately: false)
                onSpeechOnset?()
            }
            return
        }

        // Speech is active: track length caps and stream incoming 20 ms blocks live.
        if parts.count > Self.maxSpeculativeUtteranceBlocks {
            streamExceededSpeculativeCap = true
        }

        if loud {
            quietCount = 0
            // If we already called `endAudio()` on an earlier pause and speech resumed,
            // reopen a fresh streaming task with the accumulated utterance if still within cap.
            if pendingAudioEnded || pendingCommitted || pendingFinished {
                if !streamExceededSpeculativeCap,
                   attempts < Self.maxSpeculativeAttempts
                {
                    attempts += 1
                    startStreamingRecognitionLocked(initialBlocks: parts, endImmediately: false)
                } else {
                    discardPendingLocked()
                }
            } else {
                appendBlockToStreamingRecognitionLocked(block)
            }
        } else {
            quietCount += 1
            if !pendingAudioEnded {
                appendBlockToStreamingRecognitionLocked(block)
            }
        }

        // Stop streaming long dictation once both speculative and pre-open ceilings pass.
        if parts.count > max(Self.maxSpeculativeUtteranceBlocks, Self.maxPreopenStreamBlocks),
           pendingTask != nil
        {
            discardPendingLocked()
        }

        // At the early silence pause (`pauseBlocks - speculativeLeadBlocks`), finalize
        // the already-warm streaming request via `endAudio()` instead of batch-decoding.
        let triggerQuietBlock = Self.pauseBlocks - Self.speculativeLeadBlocks
        if quietCount == triggerQuietBlock,
           !streamExceededSpeculativeCap,
           !pendingAudioEnded,
           pendingRequest != nil
        {
            pendingAudioEnded = true
            pendingRequest?.endAudio()
        }

        if quietCount >= Self.pauseBlocks || parts.count >= Self.maxUtteranceBlocks {
            let shouldCommitPending = !streamExceededSpeculativeCap
                && (pendingTask != nil || pendingFinished)
            resetUtteranceBuffersLocked()
            clearPreopenCandidateLocked()
            if shouldCommitPending {
                if !pendingAudioEnded {
                    pendingAudioEnded = true
                    pendingRequest?.endAudio()
                }
                commitPendingLocked()
            } else {
                discardPendingLocked()
            }
        }
    }

    // MARK: - Speculative Partial-Speech Pre-Open Hint (>= 600 ms stability)

    /// Parses `"open <app> and ..."` prefixes from live partial transcripts and resolves
    /// `<app>` strictly against `AppNameIndex.shared.resolveAllowlistedPreopenApp(for:)`.
    static func extractPreopenCandidate(
        from partialText: String,
        appIndex: AppNameIndex = .shared,
        wakeWord: String? = nil
    ) -> IndexedApp? {
        let collapsed = partialText
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .components(separatedBy: .whitespacesAndNewlines)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
        guard !collapsed.isEmpty else { return nil }

        var remainder = collapsed.lowercased()
        var wakePrefixes: [String] = [
            "hey adk computer use",
            "adk computer use",
            "hey computer use",
            "computer use",
            "hey adk",
            "adk",
        ]
        if let rawWake = wakeWord?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased(),
           !rawWake.isEmpty
        {
            let normalizedWake = rawWake
                .components(separatedBy: .whitespacesAndNewlines)
                .filter { !$0.isEmpty }
                .joined(separator: " ")
            if !normalizedWake.isEmpty, !wakePrefixes.contains(normalizedWake) {
                wakePrefixes.append(normalizedWake)
            }
        }
        // Match longest wake phrases first so "hey adk computer use" wins over "hey adk".
        wakePrefixes.sort { $0.count > $1.count }

        let boundarySet = CharacterSet.whitespacesAndNewlines.union(.punctuationCharacters)
        for prefix in wakePrefixes + ["please"] {
            if let stripped = Self.stripLeadingPrefix(prefix, from: remainder, boundarySet: boundarySet) {
                remainder = stripped
            }
        }
        guard remainder.hasPrefix("open ") else { return nil }
        let afterOpen = String(remainder.dropFirst("open ".count))
            .trimmingCharacters(in: .whitespaces)

        // Require explicit `" and"` continuation (either `"<app> and ..."` or trailing `"<app> and"`).
        let appSlice: String
        if let andRange = afterOpen.range(of: " and ") {
            appSlice = String(afterOpen[..<andRange.lowerBound])
        } else if afterOpen.hasSuffix(" and") {
            appSlice = String(afterOpen.dropLast(" and".count))
        } else {
            return nil
        }

        let candidateName = appSlice
            .trimmingCharacters(in: boundarySet)
        guard !candidateName.isEmpty, candidateName.count <= 48 else { return nil }
        return appIndex.resolveAllowlistedPreopenApp(for: candidateName)
    }

    private static func stripLeadingPrefix(
        _ prefix: String,
        from text: String,
        boundarySet: CharacterSet
    ) -> String? {
        guard text.hasPrefix(prefix) else { return nil }
        let afterIndex = text.index(text.startIndex, offsetBy: prefix.count)
        guard afterIndex < text.endIndex else { return nil }
        guard let nextScalar = text[afterIndex].unicodeScalars.first,
              boundarySet.contains(nextScalar)
        else {
            return nil
        }
        return String(text[afterIndex...]).trimmingCharacters(in: boundarySet)
    }

    // MARK: - Streaming On-Device Recognition + Pre-Open Hint (>= 600 ms stability)

    /// Opens a single streaming `SFSpeechAudioBufferRecognitionRequest` at speech onset,
    /// feeding both live `preopen_hint` partial evaluation and low-latency speculative commit.
    private func startStreamingRecognitionLocked(
        initialBlocks: [Data],
        endImmediately: Bool
    ) {
        discardPendingLocked()

        guard SFSpeechRecognizer.authorizationStatus() == .authorized,
              let recognizer,
              recognizer.isAvailable,
              recognizer.supportsOnDeviceRecognition,
              let format = recognitionFormat
        else {
            return
        }

        speculativeGeneration &+= 1
        let gen = speculativeGeneration

        let request = SFSpeechAudioBufferRecognitionRequest()
        request.requiresOnDeviceRecognition = true
        request.shouldReportPartialResults = true
        request.taskHint = .dictation

        pendingRequest = request
        pendingTranscript = nil
        pendingAudioEnded = endImmediately
        pendingFinished = false
        pendingCommitted = false

        let task = recognizer.recognitionTask(with: request) { [weak self] result, error in
            guard let self else { return }
            let text = result?.bestTranscription.formattedString
                .trimmingCharacters(in: .whitespacesAndNewlines)
            let isFinal = result?.isFinal ?? false
            let hasError = error != nil
            let now = ProcessInfo.processInfo.systemUptime

            self.queue.async { [weak self] in
                guard let self, self.speculativeGeneration == gen else { return }
                if let text, !text.isEmpty {
                    self.pendingTranscript = text
                    if !self.pendingCommitted && self.onPreopenHint != nil {
                        self.evaluatePartialTranscriptLocked(text, now: now)
                    }
                }
                let isForced = self.pendingForceCommitToken != 0
                    && self.pendingForceCommitToken == self.activeForceCommitToken
                if isFinal || hasError {
                    self.pendingFinished = true
                    if self.pendingCommitted {
                        self.deliverCommittedTranscriptLocked(isForcedCommit: isForced)
                    }
                }
            }
        }
        pendingTask = task

        if !initialBlocks.isEmpty,
           let buffer = Self.makeFloat32PCMBuffer(from: initialBlocks, format: format)
        {
            request.append(buffer)
        }
        if endImmediately {
            request.endAudio()
        }
    }

    private func appendBlockToStreamingRecognitionLocked(_ block: Data) {
        guard !pendingAudioEnded,
              let request = pendingRequest,
              let format = recognitionFormat
        else {
            return
        }
        if let buffer = Self.makeFloat32PCMBuffer(from: [block], format: format) {
            request.append(buffer)
        }
    }

    private func evaluatePartialTranscriptLocked(_ partialText: String, now: TimeInterval) {
        guard isListening, !preopenEmittedForUtterance else { return }
        guard let matched = Self.extractPreopenCandidate(
            from: partialText,
            wakeWord: currentWakeWord
        ) else {
            clearPreopenCandidateLocked()
            return
        }

        if preopenCandidateBundleId == matched.bundleId {
            preopenCandidatePartialText = partialText
            let elapsed = now - preopenCandidateSinceUptime
            if elapsed >= Self.preopenStabilitySeconds {
                emitPreopenHintLocked(
                    appName: matched.canonicalName,
                    bundleId: matched.bundleId,
                    partialText: partialText,
                    stableMs: Int((elapsed * 1000.0).rounded())
                )
            }
            return
        }

        // New allowlisted app prefix: arm the 600 ms stability window.
        clearPreopenCandidateLocked()
        preopenCandidateBundleId = matched.bundleId
        preopenCandidateAppName = matched.canonicalName
        preopenCandidatePartialText = partialText
        preopenCandidateSinceUptime = now

        let gen = speculativeGeneration
        let expectedBundleId = matched.bundleId
        let work = DispatchWorkItem { [weak self] in
            guard let self,
                  self.isListening,
                  self.speculativeGeneration == gen,
                  !self.preopenEmittedForUtterance,
                  self.preopenCandidateBundleId == expectedBundleId,
                  let appName = self.preopenCandidateAppName,
                  let latestPartial = self.preopenCandidatePartialText
            else {
                return
            }
            let elapsed = ProcessInfo.processInfo.systemUptime - self.preopenCandidateSinceUptime
            guard elapsed >= Self.preopenStabilitySeconds - 0.02 else { return }
            self.emitPreopenHintLocked(
                appName: appName,
                bundleId: expectedBundleId,
                partialText: latestPartial,
                stableMs: Int((elapsed * 1000.0).rounded())
            )
        }
        preopenStabilityWorkItem = work
        queue.asyncAfter(deadline: .now() + Self.preopenStabilitySeconds, execute: work)
    }

    private func emitPreopenHintLocked(
        appName: String,
        bundleId: String,
        partialText: String,
        stableMs: Int
    ) {
        guard !preopenEmittedForUtterance else { return }
        preopenEmittedForUtterance = true
        clearPreopenCandidateLocked()
        let hint = PreopenHint(
            appName: appName,
            bundleId: bundleId,
            partialText: partialText,
            stableMs: max(Int(Self.preopenStabilitySeconds * 1000.0), stableMs)
        )
        onPreopenHint?(hint)
    }

    private func clearPreopenCandidateLocked() {
        preopenStabilityWorkItem?.cancel()
        preopenStabilityWorkItem = nil
        preopenCandidateBundleId = nil
        preopenCandidateAppName = nil
        preopenCandidatePartialText = nil
        preopenCandidateSinceUptime = 0
    }

    private var hasInFlightForceCommitLocked: Bool {
        pendingForceCommitToken != 0
            && pendingForceCommitToken == activeForceCommitToken
            && ProcessInfo.processInfo.systemUptime < forceCommitDeadline
            && (pendingTask != nil || pendingFinished)
    }

    private func commitPendingLocked(forceCommitToken: UInt64 = 0) {
        pendingCommitted = true
        let isForced = forceCommitToken != 0 && forceCommitToken == activeForceCommitToken
        if pendingFinished {
            deliverCommittedTranscriptLocked(isForcedCommit: isForced)
            return
        }
        let gen = speculativeGeneration
        let waitSeconds = isForced ? Self.forceCommitWaitSeconds : Self.postCommitWaitSeconds
        commitDeadlineWorkItem?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self, self.speculativeGeneration == gen else { return }
            let stillForced = forceCommitToken != 0 && forceCommitToken == self.activeForceCommitToken
            self.deliverCommittedTranscriptLocked(isForcedCommit: stillForced)
        }
        commitDeadlineWorkItem = work
        queue.asyncAfter(deadline: .now() + waitSeconds, execute: work)
    }

    private func deliverCommittedTranscriptLocked(isForcedCommit: Bool = false) {
        let transcript = pendingTranscript?.trimmingCharacters(in: .whitespacesAndNewlines)
        discardPendingLocked()
        guard (isListening || isForcedCommit), let transcript, !transcript.isEmpty else { return }
        onSpeculativeTranscript?(transcript, isForcedCommit)
    }

    private func discardPendingLocked() {
        speculativeGeneration &+= 1
        pendingForceCommitToken = 0
        forceCommitDeadline = 0
        commitDeadlineWorkItem?.cancel()
        commitDeadlineWorkItem = nil
        if !pendingAudioEnded {
            pendingRequest?.endAudio()
        }
        pendingTask?.cancel()
        pendingTask = nil
        pendingRequest = nil
        pendingTranscript = nil
        pendingAudioEnded = false
        pendingFinished = false
        pendingCommitted = false
    }

    private func resetUtteranceBuffersLocked() {
        parts.removeAll(keepingCapacity: true)
        loudCount = 0
        quietCount = 0
        speechActive = false
        attempts = 0
        streamExceededSpeculativeCap = false
    }

    private func resetLocked() {
        discardPendingLocked()
        clearPreopenCandidateLocked()
        preopenEmittedForUtterance = false
        resetUtteranceBuffersLocked()
    }

    // MARK: - PCM Helpers

    static func isLoud(_ pcmBlock: Data) -> Bool {
        let sampleCount = pcmBlock.count / MemoryLayout<Int16>.size
        guard sampleCount > 0 else { return false }
        var power: Double = 0
        pcmBlock.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            for i in 0..<sampleCount {
                let lo = UInt16(base.load(fromByteOffset: i * 2, as: UInt8.self))
                let hi = UInt16(base.load(fromByteOffset: i * 2 + 1, as: UInt8.self))
                let sample = Double(Int16(bitPattern: lo | (hi << 8)))
                power += sample * sample
            }
        }
        let threshold = Double(sampleCount) * loudAmplitudeThreshold * loudAmplitudeThreshold
        return power > threshold
    }

    private static func makeFloat32PCMBuffer(
        from blocks: [Data],
        format: AVAudioFormat
    ) -> AVAudioPCMBuffer? {
        let totalBytes = blocks.reduce(0) { $0 + $1.count }
        let sampleCount = totalBytes / MemoryLayout<Int16>.size
        guard sampleCount > 0,
              let buffer = AVAudioPCMBuffer(
                pcmFormat: format,
                frameCapacity: AVAudioFrameCount(sampleCount)
              ),
              let dst = buffer.floatChannelData?[0]
        else {
            return nil
        }

        buffer.frameLength = AVAudioFrameCount(sampleCount)
        let scale: Float = 1.0 / 32768.0
        var writeIndex = 0
        for block in blocks {
            let blockSamples = block.count / MemoryLayout<Int16>.size
            block.withUnsafeBytes { raw in
                guard let base = raw.baseAddress else { return }
                for i in 0..<blockSamples {
                    let lo = UInt16(base.load(fromByteOffset: i * 2, as: UInt8.self))
                    let hi = UInt16(base.load(fromByteOffset: i * 2 + 1, as: UInt8.self))
                    let sample = Int16(bitPattern: lo | (hi << 8))
                    dst[writeIndex] = Float(sample) * scale
                    writeIndex += 1
                }
            }
        }
        return buffer
    }
}
