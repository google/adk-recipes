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
import Testing
@testable import AdkComputerUseMac

@Suite("AudioEngine Capture Lifecycle & Regression Tests", .serialized)
struct AudioEngineTests {

    private final class ChunkCounter: @unchecked Sendable {
        private let lock = NSLock()
        private var chunks: [Data] = []
        private var errors: [Error] = []

        func record(_ data: Data) {
            lock.lock()
            chunks.append(data)
            lock.unlock()
        }

        func recordError(_ err: Error) {
            lock.lock()
            errors.append(err)
            lock.unlock()
        }

        func reset() {
            lock.lock()
            chunks.removeAll()
            errors.removeAll()
            lock.unlock()
        }

        func count() -> Int {
            lock.lock()
            defer { lock.unlock() }
            return chunks.count
        }

        func snapshot() -> ([Data], [Error]) {
            lock.lock()
            defer { lock.unlock() }
            return (chunks, errors)
        }
    }

    private func waitForChunks(
        _ counter: ChunkCounter,
        minCount: Int,
        timeoutSeconds: TimeInterval = 2.5
    ) async -> Int {
        let deadline = ProcessInfo.processInfo.systemUptime + timeoutSeconds
        while ProcessInfo.processInfo.systemUptime < deadline {
            let n = counter.count()
            if n >= minCount {
                return n
            }
            try? await Task.sleep(nanoseconds: 50_000_000)
        }
        return counter.count()
    }

    @Test("AudioEngine delivers 640-byte 0x01 chunks across startAsync, soft stopCapture, re-startAsync, and hard stopCapture")
    func audioEngineStartSoftStopRestartHardStopDeliversChunks() async throws {
        let auth = AVCaptureDevice.authorizationStatus(for: .audio)
        guard auth == .authorized else {
            // Hardware capture requires microphone authorization on macOS.
            return
        }

        let engine = AudioEngine()
        let counter = ChunkCounter()
        engine.onAudioChunk = { chunk in
            counter.record(chunk)
        }
        engine.onError = { err in
            counter.recordError(err)
        }
        defer {
            engine.stop()
        }

        // Phase 1: Initial startAsync -> unmute -> must stream valid 641-byte (0x01 + 640 PCM) packets.
        try await engine.startAsync()
        #expect(engine.isEngineRunning)
        #expect(engine.isCaptureRunning)
        engine.setMuted(false)

        let phase1Count = await waitForChunks(counter, minCount: 5)
        let (phase1Chunks, phase1Errors) = counter.snapshot()
        #expect(phase1Errors.isEmpty, "Phase 1 unexpected audio errors: \(phase1Errors)")
        #expect(phase1Count >= 5, "Phase 1 expected >= 5 audio chunks after startAsync+unmute, got \(phase1Count)")
        if let first = phase1Chunks.first {
            #expect(first.count == 1 + AudioEngine.captureChunkBytes)
            #expect(first.first == AudioEngine.audioPacketPrefix)
        }

        // Phase 2: Soft mute/stopCapture(forceHardwareRelease: false) -> restartAsync -> unmute -> MUST STILL stream!
        engine.setMuted(true)
        engine.stopCapture(forceHardwareRelease: false)
        try await Task.sleep(nanoseconds: 250_000_000)
        counter.reset()

        try await engine.startAsync()
        #expect(engine.isEngineRunning)
        #expect(engine.isCaptureRunning)
        engine.setMuted(false)

        let phase2Count = await waitForChunks(counter, minCount: 5)
        let (_, phase2Errors) = counter.snapshot()
        #expect(phase2Errors.isEmpty, "Phase 2 unexpected audio errors: \(phase2Errors)")
        #expect(phase2Count >= 5, "Phase 2 expected >= 5 audio chunks after soft stopCapture -> startAsync, got \(phase2Count)")

        // Phase 3: Hard stopCapture(forceHardwareRelease: true) -> restartAsync -> unmute -> MUST STILL stream!
        engine.setMuted(true)
        engine.stopCapture(forceHardwareRelease: true)
        try await Task.sleep(nanoseconds: 300_000_000)
        counter.reset()

        try await engine.startAsync()
        #expect(engine.isEngineRunning)
        #expect(engine.isCaptureRunning)
        engine.setMuted(false)

        let phase3Count = await waitForChunks(counter, minCount: 5)
        let (_, phase3Errors) = counter.snapshot()
        #expect(phase3Errors.isEmpty, "Phase 3 unexpected audio errors: \(phase3Errors)")
        #expect(phase3Count >= 5, "Phase 3 expected >= 5 audio chunks after hard stopCapture -> startAsync, got \(phase3Count)")
    }

    @Test("AudioEngine with playbackEnabled delivers chunks across soft stopCapture -> startAsync -> playback -> restart")
    func audioEngineWithPlaybackEnabledDeliversChunksAcrossSoftMuteUnmute() async throws {
        let auth = AVCaptureDevice.authorizationStatus(for: .audio)
        guard auth == .authorized else {
            return
        }

        let engine = AudioEngine()
        let counter = ChunkCounter()
        engine.onAudioChunk = { chunk in
            counter.record(chunk)
        }
        engine.onError = { err in
            counter.recordError(err)
        }
        defer {
            engine.stop()
        }

        engine.setPlaybackEnabled(true)
        try await engine.startAsync()
        #expect(engine.isEngineRunning)
        #expect(engine.isCaptureRunning)
        engine.setMuted(false)

        let initialCount = await waitForChunks(counter, minCount: 5)
        #expect(initialCount >= 5, "Playback-enabled initial start expected >= 5 chunks, got \(initialCount)")

        // Soft mute while playbackEnabled=true, then unmute via startAsync().
        engine.setMuted(true)
        engine.stopCapture(forceHardwareRelease: false)
        try await Task.sleep(nanoseconds: 250_000_000)
        counter.reset()

        try await engine.startAsync()
        #expect(engine.isEngineRunning)
        #expect(engine.isCaptureRunning)
        engine.setMuted(false)

        let afterUnmuteCount = await waitForChunks(counter, minCount: 5)
        let (_, errors) = counter.snapshot()
        #expect(errors.isEmpty, "Playback-enabled unmute errors: \(errors)")
        #expect(afterUnmuteCount >= 5, "Playback-enabled soft mute -> startAsync expected >= 5 chunks, got \(afterUnmuteCount)")
    }

    @Test("AudioEngine mute/stop state machine resets cleanly without hardware dependency")
    func audioEngineInitialAndStopStateMachine() {
        let engine = AudioEngine()
        #expect(!engine.isEngineRunning)
        #expect(!engine.isCaptureRunning)
        #expect(!engine.isPlaybackDegraded)
        #expect(engine.lastObservedTapFrameLength == 0)
        engine.setMuted(true)
        engine.setPlaybackEnabled(false)
        engine.stop()
        #expect(!engine.isEngineRunning)
        #expect(!engine.isCaptureRunning)
    }

    @Test("AudioEngine flushNextTapBuffer completes immediately when capture is not running")
    func flushNextTapBufferCompletesImmediatelyWhenStopped() async {
        let engine = AudioEngine()
        let start = ProcessInfo.processInfo.systemUptime
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            engine.flushNextTapBuffer(maxWaitMs: 120) {
                continuation.resume()
            }
        }
        let elapsedMs = (ProcessInfo.processInfo.systemUptime - start) * 1000.0
        #expect(elapsedMs < 80.0, "Stopped AudioEngine flushNextTapBuffer should not wait for timeout (elapsed=\(elapsedMs)ms)")
    }

    @Test("AudioEngine caches working fallback stage per AudioHardwareSignature and clears on hardware change")
    func fallbackStageCacheKeyedByHardwareSignature() {
        let engine = AudioEngine()
        let airpodsSig = AudioEngine.AudioHardwareSignature(
            inputDeviceID: AudioDeviceID(42),
            outputDeviceID: AudioDeviceID(43),
            inputSampleRate: 16_000,
            outputSampleRate: 48_000
        )
        let builtInSig = AudioEngine.AudioHardwareSignature(
            inputDeviceID: AudioDeviceID(10),
            outputDeviceID: AudioDeviceID(11),
            inputSampleRate: 48_000,
            outputSampleRate: 48_000
        )
        let invalidSig = AudioEngine.AudioHardwareSignature(
            inputDeviceID: AudioDeviceID(0),
            outputDeviceID: AudioDeviceID(11),
            inputSampleRate: 0,
            outputSampleRate: 48_000
        )

        #expect(engine.cachedFallbackStage(for: airpodsSig) == nil)
        engine.recordFallbackStageForTesting(.plainAUHAL, for: airpodsSig)
        #expect(engine.cachedFallbackStage(for: airpodsSig) == .plainAUHAL)
        #expect(engine.cachedFallbackStage(for: builtInSig) == nil)

        engine.recordFallbackStageForTesting(.captureOnlyAUHAL, for: airpodsSig)
        #expect(engine.cachedFallbackStage(for: airpodsSig) == .captureOnlyAUHAL)

        // Unknown/zero HAL input device IDs must never poison the cache.
        engine.recordFallbackStageForTesting(.plainAUHAL, for: invalidSig)
        #expect(engine.cachedFallbackStage(for: invalidSig) == nil)

        engine.clearFallbackStageCache()
        #expect(engine.cachedFallbackStage(for: airpodsSig) == nil)
    }

    @Test("LocalSpeechFastpath hardcodes en-US locale exclusively")
    func localSpeechFastpathHardcodesEnUSLocale() {
        #expect(LocalSpeechFastpath.forcedLocaleIdentifier == "en-US")
    }
}
