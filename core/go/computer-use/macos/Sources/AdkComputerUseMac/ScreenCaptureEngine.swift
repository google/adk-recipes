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
import AVFoundation
import CoreGraphics
import CoreImage
import CoreMedia
import CoreVideo
import Darwin
import Foundation
import ImageIO
import ScreenCaptureKit
import UniformTypeIdentifiers

struct CapturedFrame: Sendable {
    let frameId: UInt64
    let displayId: CGDirectDisplayID
    let width: Int
    let height: Int
    let timestampMs: Int64
    let jpegData: Data
    let displayTimeMs: Int64?
    let changedRect: [Double]?
    let captureRegion: [Double]?
    let diffHash: UInt64?

    init(
        frameId: UInt64,
        displayId: CGDirectDisplayID,
        width: Int,
        height: Int,
        timestampMs: Int64,
        jpegData: Data,
        displayTimeMs: Int64? = nil,
        changedRect: [Double]? = nil,
        captureRegion: [Double]? = nil,
        diffHash: UInt64? = nil
    ) {
        self.frameId = frameId
        self.displayId = displayId
        self.width = width
        self.height = height
        self.timestampMs = timestampMs
        self.jpegData = jpegData
        self.displayTimeMs = displayTimeMs
        self.changedRect = changedRect
        self.captureRegion = captureRegion
        self.diffHash = diffHash
    }
}

enum ScreenCaptureError: Error, LocalizedError, Equatable {
    case noDisplayAvailable
    case privateTargetNotRunning(String)
    case stoppedByUser
    case imageConversionFailed
    case jpegEncodingFailed
    case clipWriteFailed(String)

    var errorDescription: String? {
        switch self {
        case .noDisplayAvailable:
            return "No active display is available for screen capture."
        case .privateTargetNotRunning(let bundleID):
            return "Private capture target '\(bundleID)' is not currently running."
        case .stoppedByUser:
            return "Screen sharing was stopped by the user."
        case .imageConversionFailed:
            return "Failed to convert captured buffer to CGImage."
        case .jpegEncodingFailed:
            return "Failed to compress captured frame to JPEG."
        case .clipWriteFailed(let reason):
            return "Failed to write captured clip: \(reason)"
        }
    }
}

final class ScreenCaptureEngine: NSObject, SCStreamOutput, SCStreamDelegate, @unchecked Sendable {
    static let maxCaptureWidth = 1280
    static let maxJpegBytes = 80 * 1024
    static let loopbackMaxJpegBytes = 300 * 1024
    static let loopbackHardMaxJpegBytes = 460 * 1024
    static let streamQueueDepth = 5
    static let minFrameIntervalSeconds: TimeInterval = 1.0
    static let nonChurningMinFrameIntervalSeconds: TimeInterval = 0.25
    static let defaultIdleCaptureFps: Int = 5
    static let idleCaptureFps: Int = {
        guard let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_IDLE_FPS"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
              let parsed = Int(raw)
        else {
            return defaultIdleCaptureFps
        }
        return min(max(parsed, 1), 30)
    }()
    static let defaultBurstFps: Int = 30
    static let burstFps: Int = {
        guard let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_BURST_FPS"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
              let parsed = Int(raw)
        else {
            return defaultBurstFps
        }
        return min(max(parsed, 1), 30)
    }()
    // Slightly under 1/30 s (~0.0333 s) at 30 fps so 30 fps SCStream deliveries do not
    // oscillate across the interval boundary and drop every second frame.
    static let burstMinFrameIntervalSeconds: TimeInterval = (burstFps >= 30)
        ? 0.032
        : (1.0 / Double(burstFps))
    static let defaultBurstDurationSeconds: TimeInterval = 3.0
    static let actingBurstMaxDurationSeconds: TimeInterval = 90.0
    static let actionQualityLockDurationSeconds: TimeInterval = 0.60
    static let maxActionQualityLockDurationSeconds: TimeInterval = 5.0
    private static let normalImmediateHoldbackSeconds: TimeInterval = 0.033
    private static let burstImmediateHoldbackSeconds: TimeInterval = 0.010
    private static let normalImmediateFallbackSeconds: TimeInterval = 0.075
    private static let burstImmediateFallbackSeconds: TimeInterval = 0.030
    static let keepaliveIntervalSeconds: TimeInterval = 2.0
    static let diffHammingThreshold = 2
    static let burstDiffHammingThreshold = 1
    static let quadrantShiftHammingThreshold = 6
    static let quadrantStableHammingThreshold = 1
    static let quadrantSettleDurationSeconds: TimeInterval = 0.60
    static let quadrantSampleMinIntervalSeconds: TimeInterval = 0.15
    static let quadrantChurnWindowSeconds: TimeInterval = 3.0
    static let quadrantChurnChangeThreshold = 4
    static let lumaGridWidth = 256
    static let lumaGridHeight = 160
    static let lumaCellDiffThreshold = 12
    static let privateRegionPollIntervalSeconds: TimeInterval = 1.0

    struct PrivateAppRegion: Equatable, Sendable {
        let pid: pid_t
        let unionRect: CGRect
        let windowRects: [CGRect]
        let displayBounds: CGRect
        let regionSinceTicks: UInt64
    }

    private static let machTimebaseInfo: mach_timebase_info_data_t = {
        var info = mach_timebase_info_data_t()
        mach_timebase_info(&info)
        return info
    }()

    /// Converts Mach host ticks (`SCStreamFrameInfo.displayTime` / `mach_absolute_time()`)
    /// into monotonic milliseconds without UInt64 multiplication overflow.
    static func machTicksToMonotonicMs(_ ticks: UInt64) -> Int64 {
        let numer = UInt64(max(1, machTimebaseInfo.numer))
        let denom = UInt64(max(1, machTimebaseInfo.denom))
        let ns = (ticks / denom) &* numer &+ ((ticks % denom) &* numer) / denom
        return Int64(ns / 1_000_000)
    }

    private struct QuadrantState {
        var lastHash: UInt64?
        var lastEmittedHash: UInt64?
        var churnWindowStart: TimeInterval = 0
        var churnChangeCount: Int = 0
        var isChurning: Bool = false
        var dirtySince: TimeInterval?
        var stableSince: TimeInterval?
    }

    var onFrameCaptured: (@Sendable (CapturedFrame) -> Void)?
    var onStreamStopped: (@Sendable (Error) -> Void)?
    var onStreamStalled: (@Sendable () -> Void)?

    private let stateQueue = DispatchQueue(label: "com.google.adk.computer-use.mac.capture.state")
    private let sampleQueue = DispatchQueue(label: "com.google.adk.computer-use.mac.capture.sample", qos: .userInitiated)
    private let suppressionLock = NSLock()
    private var _emissionSuppressed: Bool = false
    private var _launchExclusionInFlightCount: Int = 0
    private var _privateTargetMissingSuppressed: Bool = false

    // Strict leaf lock (lock order: sampleQueue -> stateQueue -> suppressionLock -> retainedLock).
    private let retainedLock = NSLock()
    private var _latestRetainedSample: RetainedSample?

    // Strict leaf lock for server loopback & action JPEG quality lock state.
    private let configLock = NSLock()
    private var _isLoopbackServer: Bool = true
    private var _actionQualityLockDepth: Int = 0
    private var _actionQualityLockSafetyUntil: TimeInterval = 0
    private var _timedQualityLockUntil: TimeInterval = 0

    private struct RetainedSample: @unchecked Sendable {
        let pixelBuffer: CVPixelBuffer?
        let cgImage: CGImage?
        let displayID: CGDirectDisplayID
        let privateRegion: PrivateAppRegion?
        let capturedAt: TimeInterval
        let sequence: UInt64
        let displayTimeMs: Int64?
    }

    private let phashLock = NSLock()
    private var _latestFrameSequence: UInt64 = 0
    private var nextWaiterID: UInt64 = 1
    private var postPhashWaiters: [PostPhashWaiter] = []

    private struct PostPhashWaiter {
        let id: UInt64
        let afterSequence: UInt64
        let normalizedX: Double
        let normalizedY: Double
        let sizePx: Int
        let continuation: CheckedContinuation<String?, Never>
    }

    private struct CachedCaptureTarget: @unchecked Sendable {
        let displayID: CGDirectDisplayID
        let filter: SCContentFilter
        /// Unscaled display geometry in CoreGraphics display points (e.g. 1728x1117),
        /// NEVER scaled stream output pixels (e.g. 1280x826).
        let displayPointWidth: Int
        let displayPointHeight: Int
    }

    private var screenParamsObserver: NSObjectProtocol?
    private var appLaunchObserver: NSObjectProtocol?

    private static let jpegQualities: [CGFloat] = [0.76, 0.62, 0.48, 0.36, 0.25]

    private struct StreamBox: @unchecked Sendable {
        let stream: SCStream
    }

    private struct FilterBox: @unchecked Sendable {
        let filter: SCContentFilter
    }

    private static let maxStreamFpsRetries = 3
    private static let streamFpsRetryDelaySeconds: TimeInterval = 1.0

    private var stream: SCStream?
    private var cachedCaptureTarget: CachedCaptureTarget?
    private var lifecycleGeneration: UInt64 = 0
    private var privateFilterGeneration: UInt64 = 0
    private var activeDisplayID: CGDirectDisplayID = CGMainDisplayID()
    private var activeDisplayWidth: Int = 0
    private var activeDisplayHeight: Int = 0
    private var appliedStreamFps: Int = 0
    private var streamFpsUpdateGeneration: UInt64 = 0
    private var streamFpsUpdateTask: Task<Void, Never>?
    private var streamFpsRetryCount: Int = 0
    private var streamFpsRetryWorkItem: DispatchWorkItem?
    private var burstExpiryWorkItem: DispatchWorkItem?
    private var burstExpiryDeadline: TimeInterval = 0
    private var privateTargetBundleID: String? = {
        let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_PRIVATE_APP"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return (raw?.isEmpty == false) ? raw : nil
    }()
    private var privateTargetBlockedByDenylist: Bool = false
    private var activePrivateRegion: PrivateAppRegion?
    private var privateRegionTimer: DispatchSourceTimer?
    private var nextFrameID: UInt64 = 1
    private var lastEmittedDHash: UInt64?
    private var lastEmittedTime: TimeInterval = 0
    private var lastEmittedSequence: UInt64 = 0
    private var lastCompleteSampleAt: TimeInterval = 0
    private var lastStallNotifyAt: TimeInterval = 0
    private var burstUntil: TimeInterval = 0
    private var actingBurstActive: Bool = false
    private var actingBurstExpiresAt: TimeInterval = 0
    private var forceNextFrame: Bool = true
    private var forceRequestedAt: TimeInterval = 0
    private var isRunning: Bool = false
    private var stoppedByUser: Bool = false
    private var didPrewarmOCR: Bool = false
    private var immediateFallbackWorkItem: DispatchWorkItem?
    private var immediateRequestGeneration: UInt64 = 0
    // Accessed exclusively on sampleQueue.
    private var jpegQualityIndex: Int = 0
    private var lastEncodedQualityIndex: Int?
    private var lockedQualityIndex: Int?
    private var trailingEmitWorkItem: DispatchWorkItem?
    private var trailingEmitDeadline: TimeInterval = 0
    private var trailingEmitMinInterval: TimeInterval = minFrameIntervalSeconds
    private var trailingEmitGeneration: UInt64 = 0
    private var quadrantStates: [QuadrantState] = Array(repeating: QuadrantState(), count: 4)
    private var lastQuadrantSampleTime: TimeInterval = 0
    private var quadrantSettleWorkItem: DispatchWorkItem?
    private var quadrantSettleGeneration: UInt64 = 0
    private var lastEmittedLumaGrid: [UInt8] = []
    private var scratchLumaGrid: [UInt8] = Array(repeating: 0, count: lumaGridWidth * lumaGridHeight)
    private lazy var ciContext = CIContext(options: [.cacheIntermediates: false])

    override init() {
        super.init()
        screenParamsObserver = NotificationCenter.default.addObserver(
            forName: NSApplication.didChangeScreenParametersNotification,
            object: nil,
            queue: nil
        ) { [weak self] _ in
            self?.invalidateCachedCaptureTarget()
        }
        appLaunchObserver = NSWorkspace.shared.notificationCenter.addObserver(
            forName: NSWorkspace.didLaunchApplicationNotification,
            object: nil,
            queue: nil
        ) { [weak self] notification in
            guard let app = notification.userInfo?[NSWorkspace.applicationUserInfoKey] as? NSRunningApplication,
                  let bundleId = app.bundleIdentifier,
                  InputInjector.denylistedBundleIds.contains(bundleId)
            else {
                return
            }
            self?.handleDenylistedAppLaunched()
        }
    }

    deinit {
        if let obs = screenParamsObserver {
            NotificationCenter.default.removeObserver(obs)
        }
        if let obs = appLaunchObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(obs)
        }
        cancelAllPostPhashWaiters()
    }

    var currentDisplayID: CGDirectDisplayID {
        stateQueue.sync { self.activeDisplayID }
    }

    /// Monotonically incremented on every complete `.screen` frame received by `SCStream`.
    /// Capture before executing a mutating action and pass to `waitAndComputePostPhash(...)`.
    var latestFrameSequence: UInt64 {
        phashLock.lock()
        let seq = _latestFrameSequence
        phashLock.unlock()
        return seq
    }

    /// Current single-app private capture region in global CoreGraphics points, or `nil`
    /// when capturing the full display.
    var activeCaptureRegion: CGRect? {
        stateQueue.sync { self.activePrivateRegion?.unionRect }
    }

    /// Whether the connected server is on loopback (`127.0.0.1` / `localhost` / `::1`).
    /// Loopback servers raise the JPEG budget from 80 KB to 300 KB (still well below `/frames` 512 KB).
    var isLoopbackServer: Bool {
        get {
            configLock.lock()
            let value = _isLoopbackServer
            configLock.unlock()
            return value
        }
        set {
            configLock.lock()
            _isLoopbackServer = newValue
            configLock.unlock()
        }
    }

    static func isLoopbackServerURL(_ url: URL) -> Bool {
        guard let host = url.host?.lowercased() else { return false }
        return host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]"
    }

    static func maxJpegBytes(forLoopback isLoopback: Bool) -> Int {
        isLoopback ? loopbackMaxJpegBytes : maxJpegBytes
    }

    func configureServerURL(_ url: URL) {
        isLoopbackServer = Self.isLoopbackServerURL(url)
    }

    var effectiveMaxJpegBytes: Int {
        Self.maxJpegBytes(forLoopback: isLoopbackServer)
    }

    /// Holds the current JPEG quality rung fixed across an action's pre/post frame pair
    /// so identical pixels do not shift compression quality and trigger false visual diffs.
    func beginActionQualityLock(duration: TimeInterval = maxActionQualityLockDurationSeconds) {
        let clamped = min(max(duration, 0.1), Self.maxActionQualityLockDurationSeconds)
        let now = ProcessInfo.processInfo.systemUptime
        configLock.lock()
        _actionQualityLockDepth += 1
        _actionQualityLockSafetyUntil = max(_actionQualityLockSafetyUntil, now + clamped)
        configLock.unlock()
    }

    /// Releases an explicit quality lock acquired via `beginActionQualityLock(duration:)`.
    func endActionQualityLock() {
        configLock.lock()
        _actionQualityLockDepth = max(0, _actionQualityLockDepth - 1)
        if _actionQualityLockDepth == 0 {
            _actionQualityLockSafetyUntil = 0
        }
        configLock.unlock()
    }

    private func lockQualityTemporarily(duration: TimeInterval = actionQualityLockDurationSeconds) {
        let clamped = min(max(duration, 0.05), Self.maxActionQualityLockDurationSeconds)
        let now = ProcessInfo.processInfo.systemUptime
        configLock.lock()
        _timedQualityLockUntil = max(_timedQualityLockUntil, now + clamped)
        configLock.unlock()
    }

    var isActionQualityLocked: Bool {
        let now = ProcessInfo.processInfo.systemUptime
        configLock.lock()
        let locked = (_actionQualityLockDepth > 0 && now < _actionQualityLockSafetyUntil)
            || now < _timedQualityLockUntil
        configLock.unlock()
        return locked
    }

    var isEmissionSuppressed: Bool {
        suppressionLock.lock()
        let suppressed = _emissionSuppressed || _launchExclusionInFlightCount > 0 || _privateTargetMissingSuppressed
        suppressionLock.unlock()
        return suppressed
    }

    private func setPrivateTargetMissingSuppressed(_ suppressed: Bool) {
        suppressionLock.lock()
        _privateTargetMissingSuppressed = suppressed
        if suppressed {
            retainedLock.lock()
            _latestRetainedSample = nil
            retainedLock.unlock()
        }
        suppressionLock.unlock()
    }

    private func storeRetainedSample(_ sample: RetainedSample) {
        suppressionLock.lock()
        let suppressed = _emissionSuppressed || _launchExclusionInFlightCount > 0 || _privateTargetMissingSuppressed
        if !suppressed {
            retainedLock.lock()
            _latestRetainedSample = sample
            retainedLock.unlock()
        }
        suppressionLock.unlock()
    }

    private func attachMaterializedImageIfMatching(sequence: UInt64, image: CGImage) {
        suppressionLock.lock()
        let suppressed = _emissionSuppressed || _launchExclusionInFlightCount > 0 || _privateTargetMissingSuppressed
        if !suppressed {
            retainedLock.lock()
            if let existing = _latestRetainedSample, existing.sequence == sequence, existing.cgImage == nil {
                _latestRetainedSample = RetainedSample(
                    pixelBuffer: existing.pixelBuffer,
                    cgImage: image,
                    displayID: existing.displayID,
                    privateRegion: existing.privateRegion,
                    capturedAt: existing.capturedAt,
                    sequence: existing.sequence,
                    displayTimeMs: existing.displayTimeMs
                )
            }
            retainedLock.unlock()
        }
        suppressionLock.unlock()
    }

    private func storeFallbackScreenshotIfNoNewerSample(
        image: CGImage,
        displayID: CGDirectDisplayID,
        privateRegion: PrivateAppRegion?,
        capturedAt: TimeInterval,
        displayTimeMs: Int64,
        baselineSequence: UInt64
    ) {
        suppressionLock.lock()
        let suppressed = _emissionSuppressed || _launchExclusionInFlightCount > 0 || _privateTargetMissingSuppressed
        if !suppressed {
            retainedLock.lock()
            let existingSeq = _latestRetainedSample?.sequence ?? 0
            if existingSeq <= baselineSequence {
                _latestRetainedSample = RetainedSample(
                    pixelBuffer: nil,
                    cgImage: image,
                    displayID: displayID,
                    privateRegion: privateRegion,
                    capturedAt: capturedAt,
                    sequence: existingSeq,
                    displayTimeMs: displayTimeMs
                )
            }
            retainedLock.unlock()
        }
        suppressionLock.unlock()
    }

    private func latestRetainedSampleSnapshot() -> RetainedSample? {
        suppressionLock.lock()
        let suppressed = _emissionSuppressed || _launchExclusionInFlightCount > 0 || _privateTargetMissingSuppressed
        let sample: RetainedSample?
        if suppressed {
            sample = nil
        } else {
            retainedLock.lock()
            sample = _latestRetainedSample
            retainedLock.unlock()
        }
        suppressionLock.unlock()
        return sample
    }

    private func clearRetainedSample() {
        retainedLock.lock()
        _latestRetainedSample = nil
        retainedLock.unlock()
    }

    private func clearLatestCGImageLocked() {
        clearRetainedSample()
    }

    private func cancelTrailingEmitLocked() {
        trailingEmitGeneration &+= 1
        trailingEmitWorkItem?.cancel()
        trailingEmitWorkItem = nil
        trailingEmitDeadline = 0
        trailingEmitMinInterval = Self.minFrameIntervalSeconds
    }

    static func effectiveIdleMinInterval(inBurst: Bool, nonChurningChanged: Bool) -> TimeInterval {
        if inBurst {
            return burstMinFrameIntervalSeconds
        }
        return nonChurningChanged ? nonChurningMinFrameIntervalSeconds : minFrameIntervalSeconds
    }

    private func isActingBurstActiveLocked(now: TimeInterval) -> Bool {
        guard actingBurstActive else { return false }
        if now >= actingBurstExpiresAt {
            actingBurstActive = false
            actingBurstExpiresAt = 0
            return false
        }
        return true
    }

    private func isInBurstLocked(now: TimeInterval) -> Bool {
        return isActingBurstActiveLocked(now: now) || now < burstUntil
    }

    private func desiredStreamFpsLocked(now: TimeInterval) -> Int {
        return isInBurstLocked(now: now) ? Self.burstFps : Self.idleCaptureFps
    }

    /// Exposes the currently desired capture FPS (`idleCaptureFps` vs `burstFps`)
    /// for tests verifying dynamic burst/idle state transitions.
    var desiredCaptureFps: Int {
        let now = ProcessInfo.processInfo.systemUptime
        return stateQueue.sync { self.desiredStreamFpsLocked(now: now) }
    }

    private func scheduleStreamFrameRateRetryLocked(gen: UInt64, fpsGen: UInt64) {
        guard isRunning,
              lifecycleGeneration == gen,
              streamFpsUpdateGeneration == fpsGen,
              streamFpsRetryCount < Self.maxStreamFpsRetries
        else {
            return
        }
        streamFpsRetryCount += 1
        streamFpsRetryWorkItem?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.streamFpsRetryWorkItem = nil
            guard self.isRunning, self.lifecycleGeneration == gen else { return }
            self.syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
        }
        streamFpsRetryWorkItem = work
        stateQueue.asyncAfter(deadline: .now() + Self.streamFpsRetryDelaySeconds, execute: work)
    }

    /// Synchronizes `SCStreamConfiguration.minimumFrameInterval` with the current
    /// burst/idle state and schedules a drop-back timer when burst expires.
    /// Must only be called on `stateQueue`.
    private func syncStreamFrameRateLocked(now: TimeInterval) {
        let inBurst = isInBurstLocked(now: now)
        if inBurst {
            let expiry = max(burstUntil, actingBurstActive ? actingBurstExpiresAt : 0)
            let targetDeadline = expiry + 0.02
            if burstExpiryWorkItem == nil || abs(targetDeadline - burstExpiryDeadline) > 0.05 {
                burstExpiryWorkItem?.cancel()
                burstExpiryDeadline = targetDeadline
                let delay = max(0.05, targetDeadline - now)
                let work = DispatchWorkItem { [weak self] in
                    guard let self else { return }
                    self.burstExpiryWorkItem = nil
                    self.burstExpiryDeadline = 0
                    self.streamFpsRetryCount = 0
                    self.syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
                }
                burstExpiryWorkItem = work
                stateQueue.asyncAfter(deadline: .now() + delay, execute: work)
            }
        } else {
            burstExpiryWorkItem?.cancel()
            burstExpiryWorkItem = nil
            burstExpiryDeadline = 0
        }

        let desiredFps = inBurst ? Self.burstFps : Self.idleCaptureFps
        guard isRunning,
              let stream,
              activeDisplayWidth > 0,
              activeDisplayHeight > 0,
              desiredFps != appliedStreamFps
        else {
            return
        }

        streamFpsRetryWorkItem?.cancel()
        streamFpsRetryWorkItem = nil
        appliedStreamFps = desiredFps
        streamFpsUpdateGeneration &+= 1
        let gen = lifecycleGeneration
        let fpsGen = streamFpsUpdateGeneration
        let box = StreamBox(stream: stream)
        let prevTask = streamFpsUpdateTask

        streamFpsUpdateTask = Task { [weak self] in
            _ = await prevTask?.value
            guard let self else { return }
            let params: (dw: Int, dh: Int, region: PrivateAppRegion?)? = self.stateQueue.sync {
                guard self.isRunning,
                      self.lifecycleGeneration == gen,
                      self.streamFpsUpdateGeneration == fpsGen,
                      self.activeDisplayWidth > 0,
                      self.activeDisplayHeight > 0
                else {
                    return nil
                }
                return (self.activeDisplayWidth, self.activeDisplayHeight, self.activePrivateRegion)
            }
            guard let params else { return }
            let cfg = Self.makeStreamConfiguration(
                displayWidth: params.dw,
                displayHeight: params.dh,
                privateRegion: params.region,
                fps: desiredFps
            )
            do {
                try await box.stream.updateConfiguration(cfg)
                self.stateQueue.async { [weak self] in
                    guard let self,
                          self.lifecycleGeneration == gen,
                          self.streamFpsUpdateGeneration == fpsGen
                    else {
                        return
                    }
                    self.streamFpsRetryCount = 0
                }
            } catch {
                self.stateQueue.async { [weak self] in
                    guard let self,
                          self.lifecycleGeneration == gen,
                          self.streamFpsUpdateGeneration == fpsGen
                    else {
                        return
                    }
                    self.appliedStreamFps = 0
                    self.scheduleStreamFrameRateRetryLocked(gen: gen, fpsGen: fpsGen)
                }
            }
        }
    }

    private func clearBurstStateLocked() {
        burstUntil = 0
        actingBurstActive = false
        actingBurstExpiresAt = 0
        streamFpsRetryCount = 0
        streamFpsRetryWorkItem?.cancel()
        streamFpsRetryWorkItem = nil
        burstExpiryWorkItem?.cancel()
        burstExpiryWorkItem = nil
        burstExpiryDeadline = 0
        syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
    }

    /// Synchronously suppresses or resumes frame encoding/emission (checked at the
    /// start of `stream(_:didOutputSampleBuffer:)` so password-vault frames never leak
    /// while `SCContentFilter` updates asynchronously).
    func setEmissionSuppressed(_ suppressed: Bool) {
        suppressionLock.lock()
        _emissionSuppressed = suppressed
        if suppressed {
            retainedLock.lock()
            _latestRetainedSample = nil
            retainedLock.unlock()
        }
        suppressionLock.unlock()
    }

    /// Invalidates cached `SCContentFilter` + display-point geometry (called automatically
    /// on `NSApplication.didChangeScreenParametersNotification`).
    func invalidateCachedCaptureTarget() {
        stateQueue.async { [weak self] in
            guard let self else { return }
            self.cachedCaptureTarget = nil
            self.clearLatestCGImageLocked()
        }
    }

    /// Closes the capture window when a denylisted password-vault app launches:
    /// synchronously suppresses frame emission until `refreshContentFilter()` completes.
    private func handleDenylistedAppLaunched() {
        let shouldRefresh: Bool = stateQueue.sync {
            self.clearBurstStateLocked()
            self.clearLatestCGImageLocked()
            return self.isRunning && self.privateTargetBundleID == nil
        }
        guard shouldRefresh else { return }

        suppressionLock.lock()
        _launchExclusionInFlightCount += 1
        retainedLock.lock()
        _latestRetainedSample = nil
        retainedLock.unlock()
        suppressionLock.unlock()

        refreshContentFilter { [weak self] _ in
            guard let self else { return }
            self.suppressionLock.lock()
            self._launchExclusionInFlightCount = max(0, self._launchExclusionInFlightCount - 1)
            self.suppressionLock.unlock()
        }
    }

    /// Raises capture emission cadence to `burstFps` (default 24 fps, configurable
    /// via `ADK_COMPUTER_USE_BURST_FPS`, clamped 1..30) for `duration` seconds.
    /// Static frames (`Hamming == 0`) are still suppressed so burst mode sends 0
    /// duplicate JPEGs when pixels stop changing.
    func triggerBurst(duration: TimeInterval = defaultBurstDurationSeconds) {
        let clamped = min(max(duration, 0.25), 10.0)
        let now = ProcessInfo.processInfo.systemUptime
        let targetUntil = now + clamped
        stateQueue.async { [weak self] in
            guard let self else { return }
            self.streamFpsRetryCount = 0
            if targetUntil > self.burstUntil {
                self.burstUntil = targetUntil
            }
            self.syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
        }
    }

    /// Keeps capture emission cadence at `burstFps` (24–30 fps change-only, Hamming >= 1)
    /// continuously while the agent is acting, with a 90s safety auto-expiry watchdog in case
    /// an idle state update is missed. Separate from timed `triggerBurst(duration:)`.
    func setActingBurst(_ active: Bool) {
        let now = ProcessInfo.processInfo.systemUptime
        stateQueue.async { [weak self] in
            guard let self else { return }
            self.streamFpsRetryCount = 0
            if active {
                self.actingBurstActive = true
                self.actingBurstExpiresAt = now + Self.actingBurstMaxDurationSeconds
            } else {
                self.actingBurstActive = false
                self.actingBurstExpiresAt = 0
            }
            self.syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
        }
    }

    var currentPrivateTargetBundleID: String? {
        stateQueue.sync { self.privateTargetBundleID }
    }

    /// Rebuilds the active `SCContentFilter` applying Single-App Private Capture
    /// (when configured) or full-display capture excluding our own app and all
    /// password vault applications.
    /// Calls `onComplete(true)` ONLY when `SCShareableContent` + `updateContentFilter`
    /// succeeded AND no currently-frontmost denylisted bundle was missed in `excludedApps`.
    func refreshContentFilter(onComplete: (@Sendable (Bool) -> Void)? = nil) {
        Task { [weak self] in
            var excludedOK = false
            defer { onComplete?(excludedOK) }
            guard let self else { return }
            let active: (
                box: StreamBox,
                displayID: CGDirectDisplayID,
                gen: UInt64,
                privateGen: UInt64,
                privateBid: String?
            )? = self.stateQueue.sync {
                guard self.isRunning, let stream = self.stream else { return nil }
                return (
                    StreamBox(stream: stream),
                    self.activeDisplayID,
                    self.lifecycleGeneration,
                    self.privateFilterGeneration,
                    self.privateTargetBundleID
                )
            }
            guard let active else { return }
            guard let content = try? await SCShareableContent.excludingDesktopWindows(
                false,
                onScreenWindowsOnly: false
            ),
                  let scDisplay = content.displays.first(where: { $0.displayID == active.displayID })
                    ?? content.displays.first
            else {
                return
            }
            let built = Self.makeContentFilterWithAudit(
                display: scDisplay,
                applications: content.applications,
                privateBundleID: active.privateBid
            )
            // Guard against stale in-flight private refreshes after setPrivateTargetApp(_:) changed mode.
            let stillCurrentBeforeApply: Bool = self.stateQueue.sync {
                guard self.isRunning,
                      self.lifecycleGeneration == active.gen,
                      self.privateFilterGeneration == active.privateGen
                else {
                    return false
                }
                self.setPrivateTargetMissingSuppressed(built.privateTargetMissing)
                self.privateTargetBlockedByDenylist = built.privateTargetDenylisted
                return true
            }
            guard stillCurrentBeforeApply else { return }
            let displayBounds = CGDisplayBounds(scDisplay.displayID)
            let privateRegion: PrivateAppRegion? = built.targetPid.flatMap { pid in
                Self.computeAppWindowGeometry(
                    pid: pid,
                    displayBounds: displayBounds,
                    regionSinceTicks: mach_absolute_time()
                )
            }
            let displayW = scDisplay.width
            let displayH = scDisplay.height
            let filterBox = FilterBox(filter: built.filter)
            let applyTask: Task<(ok: Bool, configFps: Int, myFpsGen: UInt64), Never>? = self.stateQueue.sync {
                guard self.isRunning,
                      self.lifecycleGeneration == active.gen,
                      self.privateFilterGeneration == active.privateGen
                else {
                    return nil
                }
                self.streamFpsRetryWorkItem?.cancel()
                self.streamFpsRetryWorkItem = nil
                self.streamFpsUpdateGeneration &+= 1
                let myFpsGen = self.streamFpsUpdateGeneration
                let configFps = self.desiredStreamFpsLocked(now: ProcessInfo.processInfo.systemUptime)
                let prevTask = self.streamFpsUpdateTask
                let task = Task<(ok: Bool, configFps: Int, myFpsGen: UInt64), Never> { [weak self] in
                    _ = await prevTask?.value
                    guard let self else { return (false, configFps, myFpsGen) }
                    let stillCurrent: Bool = self.stateQueue.sync {
                        self.isRunning
                            && self.lifecycleGeneration == active.gen
                            && self.privateFilterGeneration == active.privateGen
                    }
                    guard stillCurrent else { return (false, configFps, myFpsGen) }
                    let updatedConfig = Self.makeStreamConfiguration(
                        displayWidth: displayW,
                        displayHeight: displayH,
                        privateRegion: privateRegion,
                        fps: configFps
                    )
                    do {
                        try await active.box.stream.updateContentFilter(filterBox.filter)
                        try await active.box.stream.updateConfiguration(updatedConfig)
                        return (true, configFps, myFpsGen)
                    } catch {
                        return (false, configFps, myFpsGen)
                    }
                }
                self.streamFpsUpdateTask = Task { _ = await task.value }
                return task
            }
            guard let applyTask else { return }
            let applied = await applyTask.value
            guard applied.ok else {
                self.stateQueue.async { [weak self] in
                    guard let self,
                          self.isRunning,
                          self.lifecycleGeneration == active.gen,
                          self.streamFpsUpdateGeneration == applied.myFpsGen
                    else {
                        return
                    }
                    self.appliedStreamFps = 0
                    self.scheduleStreamFrameRateRetryLocked(gen: active.gen, fpsGen: applied.myFpsGen)
                }
                return
            }
            let privateTargetMissing = built.privateTargetMissing
            let privateTargetDenylisted = built.privateTargetDenylisted
            let updated = CachedCaptureTarget(
                displayID: scDisplay.displayID,
                filter: built.filter,
                displayPointWidth: displayW,
                displayPointHeight: displayH
            )
            self.stateQueue.async { [weak self] in
                guard let self,
                      self.isRunning,
                      self.lifecycleGeneration == active.gen,
                      self.privateFilterGeneration == active.privateGen
                else {
                    return
                }
                self.cachedCaptureTarget = privateTargetMissing ? nil : updated
                self.activeDisplayWidth = displayW
                self.activeDisplayHeight = displayH
                self.appliedStreamFps = (self.streamFpsUpdateGeneration == applied.myFpsGen) ? applied.configFps : 0
                self.streamFpsRetryCount = 0
                self.activePrivateRegion = privateRegion
                self.privateTargetBlockedByDenylist = privateTargetDenylisted
                self.clearLatestCGImageLocked()
                if active.privateBid != nil && !privateTargetDenylisted {
                    self.startPrivateRegionTimerLocked()
                } else {
                    self.stopPrivateRegionTimerLocked()
                }
                self.syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
            }
            self.sampleQueue.async { [weak self] in
                self?.lastEmittedLumaGrid.removeAll(keepingCapacity: true)
            }

            let runningDenylistedBundleIDs = await Self.runningDenylistedBundleIDsToExclude()
            excludedOK = Self.allRunningDenylistedAppsExcluded(
                runningDenylistedBundleIDs: runningDenylistedBundleIDs,
                excludedBundleIDs: built.excludedBundleIDs,
                isSingleAppPrivate: built.isSingleAppPrivate,
                privateTargetMissing: built.privateTargetMissing
            )
        }
    }

    /// Returns `true` when every running denylisted app that has a window (on any Space)
    /// or is currently frontmost is covered by `excludedBundleIDs` (or capture is restricted
    /// to a single non-denylisted private app / suppressed).
    static func allRunningDenylistedAppsExcluded(
        runningDenylistedBundleIDs: Set<String>,
        excludedBundleIDs: Set<String>,
        isSingleAppPrivate: Bool,
        privateTargetMissing: Bool
    ) -> Bool {
        if runningDenylistedBundleIDs.isEmpty {
            return true
        }
        if isSingleAppPrivate || privateTargetMissing {
            return true
        }
        return runningDenylistedBundleIDs.isSubset(of: excludedBundleIDs)
    }

    /// Collects bundle IDs of all running denylisted apps that are either frontmost OR own
    /// at least one window across ANY Space (including off-Space windows), so password
    /// vaults unlocked on Space 2 are audited and excluded before frames emit.
    static func runningDenylistedBundleIDsToExclude() async -> Set<String> {
        let pidsWithAnyWindow: Set<pid_t> = {
            guard let infoList = CGWindowListCopyWindowInfo(
                [.excludeDesktopElements],
                kCGNullWindowID
            ) as? [[String: Any]] else {
                return []
            }
            var pids = Set<pid_t>()
            for info in infoList {
                guard let layer = (info[kCGWindowLayer as String] as? NSNumber)?.intValue,
                      layer >= 0,
                      let ownerPid = (info[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value,
                      ownerPid > 0
                else {
                    continue
                }
                pids.insert(ownerPid)
            }
            return pids
        }()

        return await MainActor.run {
            var result = Set<String>()
            if let frontBid = NSWorkspace.shared.frontmostApplication?.bundleIdentifier,
               InputInjector.denylistedBundleIds.contains(frontBid)
            {
                result.insert(frontBid)
            }
            for app in NSWorkspace.shared.runningApplications {
                guard !app.isTerminated,
                      let bid = app.bundleIdentifier,
                      InputInjector.denylistedBundleIds.contains(bid)
                else {
                    continue
                }
                if pidsWithAnyWindow.contains(app.processIdentifier) {
                    result.insert(bid)
                }
            }
            return result
        }
    }

    private static func makeContentFilterWithAudit(
        display: SCDisplay,
        applications: [SCRunningApplication],
        privateBundleID: String?
    ) -> (
        filter: SCContentFilter,
        excludedBundleIDs: Set<String>,
        isSingleAppPrivate: Bool,
        targetPid: pid_t?,
        privateTargetMissing: Bool,
        privateTargetDenylisted: Bool
    ) {
        if let bid = privateBundleID, !bid.isEmpty {
            let isDenylisted = InputInjector.denylistedBundleIds.contains(bid)
            if !isDenylisted,
               let targetApp = applications.first(where: { $0.bundleIdentifier == bid })
            {
                return (
                    SCContentFilter(
                        display: display,
                        including: [targetApp],
                        exceptingWindows: []
                    ),
                    [],
                    true,
                    targetApp.processID,
                    false,
                    false
                )
            }
            // Fail closed: when single-app private capture is configured and the target app
            // is not running (or is denylisted), capture NO windows instead of falling back
            // to the full desktop.
            return (
                SCContentFilter(
                    display: display,
                    including: [],
                    exceptingWindows: []
                ),
                [],
                true,
                nil,
                true,
                isDenylisted
            )
        }
        let excludedApps = excludedCaptureApplications(from: applications)
        let excludedBundleIDs = Set(excludedApps.compactMap { app -> String? in
            if !app.bundleIdentifier.isEmpty {
                return app.bundleIdentifier
            }
            return NSRunningApplication(processIdentifier: app.processID)?.bundleIdentifier
        })
        return (
            SCContentFilter(
                display: display,
                excludingApplications: excludedApps,
                exceptingWindows: []
            ),
            excludedBundleIDs,
            false,
            nil,
            false,
            false
        )
    }

    static func makeStreamConfiguration(
        displayWidth: Int,
        displayHeight: Int,
        privateRegion: PrivateAppRegion?,
        fps: Int = idleCaptureFps
    ) -> SCStreamConfiguration {
        let clampedFps = max(1, min(fps, 30))
        let config = SCStreamConfiguration()
        config.minimumFrameInterval = CMTime(value: 1, timescale: Int32(clampedFps))
        config.pixelFormat = kCVPixelFormatType_32BGRA
        config.queueDepth = streamQueueDepth
        // The pointer position is sent separately; drawing it here makes every
        // pointer move look like the app itself is changing.
        config.showsCursor = false

        if let region = privateRegion {
            let displayLocalBounds = CGRect(
                x: 0,
                y: 0,
                width: max(2, Double(displayWidth)),
                height: max(2, Double(displayHeight))
            )
            let rawLocalRect = CGRect(
                x: max(0, region.unionRect.minX - region.displayBounds.minX),
                y: max(0, region.unionRect.minY - region.displayBounds.minY),
                width: max(2, region.unionRect.width),
                height: max(2, region.unionRect.height)
            )
            let clipped = rawLocalRect.intersection(displayLocalBounds)
            let localRect = (!clipped.isNull && clipped.width >= 2 && clipped.height >= 2)
                ? clipped
                : displayLocalBounds
            config.sourceRect = localRect
            let scale = Double(displayWidth) / max(1.0, Double(region.displayBounds.width))
            let srcPxW = max(2, Int((Double(localRect.width) * scale).rounded()))
            let srcPxH = max(2, Int((Double(localRect.height) * scale).rounded()))
            let (captureWidth, captureHeight) = scaledDimensions(
                width: srcPxW,
                height: srcPxH,
                maxWidth: maxCaptureWidth
            )
            config.width = captureWidth
            config.height = captureHeight
        } else {
            let (captureWidth, captureHeight) = scaledDimensions(
                width: displayWidth,
                height: displayHeight,
                maxWidth: maxCaptureWidth
            )
            config.width = captureWidth
            config.height = captureHeight
        }
        return config
    }

    private static func makeStreamConfiguration(
        display: SCDisplay,
        privateRegion: PrivateAppRegion?,
        fps: Int = idleCaptureFps
    ) -> SCStreamConfiguration {
        return makeStreamConfiguration(
            displayWidth: display.width,
            displayHeight: display.height,
            privateRegion: privateRegion,
            fps: fps
        )
    }

    /// Computes the union rect + individual clipped rects of a bound PID's layer-0
    /// on-screen windows intersecting `displayBounds`, stamped with `regionSinceTicks`
    /// as a monotonic geometry barrier to drop stale frames during move/resize.
    static func computeAppWindowGeometry(
        pid: pid_t,
        displayBounds: CGRect,
        regionSinceTicks: UInt64 = mach_absolute_time()
    ) -> PrivateAppRegion? {
        guard pid > 0, !displayBounds.isEmpty else { return nil }
        guard let list = CGWindowListCopyWindowInfo(
            [.optionOnScreenOnly, .excludeDesktopElements],
            kCGNullWindowID
        ) as? [[String: Any]] else {
            return nil
        }

        var rects: [CGRect] = []
        var union = CGRect.null
        for info in list {
            guard let ownerPid = (info[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value,
                  ownerPid == pid,
                  let layer = (info[kCGWindowLayer as String] as? NSNumber)?.intValue,
                  layer == 0,
                  let boundsDict = info[kCGWindowBounds as String] as? NSDictionary,
                  let rawRect = CGRect(dictionaryRepresentation: boundsDict),
                  rawRect.width >= 2,
                  rawRect.height >= 2
            else {
                continue
            }
            let clipped = rawRect.intersection(displayBounds)
            guard !clipped.isNull, clipped.width >= 2, clipped.height >= 2 else { continue }
            rects.append(clipped)
            union = union.isNull ? clipped : union.union(clipped)
        }

        guard !rects.isEmpty, !union.isNull, union.width >= 2, union.height >= 2 else {
            return nil
        }
        return PrivateAppRegion(
            pid: pid,
            unionRect: union,
            windowRects: rects,
            displayBounds: displayBounds,
            regionSinceTicks: regionSinceTicks
        )
    }

    private func startPrivateRegionTimerLocked() {
        guard privateRegionTimer == nil else { return }
        let timer = DispatchSource.makeTimerSource(queue: stateQueue)
        timer.schedule(
            deadline: .now() + Self.privateRegionPollIntervalSeconds,
            repeating: Self.privateRegionPollIntervalSeconds,
            leeway: .milliseconds(100)
        )
        timer.setEventHandler { [weak self] in
            self?.pollPrivateRegionGeometryLocked()
        }
        timer.resume()
        privateRegionTimer = timer
    }

    private func stopPrivateRegionTimerLocked() {
        privateRegionTimer?.cancel()
        privateRegionTimer = nil
    }

    private func pollPrivateRegionGeometryLocked() {
        guard isRunning,
              let stream = self.stream,
              let bid = self.privateTargetBundleID,
              !bid.isEmpty
        else {
            stopPrivateRegionTimerLocked()
            return
        }
        // Denylisted private targets fail closed permanently; do not spin calling refreshContentFilter().
        if privateTargetBlockedByDenylist || InputInjector.denylistedBundleIds.contains(bid) {
            privateTargetBlockedByDenylist = true
            setPrivateTargetMissingSuppressed(true)
            activePrivateRegion = nil
            cachedCaptureTarget = nil
            clearLatestCGImageLocked()
            stopPrivateRegionTimerLocked()
            return
        }
        let runningApp = NSRunningApplication.runningApplications(withBundleIdentifier: bid)
            .first(where: { !$0.isTerminated && $0.processIdentifier > 0 })
        guard let runningApp else {
            // Private target app exited: fail closed immediately and refresh the stream filter.
            let wasMissing: Bool = {
                suppressionLock.lock()
                defer { suppressionLock.unlock() }
                return _privateTargetMissingSuppressed
            }()
            if !wasMissing || activePrivateRegion != nil {
                setPrivateTargetMissingSuppressed(true)
                activePrivateRegion = nil
                cachedCaptureTarget = nil
                clearLatestCGImageLocked()
                refreshContentFilter()
            }
            return
        }
        let wasMissing: Bool = {
            suppressionLock.lock()
            defer { suppressionLock.unlock() }
            return _privateTargetMissingSuppressed
        }()
        if wasMissing {
            refreshContentFilter()
            return
        }
        let targetPid = runningApp.processIdentifier

        let displayID = self.activeDisplayID
        let displayBounds = CGDisplayBounds(displayID)
        let newTicks = mach_absolute_time()
        guard let nextRegion = Self.computeAppWindowGeometry(
            pid: targetPid,
            displayBounds: displayBounds,
            regionSinceTicks: newTicks
        ) else {
            return
        }

        if let prev = activePrivateRegion {
            let moved = abs(prev.unionRect.minX - nextRegion.unionRect.minX) >= 1.0
                || abs(prev.unionRect.minY - nextRegion.unionRect.minY) >= 1.0
                || abs(prev.unionRect.width - nextRegion.unionRect.width) >= 1.0
                || abs(prev.unionRect.height - nextRegion.unionRect.height) >= 1.0
                || prev.windowRects != nextRegion.windowRects
            guard moved else { return }
        }

        // Advance geometry barrier immediately so any in-flight pre-move frames are dropped.
        self.activePrivateRegion = nextRegion
        self.clearLatestCGImageLocked()
        let gen = self.lifecycleGeneration
        let privateGen = self.privateFilterGeneration
        let box = StreamBox(stream: stream)

        Task { [weak self] in
            guard let self else { return }
            guard let content = try? await SCShareableContent.excludingDesktopWindows(
                false,
                onScreenWindowsOnly: false
            ),
                  let scDisplay = content.displays.first(where: { $0.displayID == displayID })
                    ?? content.displays.first
            else {
                return
            }
            let displayW = scDisplay.width
            let displayH = scDisplay.height
            let applyTask: Task<(ok: Bool, configFps: Int, myFpsGen: UInt64), Never>? = self.stateQueue.sync {
                guard self.isRunning,
                      self.lifecycleGeneration == gen,
                      self.privateFilterGeneration == privateGen
                else {
                    return nil
                }
                self.streamFpsRetryWorkItem?.cancel()
                self.streamFpsRetryWorkItem = nil
                self.streamFpsUpdateGeneration &+= 1
                let myFpsGen = self.streamFpsUpdateGeneration
                let configFps = self.desiredStreamFpsLocked(now: ProcessInfo.processInfo.systemUptime)
                let prevTask = self.streamFpsUpdateTask
                let task = Task<(ok: Bool, configFps: Int, myFpsGen: UInt64), Never> { [weak self] in
                    _ = await prevTask?.value
                    guard let self else { return (false, configFps, myFpsGen) }
                    let stillCurrent: Bool = self.stateQueue.sync {
                        self.isRunning
                            && self.lifecycleGeneration == gen
                            && self.privateFilterGeneration == privateGen
                    }
                    guard stillCurrent else { return (false, configFps, myFpsGen) }
                    let newConfig = Self.makeStreamConfiguration(
                        displayWidth: displayW,
                        displayHeight: displayH,
                        privateRegion: nextRegion,
                        fps: configFps
                    )
                    do {
                        try await box.stream.updateConfiguration(newConfig)
                        return (true, configFps, myFpsGen)
                    } catch {
                        return (false, configFps, myFpsGen)
                    }
                }
                self.streamFpsUpdateTask = Task { _ = await task.value }
                return task
            }
            guard let applyTask else { return }
            let applied = await applyTask.value
            self.stateQueue.async { [weak self] in
                guard let self,
                      self.isRunning,
                      self.lifecycleGeneration == gen,
                      self.privateFilterGeneration == privateGen
                else {
                    return
                }
                self.activeDisplayWidth = displayW
                self.activeDisplayHeight = displayH
                if applied.ok {
                    if self.streamFpsUpdateGeneration == applied.myFpsGen {
                        self.activePrivateRegion = nextRegion
                        self.appliedStreamFps = applied.configFps
                    } else {
                        self.appliedStreamFps = 0
                    }
                    self.streamFpsRetryCount = 0
                    self.forceNextFrame = true
                    self.forceRequestedAt = 0
                    self.syncStreamFrameRateLocked(now: ProcessInfo.processInfo.systemUptime)
                } else {
                    self.appliedStreamFps = 0
                    self.scheduleStreamFrameRateRetryLocked(gen: gen, fpsGen: applied.myFpsGen)
                }
            }
            if applied.ok {
                self.sampleQueue.async { [weak self] in
                    self?.lastEmittedLumaGrid.removeAll(keepingCapacity: true)
                }
            }
        }
    }

    private static func excludedCaptureApplications(
        from applications: [SCRunningApplication]
    ) -> [SCRunningApplication] {
        var excludedBundleIds = InputInjector.denylistedBundleIds
        let selfPid = ProcessInfo.processInfo.processIdentifier
        if let ownBundleID = Bundle.main.bundleIdentifier, !ownBundleID.isEmpty {
            excludedBundleIds.insert(ownBundleID)
        }
        return applications.filter { app in
            if app.processID == selfPid {
                return true
            }
            if !app.bundleIdentifier.isEmpty && excludedBundleIds.contains(app.bundleIdentifier) {
                return true
            }
            if let resolvedBid = NSRunningApplication(processIdentifier: app.processID)?.bundleIdentifier,
               excludedBundleIds.contains(resolvedBid)
            {
                return true
            }
            return false
        }
    }

    static func isUserStoppedError(_ error: Error) -> Bool {
        if let scError = error as? SCStreamError {
            return scError.code == .userStopped
        }
        let nsError = error as NSError
        if nsError.domain == SCStreamError.errorDomain {
            return nsError.code == SCStreamError.Code.userStopped.rawValue || nsError.code == -3817
        }
        return false
    }

    var isStoppedByUser: Bool {
        stateQueue.sync { self.stoppedByUser }
    }

    /// Clears the user-stopped latch when the user explicitly requests resuming capture.
    func clearUserStopped() {
        stateQueue.sync {
            self.stoppedByUser = false
        }
    }

    /// Latches `stoppedByUser` when `error` is `SCStreamError.userStopped` (exposed for tests).
    @discardableResult
    func latchUserStoppedIfNeeded(for error: Error) -> Bool {
        guard Self.isUserStoppedError(error) else { return false }
        stateQueue.sync {
            self.stoppedByUser = true
            self.immediateFallbackWorkItem?.cancel()
            self.immediateFallbackWorkItem = nil
        }
        return true
    }

    /// Immediately exits burst mode and drops `SCStream` back to `idleCaptureFps`
    /// with 1 fps diff-gated steady-state emission (called on denylisted app switch,
    /// screen lock, mute, or session stop).
    func stopBurst() {
        stateQueue.async { [weak self] in
            self?.clearBurstStateLocked()
        }
    }

    var isBurstActive: Bool {
        let now = ProcessInfo.processInfo.systemUptime
        return stateQueue.sync { self.isInBurstLocked(now: now) }
    }

    var isActingBurstActive: Bool {
        let now = ProcessInfo.processInfo.systemUptime
        return stateQueue.sync { self.isActingBurstActiveLocked(now: now) }
    }

    func start(displayID: CGDirectDisplayID? = nil, userInitiated: Bool = false) async throws {
        let startResult: Result<(UInt64, SCStream?), ScreenCaptureError> = stateQueue.sync {
            if self.stoppedByUser {
                guard userInitiated else {
                    return .failure(.stoppedByUser)
                }
                self.stoppedByUser = false
            }
            self.lifecycleGeneration &+= 1
            self.immediateFallbackWorkItem?.cancel()
            self.immediateFallbackWorkItem = nil
            self.burstExpiryWorkItem?.cancel()
            self.burstExpiryWorkItem = nil
            self.burstExpiryDeadline = 0
            self.streamFpsRetryWorkItem?.cancel()
            self.streamFpsRetryWorkItem = nil
            self.streamFpsRetryCount = 0
            let gen = self.lifecycleGeneration
            let prev = self.stream
            self.stream = nil
            self.cachedCaptureTarget = nil
            self.activePrivateRegion = nil
            self.activeDisplayWidth = 0
            self.activeDisplayHeight = 0
            self.appliedStreamFps = 0
            self.streamFpsUpdateGeneration &+= 1
            self.streamFpsUpdateTask = nil
            self.clearLatestCGImageLocked()
            self.stopPrivateRegionTimerLocked()
            self.isRunning = false
            return .success((gen, prev))
        }
        let (myGen, prevStream) = try startResult.get()
        if let prevStream {
            // Detach stopCapture() so a wedged ScreenCaptureKit stream can never
            // hang start() indefinitely and leave isRunning stuck false.
            Task.detached(priority: .utility) {
                try? await prevStream.stopCapture()
            }
        }

        let content = try await SCShareableContent.excludingDesktopWindows(
            false,
            onScreenWindowsOnly: false
        )
        let isStillCurrentBeforeStart: Bool = stateQueue.sync { self.lifecycleGeneration == myGen }
        guard isStillCurrentBeforeStart else { return }

        let targetID = displayID ?? CGMainDisplayID()
        guard let scDisplay = content.displays.first(where: { $0.displayID == targetID })
            ?? content.displays.first
        else {
            throw ScreenCaptureError.noDisplayAvailable
        }

        let (privateBid, privateGen): (String?, UInt64) = stateQueue.sync {
            (self.privateTargetBundleID, self.privateFilterGeneration)
        }
        let built = Self.makeContentFilterWithAudit(
            display: scDisplay,
            applications: content.applications,
            privateBundleID: privateBid
        )
        stateQueue.sync {
            if self.privateFilterGeneration == privateGen {
                self.setPrivateTargetMissingSuppressed(built.privateTargetMissing)
                self.privateTargetBlockedByDenylist = built.privateTargetDenylisted
            }
        }
        let displayBounds = CGDisplayBounds(scDisplay.displayID)
        let initialPrivateRegion: PrivateAppRegion? = built.targetPid.flatMap { pid in
            Self.computeAppWindowGeometry(
                pid: pid,
                displayBounds: displayBounds,
                regionSinceTicks: mach_absolute_time()
            )
        }
        let initialFps: Int = stateQueue.sync {
            self.desiredStreamFpsLocked(now: ProcessInfo.processInfo.systemUptime)
        }
        let config = Self.makeStreamConfiguration(
            display: scDisplay,
            privateRegion: initialPrivateRegion,
            fps: initialFps
        )

        let newStream = SCStream(filter: built.filter, configuration: config, delegate: self)
        try newStream.addStreamOutput(self, type: .screen, sampleHandlerQueue: sampleQueue)
        try await newStream.startCapture()

        let cachedTarget = CachedCaptureTarget(
            displayID: scDisplay.displayID,
            filter: built.filter,
            displayPointWidth: scDisplay.width,
            displayPointHeight: scDisplay.height
        )

        let (installed, shouldPrewarm, needsFilterRefresh): (Bool, Bool, Bool) = stateQueue.sync {
            guard self.lifecycleGeneration == myGen else {
                return (false, false, false)
            }
            let privateChangedDuringStart = (self.privateFilterGeneration != privateGen)
            let now = ProcessInfo.processInfo.systemUptime
            self.stream = newStream
            self.cachedCaptureTarget = (built.privateTargetMissing || privateChangedDuringStart) ? nil : cachedTarget
            self.activeDisplayID = scDisplay.displayID
            self.activeDisplayWidth = scDisplay.width
            self.activeDisplayHeight = scDisplay.height
            self.appliedStreamFps = initialFps
            self.streamFpsUpdateGeneration &+= 1
            self.activePrivateRegion = privateChangedDuringStart ? nil : initialPrivateRegion
            if !privateChangedDuringStart {
                self.privateTargetBlockedByDenylist = built.privateTargetDenylisted
            }
            self.clearLatestCGImageLocked()
            self.lastEmittedDHash = nil
            self.lastEmittedTime = 0
            self.lastEmittedSequence = 0
            self.lastCompleteSampleAt = now
            self.forceNextFrame = true
            self.forceRequestedAt = 0
            self.isRunning = true
            self.syncStreamFrameRateLocked(now: now)
            if !privateChangedDuringStart && privateBid != nil && !built.privateTargetDenylisted {
                self.startPrivateRegionTimerLocked()
            } else {
                self.stopPrivateRegionTimerLocked()
            }
            let prewarm = !self.didPrewarmOCR
            if prewarm {
                self.didPrewarmOCR = true
            }
            return (true, prewarm, privateChangedDuringStart)
        }
        if !installed {
            try? await newStream.stopCapture()
        } else {
            sampleQueue.async { [weak self] in
                self?.jpegQualityIndex = 0
                self?.lastEncodedQualityIndex = nil
                self?.lockedQualityIndex = nil
                self?.cancelTrailingEmitLocked()
                self?.resetQuadrantStateLocked()
            }
            if shouldPrewarm {
                Task.detached(priority: .low) {
                    TextSnapper.prewarm()
                }
            }
            if needsFilterRefresh {
                refreshContentFilter()
            }
            requestImmediateFrame()
        }
    }

    func stop() async {
        let existing: SCStream? = stateQueue.sync {
            self.lifecycleGeneration &+= 1
            self.immediateFallbackWorkItem?.cancel()
            self.immediateFallbackWorkItem = nil
            let current = self.stream
            self.stream = nil
            self.cachedCaptureTarget = nil
            self.activePrivateRegion = nil
            self.activeDisplayWidth = 0
            self.activeDisplayHeight = 0
            self.appliedStreamFps = 0
            self.streamFpsUpdateGeneration &+= 1
            self.streamFpsUpdateTask = nil
            self.clearLatestCGImageLocked()
            self.lastEmittedSequence = 0
            self.stopPrivateRegionTimerLocked()
            self.isRunning = false
            self.clearBurstStateLocked()
            return current
        }
        setPrivateTargetMissingSuppressed(false)
        if let existing {
            try? await existing.stopCapture()
        }
        cancelAllPostPhashWaiters()
        sampleQueue.async { [weak self] in
            self?.cancelTrailingEmitLocked()
            self?.lastEncodedQualityIndex = nil
            self?.lockedQualityIndex = nil
            self?.resetQuadrantStateLocked()
        }
    }

    func requestImmediateFrame() {
        lockQualityTemporarily(duration: Self.actionQualityLockDurationSeconds)
        stateQueue.async { [weak self] in
            guard let self, !self.stoppedByUser else { return }
            let now = ProcessInfo.processInfo.systemUptime
            let fallbackDelay = self.isInBurstLocked(now: now)
                ? Self.burstImmediateFallbackSeconds
                : Self.normalImmediateFallbackSeconds
            self.forceNextFrame = true
            self.forceRequestedAt = now
            let running = self.isRunning
            let targetDisplay = self.activeDisplayID
            if !running {
                let shouldNotifyStall = (now - self.lastStallNotifyAt) >= 5.0
                if shouldNotifyStall {
                    self.lastStallNotifyAt = now
                }
                Task { [weak self] in
                    guard let self, !self.isEmissionSuppressed, !self.isStoppedByUser else { return }
                    if shouldNotifyStall {
                        self.onStreamStalled?()
                    }
                    do {
                        let frame = try await self.captureScreenshot(displayId: targetDisplay)
                        if !self.isEmissionSuppressed && !self.isStoppedByUser {
                            self.onFrameCaptured?(frame)
                        }
                    } catch {
                        NSLog("[adk-computer-use-mac] ScreenCaptureEngine fallback captureScreenshot failed (stream stopped): %@", error.localizedDescription)
                    }
                }
                return
            }
            self.immediateRequestGeneration &+= 1
            let reqGen = self.immediateRequestGeneration
            let lifeGen = self.lifecycleGeneration

            self.immediateFallbackWorkItem?.cancel()
            let work = DispatchWorkItem { [weak self] in
                guard let self, !self.isEmissionSuppressed, !self.isStoppedByUser else { return }
                let fallbackNow = ProcessInfo.processInfo.systemUptime
                let retained = self.latestRetainedSampleSnapshot()
                let snapshot: (
                    shouldFallback: Bool,
                    retainedSample: RetainedSample?,
                    frameID: UInt64,
                    displayID: CGDirectDisplayID,
                    captureRegion: [Double]?,
                    notifyStall: Bool
                ) = self.stateQueue.sync {
                    guard self.isRunning,
                          self.forceNextFrame,
                          self.lifecycleGeneration == lifeGen,
                          self.immediateRequestGeneration == reqGen
                    else {
                        return (false, nil, 0, targetDisplay, nil, false)
                    }
                    let regionArr = self.activePrivateRegion.flatMap { DisplayGeometry.rectToRegionArray($0.unionRect) }
                    let silentDuration = self.lastCompleteSampleAt > 0
                        ? (fallbackNow - self.lastCompleteSampleAt)
                        : 0
                    // Only reuse a retained SCStream sample if it is genuinely fresh (<=0.35s);
                    // outside burst mode (when SCStream runs at idleCaptureFps), also require
                    // capturedAt >= forceRequestedAt so idle callers never get a pre-request frame.
                    let inBurstNow = self.isInBurstLocked(now: fallbackNow)
                    if let sample = retained,
                       sample.displayID == self.activeDisplayID,
                       sample.privateRegion == self.activePrivateRegion,
                       (fallbackNow - sample.capturedAt) <= 0.35,
                       inBurstNow || sample.capturedAt >= self.forceRequestedAt
                    {
                        let id = self.nextFrameID
                        self.nextFrameID += 1
                        self.forceNextFrame = false
                        self.forceRequestedAt = 0
                        self.lastEmittedTime = fallbackNow
                        if sample.sequence > self.lastEmittedSequence {
                            self.lastEmittedSequence = sample.sequence
                        }
                        return (true, sample, id, self.activeDisplayID, regionArr, false)
                    }
                    if silentDuration >= 1.5 {
                        self.cachedCaptureTarget = nil
                    }
                    var notifyStall = false
                    if silentDuration >= 3.5 && (fallbackNow - self.lastStallNotifyAt) >= 10.0 {
                        self.lastStallNotifyAt = fallbackNow
                        notifyStall = true
                    }
                    return (true, nil, 0, self.activeDisplayID, regionArr, notifyStall)
                }
                guard snapshot.shouldFallback else { return }
                if snapshot.notifyStall {
                    self.onStreamStalled?()
                }
                if let sample = snapshot.retainedSample {
                    self.sampleQueue.async { [weak self] in
                        guard let self, !self.isEmissionSuppressed else { return }
                        var changedRect: [Double]?
                        if let pb = sample.pixelBuffer,
                           Self.sampleLumaGrid(from: pb, into: &self.scratchLumaGrid)
                        {
                            let diff = Self.diffLumaGrids(
                                previous: self.lastEmittedLumaGrid,
                                current: self.scratchLumaGrid,
                                cellThreshold: Self.lumaCellDiffThreshold
                            )
                            changedRect = diff.changedRect
                            self.lastEmittedLumaGrid = self.scratchLumaGrid
                            let hashes = Self.computeQuadrantDiffHashes(fromLumaGrid: self.scratchLumaGrid)
                            self.markQuadrantsEmittedLocked(hashes: hashes)
                        }
                        let materialized: CGImage?
                        if let existingImg = sample.cgImage {
                            materialized = existingImg
                        } else if let pb = sample.pixelBuffer {
                            materialized = self.materializeCGImage(from: pb, privateRegion: sample.privateRegion)
                            if let materialized {
                                self.attachMaterializedImageIfMatching(sequence: sample.sequence, image: materialized)
                            }
                        } else {
                            materialized = nil
                        }
                        guard let cachedImage = materialized else { return }
                        self.cancelTrailingEmitLocked()
                        let dHash = Self.computeFrameDiffHash(cachedImage)
                        if let dHash {
                            self.stateQueue.async {
                                self.lastEmittedDHash = dHash
                            }
                        }
                        guard let encoded = self.encodeAdaptiveJpeg(
                            cachedImage,
                            maxBytes: self.effectiveMaxJpegBytes
                        ) else {
                            return
                        }
                        guard !self.isEmissionSuppressed else { return }
                        // Preserve the sample's REAL display timestamp; never stamp stale pixels
                        // with fresh mach_absolute_time().
                        let frame = CapturedFrame(
                            frameId: snapshot.frameID,
                            displayId: snapshot.displayID,
                            width: encoded.width,
                            height: encoded.height,
                            timestampMs: Int64(Date().timeIntervalSince1970 * 1000),
                            jpegData: encoded.data,
                            displayTimeMs: sample.displayTimeMs,
                            changedRect: changedRect,
                            captureRegion: snapshot.captureRegion,
                            diffHash: dHash
                        )
                        self.onFrameCaptured?(frame)
                    }
                    return
                }
                Task { [weak self] in
                    guard let self, !self.isEmissionSuppressed else { return }
                    let frame: CapturedFrame
                    do {
                        frame = try await self.captureScreenshot(displayId: snapshot.displayID)
                    } catch {
                        NSLog("[adk-computer-use-mac] ScreenCaptureEngine fallback captureScreenshot failed: %@", error.localizedDescription)
                        return
                    }
                    guard !self.isEmissionSuppressed else { return }
                    // Always emit a freshly captured SCScreenshotManager frame even if
                    // onStreamStalled triggered a concurrent SCStream restart (which bumps
                    // lifecycleGeneration); only clear forceNextFrame when still on lifeGen.
                    self.stateQueue.sync {
                        if self.lifecycleGeneration == lifeGen {
                            self.forceNextFrame = false
                            self.forceRequestedAt = 0
                            self.lastEmittedTime = ProcessInfo.processInfo.systemUptime
                        }
                    }
                    if !self.isEmissionSuppressed {
                        self.onFrameCaptured?(frame)
                    }
                }
            }
            self.immediateFallbackWorkItem = work
            DispatchQueue.global(qos: .userInitiated).asyncAfter(deadline: .now() + fallbackDelay, execute: work)
        }
    }

    private func captureTarget(displayId: CGDirectDisplayID?) async throws -> CachedCaptureTarget {
        let targetState: Result<(CGDirectDisplayID, CachedCaptureTarget?), ScreenCaptureError> = stateQueue.sync {
            if self.stoppedByUser {
                return .failure(.stoppedByUser)
            }
            let targetID = displayId ?? self.activeDisplayID
            if let existing = self.cachedCaptureTarget, existing.displayID == targetID {
                return .success((targetID, existing))
            }
            return .success((targetID, nil))
        }
        let (requestedID, cached) = try targetState.get()
        if let cached {
            return cached
        }

        let content = try await SCShareableContent.excludingDesktopWindows(
            false,
            onScreenWindowsOnly: false
        )
        guard let scDisplay = content.displays.first(where: { $0.displayID == requestedID })
            ?? content.displays.first
        else {
            throw ScreenCaptureError.noDisplayAvailable
        }

        let privateBid: String? = stateQueue.sync { self.privateTargetBundleID }
        let built = Self.makeContentFilterWithAudit(
            display: scDisplay,
            applications: content.applications,
            privateBundleID: privateBid
        )
        if built.privateTargetMissing, let privateBid {
            throw ScreenCaptureError.privateTargetNotRunning(privateBid)
        }
        let fresh = CachedCaptureTarget(
            displayID: scDisplay.displayID,
            filter: built.filter,
            displayPointWidth: scDisplay.width,
            displayPointHeight: scDisplay.height
        )
        stateQueue.async {
            if self.isRunning && self.activeDisplayID == fresh.displayID && self.cachedCaptureTarget == nil {
                self.cachedCaptureTarget = fresh
            }
        }
        return fresh
    }

    /// Pure display-point geometry calculator for `captureCropDHash`, keeping `sourceRect`
    /// in unscaled display points (e.g. `1728x1117`, or relative to `privateRegion.unionRect`
    /// when single-app private capture is active) while sampling the exact `cw x ch`
    /// region matching Go's `vision.CropDHash` on the streamed frame (`<= maxCaptureWidth`).
    static func cropDHashConfiguration(
        displayPointWidth: Int,
        displayPointHeight: Int,
        normalizedX: Double,
        normalizedY: Double,
        sizePx: Int = 128,
        privateRegion: PrivateAppRegion? = nil
    ) -> (sourceRect: CGRect, outputWidth: Int, outputHeight: Int) {
        let originX: Double
        let originY: Double
        let regionWidthPt: Double
        let regionHeightPt: Double
        if let region = privateRegion, region.unionRect.width >= 2, region.unionRect.height >= 2 {
            originX = max(0, region.unionRect.minX - region.displayBounds.minX)
            originY = max(0, region.unionRect.minY - region.displayBounds.minY)
            regionWidthPt = min(Double(displayPointWidth) - originX, region.unionRect.width)
            regionHeightPt = min(Double(displayPointHeight) - originY, region.unionRect.height)
        } else {
            originX = 0
            originY = 0
            regionWidthPt = Double(displayPointWidth)
            regionHeightPt = Double(displayPointHeight)
        }
        let safeRegionW = max(2, Int(regionWidthPt.rounded()))
        let safeRegionH = max(2, Int(regionHeightPt.rounded()))
        let (frameW, frameH) = scaledDimensions(
            width: safeRegionW,
            height: safeRegionH,
            maxWidth: maxCaptureWidth
        )
        let clampedCrop = max(16, sizePx)
        let cw = min(clampedCrop, frameW)
        let ch = min(clampedCrop, frameH)
        let clampedNX = min(max(normalizedX, 0.0), 1.0)
        let clampedNY = min(max(normalizedY, 0.0), 1.0)
        let cx = Int((clampedNX * Double(frameW)).rounded())
        let cy = Int((clampedNY * Double(frameH)).rounded())
        let left = min(max(cx - cw / 2, 0), max(0, frameW - cw))
        let top = min(max(cy - ch / 2, 0), max(0, frameH - ch))

        let scaleX = regionWidthPt / Double(max(1, frameW))
        let scaleY = regionHeightPt / Double(max(1, frameH))

        let sourceRect = CGRect(
            x: originX + Double(left) * scaleX,
            y: originY + Double(top) * scaleY,
            width: Double(cw) * scaleX,
            height: Double(ch) * scaleY
        )
        return (sourceRect, cw, ch)
    }

    /// Waits up to `timeoutMs` (default `80 ms`) for a newer `SCStream` frame after
    /// `afterSequence` and computes the 64-bit crop dHash inline directly from the
    /// stream's `CVPixelBuffer` (zero full-frame copy, zero extra `SCScreenshotManager` IPC).
    /// Returns `nil` on timeout, display mismatch, or when the stream is not running so
    /// callers can fall back cleanly to `captureCropDHash`.
    func waitAndComputePostPhash(
        afterSequence: UInt64,
        normalizedX: Double,
        normalizedY: Double,
        displayId: CGDirectDisplayID? = nil,
        sizePx: Int = 128,
        timeoutMs: Int = 80
    ) async -> String? {
        guard !isEmissionSuppressed else { return nil }
        let retained = latestRetainedSampleSnapshot()
        let (running, activeID): (Bool, CGDirectDisplayID) = stateQueue.sync {
            (self.isRunning, self.activeDisplayID)
        }
        guard running else { return nil }
        if let displayId, displayId != activeID { return nil }

        // Fast-path: read directly from the newest accepted SCStream sample buffer
        // (including frames retained across interval drops, used by wait_for_change baseline).
        if let sample = retained,
           sample.sequence > afterSequence,
           sample.displayID == activeID
        {
            if let pb = sample.pixelBuffer,
               let hash = Self.computeCropDHash(
                from: pb,
                normalizedX: normalizedX,
                normalizedY: normalizedY,
                sizePx: sizePx
               )
            {
                return hash
            }
            if let cachedImage = sample.cgImage {
                return Self.computeCropDHash(
                    from: cachedImage,
                    normalizedX: normalizedX,
                    normalizedY: normalizedY,
                    sizePx: sizePx
                )
            }
        }

        let clampedTimeoutMs = min(max(timeoutMs, 10), 500)
        return await withCheckedContinuation { (continuation: CheckedContinuation<String?, Never>) in
            phashLock.lock()
            let waiterID = nextWaiterID
            nextWaiterID &+= 1
            postPhashWaiters.append(
                PostPhashWaiter(
                    id: waiterID,
                    afterSequence: afterSequence,
                    normalizedX: normalizedX,
                    normalizedY: normalizedY,
                    sizePx: sizePx,
                    continuation: continuation
                )
            )
            phashLock.unlock()

            sampleQueue.asyncAfter(deadline: .now() + .milliseconds(clampedTimeoutMs)) { [weak self] in
                guard let self else { return }
                self.phashLock.lock()
                if let idx = self.postPhashWaiters.firstIndex(where: { $0.id == waiterID }) {
                    let expired = self.postPhashWaiters.remove(at: idx)
                    self.phashLock.unlock()
                    expired.continuation.resume(returning: nil)
                } else {
                    self.phashLock.unlock()
                }
            }
        }
    }

    private func cancelAllPostPhashWaiters() {
        phashLock.lock()
        let pending = postPhashWaiters
        postPhashWaiters.removeAll(keepingCapacity: false)
        phashLock.unlock()
        for waiter in pending {
            waiter.continuation.resume(returning: nil)
        }
    }

    private func fulfillPostPhashWaiters(sequence: UInt64, pixelBuffer: CVPixelBuffer) {
        phashLock.lock()
        guard !postPhashWaiters.isEmpty else {
            phashLock.unlock()
            return
        }
        var ready: [PostPhashWaiter] = []
        postPhashWaiters.removeAll { waiter in
            if sequence > waiter.afterSequence {
                ready.append(waiter)
                return true
            }
            return false
        }
        phashLock.unlock()

        for waiter in ready {
            let hash = Self.computeCropDHash(
                from: pixelBuffer,
                normalizedX: waiter.normalizedX,
                normalizedY: waiter.normalizedY,
                sizePx: waiter.sizePx
            )
            waiter.continuation.resume(returning: hash)
        }
    }

    /// Captures a fresh square crop around the normalized target point in
    /// frame-pixel coordinates (matching Go `vision.CropDHash`) and returns its
    /// 64-bit luminance+chroma dHash hex.
    func captureCropDHash(
        normalizedX: Double,
        normalizedY: Double,
        displayId: CGDirectDisplayID? = nil,
        sizePx: Int = 128
    ) async throws -> String {
        let target = try await captureTarget(displayId: displayId)
        let privateRegion: PrivateAppRegion? = stateQueue.sync {
            (displayId == nil || displayId == self.activeDisplayID) ? self.activePrivateRegion : nil
        }
        let crop = Self.cropDHashConfiguration(
            displayPointWidth: target.displayPointWidth,
            displayPointHeight: target.displayPointHeight,
            normalizedX: normalizedX,
            normalizedY: normalizedY,
            sizePx: sizePx,
            privateRegion: privateRegion
        )

        let config = SCStreamConfiguration()
        config.sourceRect = crop.sourceRect
        config.width = crop.outputWidth
        config.height = crop.outputHeight
        config.showsCursor = false

        let image = try await SCScreenshotManager.captureImage(
            contentFilter: target.filter,
            configuration: config
        )
        let hash = Self.computeDHash(image)
        return Self.formatDHashHex(hash)
    }

    /// Computes the 64-bit luminance+chroma crop dHash directly from a `CVPixelBuffer`
    /// without allocating or copying a full-frame `CGImage`, matching `computeDHash` and
    /// Go's `vision.CropDHash` bit-for-bit.
    static func computeCropDHash(
        from pixelBuffer: CVPixelBuffer,
        normalizedX: Double,
        normalizedY: Double,
        sizePx: Int = 128
    ) -> String? {
        guard CVPixelBufferLockBaseAddress(pixelBuffer, .readOnly) == kCVReturnSuccess else {
            return nil
        }
        defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, .readOnly) }

        guard let baseAddress = CVPixelBufferGetBaseAddress(pixelBuffer) else { return nil }
        let frameW = CVPixelBufferGetWidth(pixelBuffer)
        let frameH = CVPixelBufferGetHeight(pixelBuffer)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(pixelBuffer)
        guard frameW > 0, frameH > 0, bytesPerRow >= frameW * 4 else { return nil }

        let clampedCrop = max(16, sizePx)
        let cw = min(clampedCrop, frameW)
        let ch = min(clampedCrop, frameH)
        let clampedNX = min(max(normalizedX, 0.0), 1.0)
        let clampedNY = min(max(normalizedY, 0.0), 1.0)
        let cx = Int((clampedNX * Double(frameW)).rounded())
        let cy = Int((clampedNY * Double(frameH)).rounded())
        let left = min(max(cx - cw / 2, 0), max(0, frameW - cw))
        let top = min(max(cy - ch / 2, 0), max(0, frameH - ch))

        let pixelFormat = CVPixelBufferGetPixelFormatType(pixelBuffer)
        let rOff: Int
        let gOff: Int
        let bOff: Int
        switch pixelFormat {
        case kCVPixelFormatType_32RGBA:
            rOff = 0; gOff = 1; bOff = 2
        case kCVPixelFormatType_32ARGB:
            rOff = 1; gOff = 2; bOff = 3
        default:
            bOff = 0; gOff = 1; rOff = 2
        }

        let src = baseAddress.assumingMemoryBound(to: UInt8.self)
        var hash: UInt64 = 0
        var bit: UInt64 = 0

        // Pass 1 (bits 0..39): 9x5 horizontal luminance gradient.
        for r in 0..<5 {
            let (y0, y1, stepY) = cellSpan(total: ch, gridN: 5, idx: r)
            var prev: UInt8 = 0
            for c in 0..<9 {
                let (x0, x1, stepX) = cellSpan(total: cw, gridN: 9, idx: c)
                var sumY: UInt64 = 0
                var count: UInt64 = 0
                var y = y0
                while y < y1 {
                    let rowPtr = src.advanced(by: (top + y) * bytesPerRow)
                    var x = x0
                    while x < x1 {
                        let off = (left + x) * 4
                        let (yv, _, _) = rgbToYCbCr(rowPtr[off + rOff], rowPtr[off + gOff], rowPtr[off + bOff])
                        sumY += UInt64(yv)
                        count += 1
                        x += stepX
                    }
                    y += stepY
                }
                let curr: UInt8
                if count == 0 {
                    let py = top + min(max(y0, 0), ch - 1)
                    let px = left + min(max(x0, 0), cw - 1)
                    let off = py * bytesPerRow + px * 4
                    curr = rgbToYCbCr(src[off + rOff], src[off + gOff], src[off + bOff]).y
                } else {
                    curr = UInt8(sumY / count)
                }
                if c > 0 {
                    if prev > curr {
                        hash |= (1 << bit)
                    }
                    bit += 1
                }
                prev = curr
            }
        }

        // Pass 2 (bits 40..63): 4x2 coarse Y / Cr / Cb bits.
        var coarseIdx: UInt64 = 0
        for r in 0..<2 {
            let (y0, y1, stepY) = cellSpan(total: ch, gridN: 2, idx: r)
            for c in 0..<4 {
                let (x0, x1, stepX) = cellSpan(total: cw, gridN: 4, idx: c)
                var sumY: UInt64 = 0
                var sumCb: UInt64 = 0
                var sumCr: UInt64 = 0
                var count: UInt64 = 0
                var y = y0
                while y < y1 {
                    let rowPtr = src.advanced(by: (top + y) * bytesPerRow)
                    var x = x0
                    while x < x1 {
                        let off = (left + x) * 4
                        let (yv, cb, cr) = rgbToYCbCr(rowPtr[off + rOff], rowPtr[off + gOff], rowPtr[off + bOff])
                        sumY += UInt64(yv)
                        sumCb += UInt64(cb)
                        sumCr += UInt64(cr)
                        count += 1
                        x += stepX
                    }
                    y += stepY
                }
                let yv: UInt8
                let cb: UInt8
                let cr: UInt8
                if count == 0 {
                    let py = top + min(max(y0, 0), ch - 1)
                    let px = left + min(max(x0, 0), cw - 1)
                    let off = py * bytesPerRow + px * 4
                    (yv, cb, cr) = rgbToYCbCr(src[off + rOff], src[off + gOff], src[off + bOff])
                } else {
                    yv = UInt8(sumY / count)
                    cb = UInt8(sumCb / count)
                    cr = UInt8(sumCr / count)
                }
                if yv > 128 {
                    hash |= (1 << (40 + coarseIdx))
                }
                if cr > 128 {
                    hash |= (1 << (48 + coarseIdx))
                }
                if cb > 128 {
                    hash |= (1 << (56 + coarseIdx))
                }
                coarseIdx += 1
            }
        }
        return formatDHashHex(hash)
    }

    /// Computes the 64-bit luminance+chroma crop dHash from an already-materialized `CGImage`.
    static func computeCropDHash(
        from image: CGImage,
        normalizedX: Double,
        normalizedY: Double,
        sizePx: Int = 128
    ) -> String {
        let frameW = image.width
        let frameH = image.height
        guard frameW > 0, frameH > 0 else { return formatDHashHex(0) }
        let clampedCrop = max(16, sizePx)
        let cw = min(clampedCrop, frameW)
        let ch = min(clampedCrop, frameH)
        let clampedNX = min(max(normalizedX, 0.0), 1.0)
        let clampedNY = min(max(normalizedY, 0.0), 1.0)
        let cx = Int((clampedNX * Double(frameW)).rounded())
        let cy = Int((clampedNY * Double(frameH)).rounded())
        let left = min(max(cx - cw / 2, 0), max(0, frameW - cw))
        let top = min(max(cy - ch / 2, 0), max(0, frameH - ch))
        let cropped = image.cropping(to: CGRect(x: left, y: top, width: cw, height: ch)) ?? image
        return formatDHashHex(computeDHash(cropped))
    }

    /// Captures a single JPEG screenshot (<= 1280px wide, <= 80KB) excluding ADK Computer Use windows
    /// (and cropped to the active single-app private capture region when bound).
    func captureScreenshot(displayId: CGDirectDisplayID? = nil) async throws -> CapturedFrame {
        if isStoppedByUser {
            throw ScreenCaptureError.stoppedByUser
        }
        let target = try await captureTarget(displayId: displayId)
        let privateRegion: PrivateAppRegion? = stateQueue.sync { self.activePrivateRegion }
        let config = SCStreamConfiguration()
        // The pointer position is sent separately; drawing it here makes every
        // pointer move look like the app itself is changing.
        config.showsCursor = false
        if let region = privateRegion, displayId == nil || displayId == target.displayID {
            let localRect = CGRect(
                x: max(0, region.unionRect.minX - region.displayBounds.minX),
                y: max(0, region.unionRect.minY - region.displayBounds.minY),
                width: max(2, region.unionRect.width),
                height: max(2, region.unionRect.height)
            )
            config.sourceRect = localRect
            let scale = Double(target.displayPointWidth) / max(1.0, Double(region.displayBounds.width))
            let srcPxW = max(2, Int((Double(localRect.width) * scale).rounded()))
            let srcPxH = max(2, Int((Double(localRect.height) * scale).rounded()))
            let (w, h) = Self.scaledDimensions(width: srcPxW, height: srcPxH, maxWidth: Self.maxCaptureWidth)
            config.width = w
            config.height = h
        } else {
            let (w, h) = Self.scaledDimensions(
                width: target.displayPointWidth,
                height: target.displayPointHeight,
                maxWidth: Self.maxCaptureWidth
            )
            config.width = w
            config.height = h
        }

        let baselineSequence = latestFrameSequence
        let image = try await SCScreenshotManager.captureImage(
            contentFilter: target.filter,
            configuration: config
        )
        let now = ProcessInfo.processInfo.systemUptime
        let capturedDisplayTimeMs = Self.machTicksToMonotonicMs(mach_absolute_time())
        let capturedDisplayID = target.displayID
        let matchedPrivateRegion: PrivateAppRegion? = (displayId == nil || displayId == target.displayID)
            ? privateRegion
            : nil
        storeFallbackScreenshotIfNoNewerSample(
            image: image,
            displayID: capturedDisplayID,
            privateRegion: matchedPrivateRegion,
            capturedAt: now,
            displayTimeMs: capturedDisplayTimeMs,
            baselineSequence: baselineSequence
        )
        guard let encoded = Self.encodeJpegWithinBudget(image, maxBytes: effectiveMaxJpegBytes) else {
            throw ScreenCaptureError.jpegEncodingFailed
        }

        let dHash = Self.computeFrameDiffHash(image)
        let frameID: UInt64 = stateQueue.sync {
            let id = self.nextFrameID
            self.nextFrameID += 1
            return id
        }
        let regionArr = matchedPrivateRegion.flatMap { DisplayGeometry.rectToRegionArray($0.unionRect) }
        return CapturedFrame(
            frameId: frameID,
            displayId: target.displayID,
            width: encoded.width,
            height: encoded.height,
            timestampMs: Int64(Date().timeIntervalSince1970 * 1000),
            jpegData: encoded.data,
            displayTimeMs: capturedDisplayTimeMs,
            changedRect: nil,
            captureRegion: regionArr,
            diffHash: dHash
        )
    }

    /// Returns a recently captured `CGImage` for local Vision OCR, or captures a fresh
    /// display image (excluding ADK Computer Use windows) when no fresh frame is cached.
    func latestImageOrCapture(
        displayId: CGDirectDisplayID? = nil,
        maxAgeSeconds: TimeInterval = 2.0
    ) async throws -> CGImage {
        let now = ProcessInfo.processInfo.systemUptime
        let retained = latestRetainedSampleSnapshot()
        let (running, expectedDisplayID, currentPrivateRegion): (Bool, CGDirectDisplayID, PrivateAppRegion?) = stateQueue.sync {
            (self.isRunning, displayId ?? self.activeDisplayID, self.activePrivateRegion)
        }
        if let sample = retained,
           sample.displayID == expectedDisplayID,
           sample.privateRegion == currentPrivateRegion
        {
            let age = now - sample.capturedAt
            // Honor strict maxAgeSeconds (< minFrameIntervalSeconds) even while running;
            // otherwise SCStream only emits complete frames on change, so the retained sample is current.
            let freshEnough: Bool
            if maxAgeSeconds < Self.minFrameIntervalSeconds {
                freshEnough = age <= maxAgeSeconds
            } else {
                freshEnough = running || age <= maxAgeSeconds
            }
            if freshEnough {
                if let img = sample.cgImage {
                    return img
                }
                if let pb = sample.pixelBuffer,
                   let materialized = materializeCGImage(from: pb, privateRegion: sample.privateRegion)
                {
                    attachMaterializedImageIfMatching(sequence: sample.sequence, image: materialized)
                    return materialized
                }
            }
        }

        let target = try await captureTarget(displayId: displayId)
        let privateRegion: PrivateAppRegion? = stateQueue.sync { self.activePrivateRegion }
        let config = SCStreamConfiguration()
        config.showsCursor = false
        if let region = privateRegion, displayId == nil || displayId == target.displayID {
            let localRect = CGRect(
                x: max(0, region.unionRect.minX - region.displayBounds.minX),
                y: max(0, region.unionRect.minY - region.displayBounds.minY),
                width: max(2, region.unionRect.width),
                height: max(2, region.unionRect.height)
            )
            config.sourceRect = localRect
            let scale = Double(target.displayPointWidth) / max(1.0, Double(region.displayBounds.width))
            let srcPxW = max(2, Int((Double(localRect.width) * scale).rounded()))
            let srcPxH = max(2, Int((Double(localRect.height) * scale).rounded()))
            let (w, h) = Self.scaledDimensions(width: srcPxW, height: srcPxH, maxWidth: Self.maxCaptureWidth)
            config.width = w
            config.height = h
        } else {
            let (w, h) = Self.scaledDimensions(
                width: target.displayPointWidth,
                height: target.displayPointHeight,
                maxWidth: Self.maxCaptureWidth
            )
            config.width = w
            config.height = h
        }

        let baselineSequence = latestFrameSequence
        let image = try await SCScreenshotManager.captureImage(
            contentFilter: target.filter,
            configuration: config
        )
        let capturedAt = ProcessInfo.processInfo.systemUptime
        let capturedDisplayTimeMs = Self.machTicksToMonotonicMs(mach_absolute_time())
        let capturedDisplayID = target.displayID
        let matchedPrivateRegion: PrivateAppRegion? = (displayId == nil || displayId == target.displayID)
            ? privateRegion
            : nil
        storeFallbackScreenshotIfNoNewerSample(
            image: image,
            displayID: capturedDisplayID,
            privateRegion: matchedPrivateRegion,
            capturedAt: capturedAt,
            displayTimeMs: capturedDisplayTimeMs,
            baselineSequence: baselineSequence
        )
        return image
    }

    // MARK: - SCStreamOutput

    struct LumaDiffResult: Sendable, Equatable {
        let changedCells: Int
        let changedRect: [Double]?
        let quadrantChangedCounts: [Int]
    }

    /// Extracts Mach host ticks from `SCStreamFrameInfo.displayTime` sample attachments.
    static func extractDisplayTimeTicks(from sampleBuffer: CMSampleBuffer) -> UInt64? {
        guard let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: false)
            as? [[SCStreamFrameInfo: Any]],
              let raw = attachments.first?[.displayTime]
        else {
            return nil
        }
        if let num = raw as? NSNumber {
            let val = num.uint64Value
            return val > 0 ? val : nil
        }
        if let val = raw as? UInt64, val > 0 {
            return val
        }
        return nil
    }

    func stream(
        _ stream: SCStream,
        didOutputSampleBuffer sampleBuffer: CMSampleBuffer,
        of type: SCStreamOutputType
    ) {
        guard !isEmissionSuppressed else { return }
        guard type == .screen, sampleBuffer.isValid else { return }

        guard let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: false)
            as? [[SCStreamFrameInfo: Any]],
              let rawStatus = attachments.first?[.status],
              let statusInt = (rawStatus as? Int) ?? (rawStatus as? NSNumber)?.intValue,
              let status = SCFrameStatus(rawValue: statusInt),
              status == .complete
        else {
            return
        }

        let displayTimeTicks = Self.extractDisplayTimeTicks(from: sampleBuffer)
        let displayTimeMs = displayTimeTicks.map { Self.machTicksToMonotonicMs($0) }
            ?? Self.machTicksToMonotonicMs(mach_absolute_time())

        let now = ProcessInfo.processInfo.systemUptime
        let streamContext: (
            active: Bool,
            forceDue: Bool,
            inBurst: Bool,
            intervalReady: Bool,
            isKeepaliveDue: Bool,
            lastEmittedTime: TimeInterval,
            minInterval: TimeInterval,
            lifecycleGen: UInt64,
            privateRegion: PrivateAppRegion?,
            displayID: CGDirectDisplayID
        ) = stateQueue.sync {
            guard self.isRunning, self.stream === stream else {
                return (false, false, false, false, false, 0, Self.minFrameIntervalSeconds, self.lifecycleGeneration, nil, self.activeDisplayID)
            }
            self.lastCompleteSampleAt = now
            let burst = self.isInBurstLocked(now: now)
            let holdback = burst
                ? Self.burstImmediateHoldbackSeconds
                : Self.normalImmediateHoldbackSeconds
            let elapsed = now - self.lastEmittedTime
            let minInterval = burst ? Self.burstMinFrameIntervalSeconds : Self.minFrameIntervalSeconds
            let keepaliveDue = self.lastEmittedTime == 0 || elapsed >= Self.keepaliveIntervalSeconds
            if self.forceNextFrame {
                let due = !(self.forceRequestedAt > 0 && (now - self.forceRequestedAt) < holdback)
                return (true, due, burst, due, keepaliveDue, self.lastEmittedTime, minInterval, self.lifecycleGeneration, self.activePrivateRegion, self.activeDisplayID)
            }
            let ready = elapsed >= minInterval
            return (true, false, burst, ready, keepaliveDue, self.lastEmittedTime, minInterval, self.lifecycleGeneration, self.activePrivateRegion, self.activeDisplayID)
        }
        guard streamContext.active else { return }

        // Stale-geometry barrier during single-app private capture window move/resize:
        // drop frames whose hardware displayTime predates the current capture region update.
        if let region = streamContext.privateRegion,
           let ticks = displayTimeTicks,
           ticks < region.regionSinceTicks
        {
            return
        }

        guard let pixelBuffer = CMSampleBufferGetImageBuffer(sampleBuffer) else { return }

        phashLock.lock()
        _latestFrameSequence &+= 1
        let sampleSeq = _latestFrameSequence
        phashLock.unlock()

        // Retain the newest accepted CVPixelBuffer, sequence, and real display timestamp on
        // EVERY complete sample so fallback paths, trailing emit, settle timer, OCR, and
        // wait_for_change baseline always observe the newest pixels and real displayTimeMs.
        storeRetainedSample(
            RetainedSample(
                pixelBuffer: pixelBuffer,
                cgImage: nil,
                displayID: streamContext.displayID,
                privateRegion: streamContext.privateRegion,
                capturedAt: now,
                sequence: sampleSeq,
                displayTimeMs: displayTimeMs
            )
        )

        // Serve any pending inline post-action pHash waiters directly from this zero-copy CVPixelBuffer
        // before gating/skipping full-frame JPEG encoding.
        fulfillPostPhashWaiters(sequence: sampleSeq, pixelBuffer: pixelBuffer)

        // Zero-copy 256x160 CVPixelBuffer luma gate directly on sampleQueue:
        // ZERO Data copy and ZERO CGImage allocation for skipped frames.
        guard Self.sampleLumaGrid(from: pixelBuffer, into: &scratchLumaGrid) else { return }
        let lumaDiff = Self.diffLumaGrids(
            previous: lastEmittedLumaGrid,
            current: scratchLumaGrid,
            cellThreshold: Self.lumaCellDiffThreshold
        )
        let hasLumaChange = lumaDiff.changedCells > 0

        // Fast zero-copy 2x2 quadrant perceptual-delta & visual-settle tracker derived from the luma grid.
        var quadrantHashes: [UInt64]?
        var quadrantSettledNow = false
        var nonChurningChanged = false
        var needsSettleTimer = false
        let sampleInterval = streamContext.inBurst
            ? min(Self.quadrantSampleMinIntervalSeconds, Self.burstMinFrameIntervalSeconds)
            : Self.quadrantSampleMinIntervalSeconds
        let shouldSampleQuadrants = streamContext.forceDue
            || streamContext.intervalReady
            || (now - lastQuadrantSampleTime) >= sampleInterval
        if shouldSampleQuadrants {
            lastQuadrantSampleTime = now
            let hashes = Self.computeQuadrantDiffHashes(fromLumaGrid: scratchLumaGrid)
            quadrantHashes = hashes
            let eval = evaluateQuadrantDeltaLocked(hashes: hashes, now: now)
            quadrantSettledNow = eval.settledNow
            nonChurningChanged = eval.nonChurningChanged
            needsSettleTimer = eval.needsSettleTimer
            if needsSettleTimer && !streamContext.forceDue && !quadrantSettledNow {
                scheduleQuadrantSettleTimerLocked(stream: stream)
            }
        }

        // Fast-path drop when nothing changed and neither force/settle/keepalive is due.
        if !streamContext.forceDue && !quadrantSettledNow {
            if !hasLumaChange && !nonChurningChanged && !streamContext.isKeepaliveDue {
                return
            }
            if !streamContext.intervalReady && !nonChurningChanged {
                if hasLumaChange {
                    scheduleTrailingEmitLocked(
                        stream: stream,
                        lifeGen: streamContext.lifecycleGen,
                        targetDeadline: streamContext.lastEmittedTime + streamContext.minInterval,
                        minInterval: streamContext.minInterval
                    )
                }
                return
            }
        }

        let decision: (
            shouldEmit: Bool,
            frameID: UInt64,
            displayID: CGDirectDisplayID,
            privateRegion: PrivateAppRegion?,
            trailingDeadline: TimeInterval?,
            trailingMinInterval: TimeInterval
        ) = stateQueue.sync {
            guard self.isRunning, self.stream === stream else {
                return (false, 0, self.activeDisplayID, nil, nil, Self.minFrameIntervalSeconds)
            }
            let inBurstNow = self.isInBurstLocked(now: now)
            let holdback = inBurstNow
                ? Self.burstImmediateHoldbackSeconds
                : Self.normalImmediateHoldbackSeconds
            if self.forceNextFrame {
                if self.forceRequestedAt > 0 && (now - self.forceRequestedAt) < holdback {
                    return (false, 0, self.activeDisplayID, nil, nil, Self.minFrameIntervalSeconds)
                }
                let id = self.nextFrameID
                self.nextFrameID += 1
                self.lastEmittedTime = now
                if sampleSeq > self.lastEmittedSequence {
                    self.lastEmittedSequence = sampleSeq
                }
                self.forceNextFrame = false
                self.forceRequestedAt = 0
                self.immediateFallbackWorkItem?.cancel()
                self.immediateFallbackWorkItem = nil
                return (true, id, self.activeDisplayID, self.activePrivateRegion, nil, Self.minFrameIntervalSeconds)
            }

            if quadrantSettledNow {
                let id = self.nextFrameID
                self.nextFrameID += 1
                self.lastEmittedTime = now
                if sampleSeq > self.lastEmittedSequence {
                    self.lastEmittedSequence = sampleSeq
                }
                return (true, id, self.activeDisplayID, self.activePrivateRegion, nil, Self.minFrameIntervalSeconds)
            }

            let elapsed = now - self.lastEmittedTime
            let minInterval = Self.effectiveIdleMinInterval(
                inBurst: inBurstNow,
                nonChurningChanged: nonChurningChanged
            )
            let isChanged = hasLumaChange || nonChurningChanged
            if elapsed < minInterval {
                let deadline = isChanged ? (self.lastEmittedTime + minInterval) : nil
                return (false, 0, self.activeDisplayID, nil, deadline, minInterval)
            }
            let isKeepaliveDue = elapsed >= Self.keepaliveIntervalSeconds

            guard isChanged || isKeepaliveDue else {
                return (false, 0, self.activeDisplayID, nil, nil, minInterval)
            }

            let id = self.nextFrameID
            self.nextFrameID += 1
            self.lastEmittedTime = now
            if sampleSeq > self.lastEmittedSequence {
                self.lastEmittedSequence = sampleSeq
            }
            return (true, id, self.activeDisplayID, self.activePrivateRegion, nil, minInterval)
        }

        if !decision.shouldEmit {
            if let trailingDeadline = decision.trailingDeadline {
                scheduleTrailingEmitLocked(
                    stream: stream,
                    lifeGen: streamContext.lifecycleGen,
                    targetDeadline: trailingDeadline,
                    minInterval: decision.trailingMinInterval
                )
            }
            return
        }
        guard !isEmissionSuppressed else { return }
        guard let cgImage = materializeCGImage(from: pixelBuffer, privateRegion: decision.privateRegion) else {
            return
        }

        cancelTrailingEmitLocked()
        attachMaterializedImageIfMatching(sequence: sampleSeq, image: cgImage)
        let dHash: UInt64?
        if decision.privateRegion == nil, let pbHash = Self.computeFrameDiffHash(from: pixelBuffer) {
            dHash = pbHash
        } else {
            dHash = Self.computeFrameDiffHash(cgImage)
        }
        if let dHash {
            stateQueue.async {
                self.lastEmittedDHash = dHash
            }
        }

        lastEmittedLumaGrid = scratchLumaGrid
        if let hashes = quadrantHashes {
            markQuadrantsEmittedLocked(hashes: hashes)
        }
        guard let encoded = encodeAdaptiveJpeg(cgImage, maxBytes: effectiveMaxJpegBytes) else {
            return
        }
        guard !isEmissionSuppressed else { return }

        let captureRegion = decision.privateRegion.flatMap { DisplayGeometry.rectToRegionArray($0.unionRect) }
        let frame = CapturedFrame(
            frameId: decision.frameID,
            displayId: decision.displayID,
            width: encoded.width,
            height: encoded.height,
            timestampMs: Int64(Date().timeIntervalSince1970 * 1000),
            jpegData: encoded.data,
            displayTimeMs: displayTimeMs,
            changedRect: lumaDiff.changedRect,
            captureRegion: captureRegion,
            diffHash: dHash
        )
        onFrameCaptured?(frame)
    }

    /// Schedules ONE trailing emit on `sampleQueue` at `targetDeadline` (`lastEmittedTime + minInterval`)
    /// so the final frame of an animation dropped by the interval gate is never lost.
    private func scheduleTrailingEmitLocked(
        stream: SCStream,
        lifeGen: UInt64,
        targetDeadline: TimeInterval,
        minInterval: TimeInterval
    ) {
        if trailingEmitWorkItem != nil
            && targetDeadline >= trailingEmitDeadline - 0.002
            && minInterval >= trailingEmitMinInterval - 0.001
        {
            return
        }
        trailingEmitGeneration &+= 1
        let gen = trailingEmitGeneration
        trailingEmitWorkItem?.cancel()
        trailingEmitDeadline = targetDeadline
        trailingEmitMinInterval = minInterval

        let now = ProcessInfo.processInfo.systemUptime
        let delay = max(0.001, targetDeadline - now)
        let work = DispatchWorkItem { [weak self, weak stream] in
            guard let self, let stream, self.trailingEmitGeneration == gen else { return }
            self.trailingEmitWorkItem = nil
            self.trailingEmitDeadline = 0
            self.trailingEmitMinInterval = Self.minFrameIntervalSeconds
            guard !self.isEmissionSuppressed else { return }
            guard let sample = self.latestRetainedSampleSnapshot() else { return }

            let fireNow = ProcessInfo.processInfo.systemUptime
            let claim: (
                shouldEmit: Bool,
                frameID: UInt64,
                displayID: CGDirectDisplayID,
                captureRegion: [Double]?,
                rescheduleDeadline: TimeInterval?,
                rescheduleMinInterval: TimeInterval
            ) = self.stateQueue.sync {
                guard self.isRunning,
                      self.stream === stream,
                      self.lifecycleGeneration == lifeGen,
                      sample.displayID == self.activeDisplayID,
                      sample.privateRegion == self.activePrivateRegion,
                      sample.sequence > self.lastEmittedSequence
                else {
                    return (false, 0, self.activeDisplayID, nil, nil, minInterval)
                }
                let inBurst = self.isInBurstLocked(now: fireNow)
                let effectiveMinInterval = inBurst ? Self.burstMinFrameIntervalSeconds : minInterval
                let elapsed = fireNow - self.lastEmittedTime
                if elapsed < effectiveMinInterval - 0.001 {
                    return (
                        false,
                        0,
                        self.activeDisplayID,
                        nil,
                        self.lastEmittedTime + effectiveMinInterval,
                        effectiveMinInterval
                    )
                }
                let id = self.nextFrameID
                self.nextFrameID += 1
                self.lastEmittedTime = fireNow
                self.lastEmittedSequence = sample.sequence
                let holdback = inBurst
                    ? Self.burstImmediateHoldbackSeconds
                    : Self.normalImmediateHoldbackSeconds
                if self.forceNextFrame,
                   !(self.forceRequestedAt > 0 && (fireNow - self.forceRequestedAt) < holdback)
                {
                    self.forceNextFrame = false
                    self.forceRequestedAt = 0
                    self.immediateFallbackWorkItem?.cancel()
                    self.immediateFallbackWorkItem = nil
                }
                let regionArr = self.activePrivateRegion.flatMap { DisplayGeometry.rectToRegionArray($0.unionRect) }
                return (true, id, self.activeDisplayID, regionArr, nil, effectiveMinInterval)
            }

            if let rescheduleDeadline = claim.rescheduleDeadline {
                self.scheduleTrailingEmitLocked(
                    stream: stream,
                    lifeGen: lifeGen,
                    targetDeadline: rescheduleDeadline,
                    minInterval: claim.rescheduleMinInterval
                )
                return
            }
            guard claim.shouldEmit, !self.isEmissionSuppressed else { return }

            var changedRect: [Double]?
            var quadrantHashes: [UInt64]?
            if let pb = sample.pixelBuffer,
               Self.sampleLumaGrid(from: pb, into: &self.scratchLumaGrid)
            {
                let diff = Self.diffLumaGrids(
                    previous: self.lastEmittedLumaGrid,
                    current: self.scratchLumaGrid,
                    cellThreshold: Self.lumaCellDiffThreshold
                )
                changedRect = diff.changedRect
                self.lastEmittedLumaGrid = self.scratchLumaGrid
                quadrantHashes = Self.computeQuadrantDiffHashes(fromLumaGrid: self.scratchLumaGrid)
            }

            let materialized: CGImage?
            if let existingImg = sample.cgImage {
                materialized = existingImg
            } else if let pb = sample.pixelBuffer {
                materialized = self.materializeCGImage(from: pb, privateRegion: sample.privateRegion)
                if let materialized {
                    self.attachMaterializedImageIfMatching(sequence: sample.sequence, image: materialized)
                }
            } else {
                materialized = nil
            }
            guard let cgImage = materialized else { return }

            if let hashes = quadrantHashes {
                self.markQuadrantsEmittedLocked(hashes: hashes)
            } else {
                self.markQuadrantsEmittedLocked(hashes: Self.computeQuadrantDiffHashes(cgImage))
            }
            let dHash = Self.computeFrameDiffHash(cgImage)
            if let dHash {
                self.stateQueue.async {
                    self.lastEmittedDHash = dHash
                }
            }
            guard let encoded = self.encodeAdaptiveJpeg(cgImage, maxBytes: self.effectiveMaxJpegBytes) else {
                return
            }
            guard !self.isEmissionSuppressed else { return }
            let frame = CapturedFrame(
                frameId: claim.frameID,
                displayId: claim.displayID,
                width: encoded.width,
                height: encoded.height,
                timestampMs: Int64(Date().timeIntervalSince1970 * 1000),
                jpegData: encoded.data,
                displayTimeMs: sample.displayTimeMs,
                changedRect: changedRect,
                captureRegion: claim.captureRegion,
                diffHash: dHash
            )
            self.onFrameCaptured?(frame)
        }
        trailingEmitWorkItem = work
        sampleQueue.asyncAfter(deadline: .now() + delay, execute: work)
    }

    private func materializeCGImage(
        from pixelBuffer: CVPixelBuffer,
        privateRegion: PrivateAppRegion?
    ) -> CGImage? {
        if let region = privateRegion, !region.windowRects.isEmpty {
            if let masked = Self.compositePrivateWindowsOverBlack(
                pixelBuffer: pixelBuffer,
                region: region,
                ciContext: ciContext
            ) {
                return masked
            }
        }
        return Self.makeCGImage(from: pixelBuffer)
    }

    /// Composites only the target app's layer-0 window rects over solid black using `CIImage`
    /// and a non-caching `CIContext` so non-target gaps in a multi-window union rect never leak.
    static func compositePrivateWindowsOverBlack(
        pixelBuffer: CVPixelBuffer,
        region: PrivateAppRegion,
        ciContext: CIContext
    ) -> CGImage? {
        let union = region.unionRect
        guard union.width > 0, union.height > 0, !region.windowRects.isEmpty else {
            return makeCGImage(from: pixelBuffer)
        }
        let source = CIImage(cvPixelBuffer: pixelBuffer)
        let extent = source.extent
        guard extent.width > 0, extent.height > 0 else { return nil }

        // Fast path: single window fills the entire union rect cleanly.
        if region.windowRects.count == 1 {
            let w = region.windowRects[0]
            if abs(w.minX - union.minX) < 0.5 && abs(w.minY - union.minY) < 0.5
                && abs(w.width - union.width) < 0.5 && abs(w.height - union.height) < 0.5
            {
                return ciContext.createCGImage(source, from: extent)
            }
        }

        var composited = CIImage(color: .black).cropped(to: extent)
        let imgW = extent.width
        let imgH = extent.height
        for winRect in region.windowRects {
            let relX = (winRect.minX - union.minX) / union.width
            let relYTop = (winRect.minY - union.minY) / union.height
            let relW = winRect.width / union.width
            let relH = winRect.height / union.height
            let px = relX * imgW
            let pw = relW * imgW
            let ph = relH * imgH
            // Convert top-left CoreGraphics rect into bottom-left CIImage pixel coordinates.
            let py = imgH - (relYTop + relH) * imgH
            let ciRect = CGRect(x: px, y: py, width: pw, height: ph).intersection(extent)
            guard !ciRect.isNull, ciRect.width >= 1, ciRect.height >= 1 else { continue }
            composited = source.cropped(to: ciRect).composited(over: composited)
        }
        return ciContext.createCGImage(composited, from: extent)
    }

    /// Zero-copy `CVPixelBuffer` 256x160 luma sampler (locks read-only, samples directly from
    /// `CVPixelBufferGetBaseAddress`, zero `Data` copy and zero `CGImage` allocation).
    static func sampleLumaGrid(
        from pixelBuffer: CVPixelBuffer,
        into grid: inout [UInt8]
    ) -> Bool {
        let gridW = lumaGridWidth
        let gridH = lumaGridHeight
        let expectedCount = gridW * gridH
        if grid.count != expectedCount {
            grid = [UInt8](repeating: 0, count: expectedCount)
        }

        guard CVPixelBufferLockBaseAddress(pixelBuffer, .readOnly) == kCVReturnSuccess else {
            return false
        }
        defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, .readOnly) }

        guard let baseAddress = CVPixelBufferGetBaseAddress(pixelBuffer) else { return false }
        let width = CVPixelBufferGetWidth(pixelBuffer)
        let height = CVPixelBufferGetHeight(pixelBuffer)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(pixelBuffer)
        guard width > 0, height > 0, bytesPerRow >= width * 4 else { return false }

        let pixelFormat = CVPixelBufferGetPixelFormatType(pixelBuffer)
        let src = baseAddress.assumingMemoryBound(to: UInt8.self)

        // Precompute integer byte offsets per column to keep the inner loop branch-free.
        let rOff: Int
        let gOff: Int
        let bOff: Int
        switch pixelFormat {
        case kCVPixelFormatType_32RGBA:
            rOff = 0; gOff = 1; bOff = 2
        case kCVPixelFormatType_32ARGB:
            rOff = 1; gOff = 2; bOff = 3
        default:
            // kCVPixelFormatType_32BGRA (default SCStreamConfiguration format)
            bOff = 0; gOff = 1; rOff = 2
        }

        grid.withUnsafeMutableBufferPointer { (dst: inout UnsafeMutableBufferPointer<UInt8>) -> Void in
            guard let dstBase = dst.baseAddress else { return }
            for gy in 0..<gridH {
                let py = min(height - 1, (gy * height + height / 2) / gridH)
                let rowPtr = src.advanced(by: py * bytesPerRow)
                let dstRowOffset = gy * gridW
                for gx in 0..<gridW {
                    let px = min(width - 1, (gx * width + width / 2) / gridW)
                    let pxOff = px * 4
                    let r = Int(rowPtr[pxOff + rOff])
                    let g = Int(rowPtr[pxOff + gOff])
                    let b = Int(rowPtr[pxOff + bOff])
                    // Fast integer BT.601 luma approximation: (77*R + 150*G + 29*B) >> 8.
                    let rTerm: Int = 77 * r
                    let gTerm: Int = 150 * g
                    let bTerm: Int = 29 * b
                    dstBase[dstRowOffset + gx] = UInt8((rTerm + gTerm + bTerm) >> 8)
                }
            }
        }
        return true
    }

    /// Convenience allocating variant of `sampleLumaGrid(from:into:)` for tests and callers.
    static func sampleLumaGrid(from pixelBuffer: CVPixelBuffer) -> [UInt8]? {
        var grid = [UInt8](repeating: 0, count: lumaGridWidth * lumaGridHeight)
        guard sampleLumaGrid(from: pixelBuffer, into: &grid) else { return nil }
        return grid
    }

    /// Diffs two 256x160 luma grids and computes the tight normalized `changed_rect` (`[x, y, w, h]` in `0...1`)
    /// plus per-quadrant changed cell counts.
    static func diffLumaGrids(
        previous: [UInt8],
        current: [UInt8],
        cellThreshold: Int = lumaCellDiffThreshold
    ) -> LumaDiffResult {
        let gridW = lumaGridWidth
        let gridH = lumaGridHeight
        let expected = gridW * gridH
        guard current.count == expected else {
            return LumaDiffResult(changedCells: 0, changedRect: nil, quadrantChangedCounts: [0, 0, 0, 0])
        }
        guard previous.count == expected else {
            return LumaDiffResult(
                changedCells: expected,
                changedRect: [0.0, 0.0, 1.0, 1.0],
                quadrantChangedCounts: [expected / 4, expected / 4, expected / 4, expected / 4]
            )
        }

        var changedCells = 0
        var minX = gridW
        var maxX = -1
        var minY = gridH
        var maxY = -1
        var q0 = 0, q1 = 0, q2 = 0, q3 = 0
        let halfW = gridW / 2
        let halfH = gridH / 2
        let thresh = max(1, cellThreshold)

        previous.withUnsafeBufferPointer { prevBuf in
            current.withUnsafeBufferPointer { currBuf in
                guard let prevBase = prevBuf.baseAddress, let currBase = currBuf.baseAddress else { return }
                for gy in 0..<gridH {
                    let rowOff = gy * gridW
                    let bottomHalf = gy >= halfH
                    for gx in 0..<gridW {
                        let idx = rowOff + gx
                        let delta = Int(currBase[idx]) - Int(prevBase[idx])
                        if delta >= thresh || delta <= -thresh {
                            changedCells += 1
                            if gx < minX { minX = gx }
                            if gx > maxX { maxX = gx }
                            if gy < minY { minY = gy }
                            if gy > maxY { maxY = gy }
                            if bottomHalf {
                                if gx >= halfW { q3 += 1 } else { q2 += 1 }
                            } else {
                                if gx >= halfW { q1 += 1 } else { q0 += 1 }
                            }
                        }
                    }
                }
            }
        }

        guard changedCells > 0, maxX >= minX, maxY >= minY else {
            return LumaDiffResult(changedCells: 0, changedRect: nil, quadrantChangedCounts: [0, 0, 0, 0])
        }

        func round4(_ v: Double) -> Double {
            (min(max(v, 0.0), 1.0) * 10_000.0).rounded() / 10_000.0
        }
        let rx = round4(Double(minX) / Double(gridW))
        let ry = round4(Double(minY) / Double(gridH))
        let rw = round4(Double(maxX - minX + 1) / Double(gridW))
        let rh = round4(Double(maxY - minY + 1) / Double(gridH))
        return LumaDiffResult(
            changedCells: changedCells,
            changedRect: [rx, ry, rw, rh],
            quadrantChangedCounts: [q0, q1, q2, q3]
        )
    }

    /// Computes four 64-bit dHashes (2x2 quadrants) directly from a 256x160 luma grid
    /// with zero `CGImage` or `CGContext` allocation.
    static func computeQuadrantDiffHashes(fromLumaGrid grid: [UInt8]) -> [UInt64] {
        let gridW = lumaGridWidth
        let gridH = lumaGridHeight
        guard grid.count == gridW * gridH else { return [0, 0, 0, 0] }

        var hashes: [UInt64] = [0, 0, 0, 0]
        let sampleW = 18
        let sampleH = 16
        for qy in 0..<2 {
            let rowStart = qy * 8
            for qx in 0..<2 {
                let colStart = qx * 9
                var hash: UInt64 = 0
                var bitIndex: UInt64 = 0
                for r in 0..<8 {
                    let sy = min(gridH - 1, ((rowStart + r) * gridH + gridH / 2) / sampleH)
                    let rowOff = sy * gridW
                    for c in 0..<8 {
                        let sx0 = min(gridW - 1, ((colStart + c) * gridW + gridW / 2) / sampleW)
                        let sx1 = min(gridW - 1, ((colStart + c + 1) * gridW + gridW / 2) / sampleW)
                        if grid[rowOff + sx0] > grid[rowOff + sx1] {
                            hash |= (1 << bitIndex)
                        }
                        bitIndex += 1
                    }
                }
                hashes[qy * 2 + qx] = hash
            }
        }
        return hashes
    }

    // MARK: - 2x2 Quadrant Perceptual Delta & Visual Settle (sampleQueue-isolated)

    private func resetQuadrantStateLocked() {
        quadrantSettleGeneration &+= 1
        quadrantSettleWorkItem?.cancel()
        quadrantSettleWorkItem = nil
        lastQuadrantSampleTime = 0
        lastEmittedLumaGrid.removeAll(keepingCapacity: true)
        quadrantStates = Array(repeating: QuadrantState(), count: 4)
    }

    private func evaluateQuadrantDeltaLocked(
        hashes: [UInt64],
        now: TimeInterval
    ) -> (settledNow: Bool, needsSettleTimer: Bool, nonChurningChanged: Bool) {
        var settledNow = false
        var needsSettleTimer = false
        var nonChurningChanged = false

        for q in 0..<4 {
            let cur = hashes[q]
            var st = quadrantStates[q]
            guard let prev = st.lastHash else {
                st.lastHash = cur
                st.lastEmittedHash = cur
                st.churnWindowStart = now
                quadrantStates[q] = st
                continue
            }

            let sampleDiff = Self.hammingDistance(prev, cur)
            if (now - st.churnWindowStart) > Self.quadrantChurnWindowSeconds {
                st.churnWindowStart = now
                st.churnChangeCount = 0
                st.isChurning = false
            }
            if sampleDiff >= 2 {
                st.churnChangeCount += 1
                if st.churnChangeCount >= Self.quadrantChurnChangeThreshold {
                    st.isChurning = true
                }
            }

            if st.isChurning {
                st.dirtySince = nil
                st.stableSince = nil
            } else {
                let emittedDiff = st.lastEmittedHash.map { Self.hammingDistance($0, cur) } ?? 0
                if emittedDiff >= Self.quadrantShiftHammingThreshold {
                    nonChurningChanged = true
                    if st.dirtySince == nil {
                        st.dirtySince = now
                    }
                    if sampleDiff <= Self.quadrantStableHammingThreshold {
                        if st.stableSince == nil {
                            st.stableSince = now
                        }
                        if let stableSince = st.stableSince,
                           (now - stableSince) >= Self.quadrantSettleDurationSeconds
                        {
                            settledNow = true
                        } else {
                            needsSettleTimer = true
                        }
                    } else {
                        st.stableSince = nil
                        needsSettleTimer = true
                    }
                } else {
                    st.dirtySince = nil
                    st.stableSince = nil
                }
            }

            st.lastHash = cur
            quadrantStates[q] = st
        }

        return (settledNow, needsSettleTimer, nonChurningChanged)
    }

    private func markQuadrantsEmittedLocked(hashes: [UInt64]) {
        quadrantSettleGeneration &+= 1
        quadrantSettleWorkItem?.cancel()
        quadrantSettleWorkItem = nil
        for q in 0..<4 {
            quadrantStates[q].lastEmittedHash = hashes[q]
            quadrantStates[q].dirtySince = nil
            quadrantStates[q].stableSince = nil
        }
    }

    private func scheduleQuadrantSettleTimerLocked(stream: SCStream) {
        quadrantSettleGeneration &+= 1
        let gen = quadrantSettleGeneration
        quadrantSettleWorkItem?.cancel()
        let work = DispatchWorkItem { [weak self, weak stream] in
            guard let self, let stream, self.quadrantSettleGeneration == gen else { return }
            self.quadrantSettleWorkItem = nil
            guard !self.isEmissionSuppressed else { return }
            let hasDirty = self.quadrantStates.contains { !$0.isChurning && $0.dirtySince != nil }
            guard hasDirty else { return }

            let now = ProcessInfo.processInfo.systemUptime
            guard let retained = self.latestRetainedSampleSnapshot() else { return }
            let snapshot: (sample: RetainedSample, frameID: UInt64, displayID: CGDirectDisplayID, captureRegion: [Double]?)? = self.stateQueue.sync {
                guard self.isRunning,
                      self.stream === stream,
                      retained.displayID == self.activeDisplayID,
                      retained.privateRegion == self.activePrivateRegion
                else {
                    return nil
                }
                let id = self.nextFrameID
                self.nextFrameID += 1
                self.lastEmittedTime = now
                if retained.sequence > self.lastEmittedSequence {
                    self.lastEmittedSequence = retained.sequence
                }
                let regionArr = self.activePrivateRegion.flatMap { DisplayGeometry.rectToRegionArray($0.unionRect) }
                return (retained, id, self.activeDisplayID, regionArr)
            }
            guard let snapshot, !self.isEmissionSuppressed else { return }

            var changedRect: [Double]?
            if let pb = snapshot.sample.pixelBuffer,
               Self.sampleLumaGrid(from: pb, into: &self.scratchLumaGrid)
            {
                let diff = Self.diffLumaGrids(
                    previous: self.lastEmittedLumaGrid,
                    current: self.scratchLumaGrid,
                    cellThreshold: Self.lumaCellDiffThreshold
                )
                changedRect = diff.changedRect
                self.lastEmittedLumaGrid = self.scratchLumaGrid
            }
            let materialized: CGImage?
            if let existingImg = snapshot.sample.cgImage {
                materialized = existingImg
            } else if let pb = snapshot.sample.pixelBuffer {
                materialized = self.materializeCGImage(from: pb, privateRegion: snapshot.sample.privateRegion)
                if let materialized {
                    self.attachMaterializedImageIfMatching(sequence: snapshot.sample.sequence, image: materialized)
                }
            } else {
                materialized = nil
            }
            guard let cgImage = materialized else { return }

            self.cancelTrailingEmitLocked()
            let hashes = Self.computeQuadrantDiffHashes(cgImage)
            self.markQuadrantsEmittedLocked(hashes: hashes)
            let dHash = Self.computeFrameDiffHash(cgImage)
            if let dHash {
                self.stateQueue.async {
                    self.lastEmittedDHash = dHash
                }
            }
            guard let encoded = self.encodeAdaptiveJpeg(cgImage, maxBytes: self.effectiveMaxJpegBytes) else {
                return
            }
            guard !self.isEmissionSuppressed else { return }
            let frame = CapturedFrame(
                frameId: snapshot.frameID,
                displayId: snapshot.displayID,
                width: encoded.width,
                height: encoded.height,
                timestampMs: Int64(Date().timeIntervalSince1970 * 1000),
                jpegData: encoded.data,
                displayTimeMs: snapshot.sample.displayTimeMs,
                changedRect: changedRect,
                captureRegion: snapshot.captureRegion,
                diffHash: dHash
            )
            self.onFrameCaptured?(frame)
        }
        quadrantSettleWorkItem = work
        sampleQueue.asyncAfter(deadline: .now() + Self.quadrantSettleDurationSeconds, execute: work)
    }

    /// Computes four 64-bit dHashes (2x2 quadrants) in a single 18x16 grayscale draw (<0.3 ms).
    static func computeQuadrantDiffHashes(_ image: CGImage) -> [UInt64] {
        let width = 18
        let height = 16
        var pixels = [UInt8](repeating: 0, count: width * height)
        let colorSpace = CGColorSpaceCreateDeviceGray()
        guard let ctx = CGContext(
            data: &pixels,
            width: width,
            height: height,
            bitsPerComponent: 8,
            bytesPerRow: width,
            space: colorSpace,
            bitmapInfo: CGImageAlphaInfo.none.rawValue
        ) else {
            return [0, 0, 0, 0]
        }
        ctx.interpolationQuality = .low
        ctx.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))

        var hashes: [UInt64] = [0, 0, 0, 0]
        for qy in 0..<2 {
            let rowStart = qy * 8
            for qx in 0..<2 {
                let colStart = qx * 9
                var hash: UInt64 = 0
                var bitIndex: UInt64 = 0
                for r in 0..<8 {
                    let rowOff = (rowStart + r) * width + colStart
                    for c in 0..<8 {
                        if pixels[rowOff + c] > pixels[rowOff + c + 1] {
                            hash |= (1 << bitIndex)
                        }
                        bitIndex += 1
                    }
                }
                hashes[qy * 2 + qx] = hash
            }
        }
        return hashes
    }

    // MARK: - SCStreamDelegate

    func stream(_ stream: SCStream, didStopWithError error: Error) {
        let userStopped = Self.isUserStoppedError(error)
        let wasActive: Bool = stateQueue.sync {
            guard self.stream === stream else { return false }
            if userStopped {
                self.stoppedByUser = true
            }
            self.immediateFallbackWorkItem?.cancel()
            self.immediateFallbackWorkItem = nil
            self.stream = nil
            self.cachedCaptureTarget = nil
            self.activePrivateRegion = nil
            self.activeDisplayWidth = 0
            self.activeDisplayHeight = 0
            self.appliedStreamFps = 0
            self.streamFpsUpdateGeneration &+= 1
            self.streamFpsUpdateTask = nil
            self.streamFpsRetryWorkItem?.cancel()
            self.streamFpsRetryWorkItem = nil
            self.streamFpsRetryCount = 0
            self.burstExpiryWorkItem?.cancel()
            self.burstExpiryWorkItem = nil
            self.burstExpiryDeadline = 0
            self.clearLatestCGImageLocked()
            self.lastEmittedSequence = 0
            self.stopPrivateRegionTimerLocked()
            self.isRunning = false
            return true
        }
        if wasActive {
            cancelAllPostPhashWaiters()
            sampleQueue.async { [weak self] in
                self?.cancelTrailingEmitLocked()
                self?.lastEncodedQualityIndex = nil
                self?.lockedQualityIndex = nil
            }
            onStreamStopped?(error)
        }
    }

    // MARK: - Image & Hashing Helpers

    static func scaledDimensions(width: Int, height: Int, maxWidth: Int) -> (Int, Int) {
        guard width > 0, height > 0 else { return (maxWidth, maxWidth * 9 / 16) }
        if width <= maxWidth {
            return (width & ~1, max(2, height & ~1))
        }
        let scale = Double(maxWidth) / Double(width)
        let scaledW = max(2, maxWidth & ~1)
        let scaledH = max(2, Int((Double(height) * scale).rounded()) & ~1)
        return (scaledW, scaledH)
    }

    static func makeCGImage(from pixelBuffer: CVPixelBuffer) -> CGImage? {
        guard CVPixelBufferLockBaseAddress(pixelBuffer, .readOnly) == kCVReturnSuccess else {
            return nil
        }
        defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, .readOnly) }

        guard let baseAddress = CVPixelBufferGetBaseAddress(pixelBuffer) else { return nil }
        let width = CVPixelBufferGetWidth(pixelBuffer)
        let height = CVPixelBufferGetHeight(pixelBuffer)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(pixelBuffer)
        let totalBytes = bytesPerRow * height
        guard width > 0, height > 0, totalBytes > 0 else { return nil }

        let copiedData = Data(bytes: baseAddress, count: totalBytes)
        guard let provider = CGDataProvider(data: copiedData as CFData) else { return nil }
        let bitmapInfo = CGBitmapInfo(
            rawValue: CGBitmapInfo.byteOrder32Little.rawValue | CGImageAlphaInfo.premultipliedFirst.rawValue
        )
        return CGImage(
            width: width,
            height: height,
            bitsPerComponent: 8,
            bitsPerPixel: 32,
            bytesPerRow: bytesPerRow,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: bitmapInfo,
            provider: provider,
            decode: nil,
            shouldInterpolate: true,
            intent: .defaultIntent
        )
    }

    /// Computes the 64-bit 9x8 grayscale full-frame diff hash matching Go's
    /// `vision.FrameDiffHashFromImage` bit-for-bit directly from a `CVPixelBuffer`.
    static func computeFrameDiffHash(from pixelBuffer: CVPixelBuffer) -> UInt64? {
        guard CVPixelBufferLockBaseAddress(pixelBuffer, .readOnly) == kCVReturnSuccess else {
            return nil
        }
        defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, .readOnly) }

        guard let baseAddress = CVPixelBufferGetBaseAddress(pixelBuffer) else { return nil }
        let width = CVPixelBufferGetWidth(pixelBuffer)
        let height = CVPixelBufferGetHeight(pixelBuffer)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(pixelBuffer)
        guard width > 0, height > 0, bytesPerRow >= width * 4 else { return nil }

        let pixelFormat = CVPixelBufferGetPixelFormatType(pixelBuffer)
        let rOff: Int
        let gOff: Int
        let bOff: Int
        switch pixelFormat {
        case kCVPixelFormatType_32RGBA:
            rOff = 0; gOff = 1; bOff = 2
        case kCVPixelFormatType_32ARGB:
            rOff = 1; gOff = 2; bOff = 3
        default:
            // kCVPixelFormatType_32BGRA (default SCStreamConfiguration format)
            bOff = 0; gOff = 1; rOff = 2
        }

        let src = baseAddress.assumingMemoryBound(to: UInt8.self)
        return computeFrameDiffHashRGBX(
            base: src,
            width: width,
            height: height,
            bytesPerRow: bytesPerRow,
            rOff: rOff,
            gOff: gOff,
            bOff: bOff
        )
    }

    private static func computeFrameDiffHashRGBX(
        base: UnsafePointer<UInt8>,
        width: Int,
        height: Int,
        bytesPerRow: Int,
        rOff: Int,
        gOff: Int,
        bOff: Int
    ) -> UInt64 {
        let maxX = width - 1
        let maxY = height - 1
        var xs = [Int](repeating: 0, count: 9)
        for c in 0..<9 {
            xs[c] = min(maxX, ((2 * c + 1) * width) / 18)
        }
        var ys = [Int](repeating: 0, count: 8)
        for r in 0..<8 {
            ys[r] = min(maxY, ((2 * r + 1) * height) / 16)
        }

        @inline(__always)
        func sampleY(row: UnsafePointer<UInt8>, x: Int) -> UInt8 {
            let off = x * 4
            return rgbToYCbCr(row[off + rOff], row[off + gOff], row[off + bOff]).y
        }

        var hash: UInt64 = 0
        var bit: UInt64 = 0
        for r in 0..<8 {
            let row = base.advanced(by: ys[r] * bytesPerRow)
            var prev = sampleY(row: row, x: xs[0])
            for c in 1..<9 {
                let curr = sampleY(row: row, x: xs[c])
                if prev > curr {
                    hash |= (1 << bit)
                }
                prev = curr
                bit += 1
            }
        }
        return hash
    }

    /// Computes the 64-bit 9x8 grayscale full-frame diff hash matching Go's
    /// `vision.FrameDiffHashFromImage` point-sampling grid.
    /// Returns `nil` if the `CGImage` does not use a supported 32-bit RGBX layout
    /// so the caller falls back to `0x02` and lets the server hash the decoded JPEG.
    static func computeFrameDiffHash(_ image: CGImage) -> UInt64? {
        let imgW = image.width
        let imgH = image.height
        guard imgW > 0, imgH > 0 else { return nil }

        guard image.bitsPerPixel == 32,
              image.bitsPerComponent == 8,
              image.bytesPerRow >= imgW * 4,
              image.colorSpace == nil || image.colorSpace?.model == .rgb
        else {
            return nil
        }

        let byteOrder = CGBitmapInfo(rawValue: image.bitmapInfo.rawValue & CGBitmapInfo.byteOrderMask.rawValue)
        let isLittle = (byteOrder == .byteOrder32Little)
        let isBigOrDefault = (byteOrder == .byteOrder32Big || byteOrder.rawValue == 0)

        var channels: (r: Int, g: Int, b: Int)?
        switch image.alphaInfo {
        case .noneSkipFirst, .first, .premultipliedFirst:
            if isLittle {
                channels = (r: 2, g: 1, b: 0)
            } else if isBigOrDefault {
                channels = (r: 1, g: 2, b: 3)
            }
        case .noneSkipLast, .last, .premultipliedLast:
            if isBigOrDefault {
                channels = (r: 0, g: 1, b: 2)
            } else if isLittle {
                channels = (r: 3, g: 2, b: 1)
            }
        default:
            break
        }

        guard let ch = channels,
              let cfData = image.dataProvider?.data,
              CFDataGetLength(cfData) >= (imgH - 1) * image.bytesPerRow + imgW * 4,
              let ptr = CFDataGetBytePtr(cfData)
        else {
            return nil
        }

        return withExtendedLifetime(cfData) {
            computeFrameDiffHashRGBX(
                base: ptr,
                width: imgW,
                height: imgH,
                bytesPerRow: image.bytesPerRow,
                rOff: ch.r,
                gOff: ch.g,
                bOff: ch.b
            )
        }
    }

    /// Computes the 64-bit luminance+chroma crop dHash matching Go's `vision.CropDHash` bit-for-bit:
    /// - bits  0..39 (40 bits): 9x5 horizontal luma gradient (`prev > curr`)
    /// - bits 40..47 ( 8 bits): 4x2 coarse luma (`Y > 128`)
    /// - bits 48..55 ( 8 bits): 4x2 coarse red-green chroma (`Cr > 128`)
    /// - bits 56..63 ( 8 bits): 4x2 coarse blue-yellow chroma (`Cb > 128`)
    static func computeDHash(_ image: CGImage) -> UInt64 {
        let width = image.width
        let height = image.height
        guard width > 0, height > 0 else { return 0 }

        let stride = width * 4
        var pixels = [UInt8](repeating: 0, count: height * stride)
        let colorSpace = CGColorSpaceCreateDeviceRGB()
        let bitmapInfo = CGImageAlphaInfo.noneSkipLast.rawValue | CGBitmapInfo.byteOrder32Big.rawValue
        guard let ctx = CGContext(
            data: &pixels,
            width: width,
            height: height,
            bitsPerComponent: 8,
            bytesPerRow: stride,
            space: colorSpace,
            bitmapInfo: bitmapInfo
        ) else {
            return 0
        }
        ctx.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))

        var hash: UInt64 = 0
        var bit: UInt64 = 0

        // Pass 1 (bits 0..39): 9x5 horizontal luminance gradient.
        for r in 0..<5 {
            let (y0, y1, stepY) = cellSpan(total: height, gridN: 5, idx: r)
            var prev: UInt8 = 0
            for c in 0..<9 {
                let (x0, x1, stepX) = cellSpan(total: width, gridN: 9, idx: c)
                var sumY: UInt64 = 0
                var count: UInt64 = 0
                var y = y0
                while y < y1 {
                    let rowOff = y * stride
                    var x = x0
                    while x < x1 {
                        let off = rowOff + x * 4
                        let (yv, _, _) = rgbToYCbCr(pixels[off], pixels[off + 1], pixels[off + 2])
                        sumY += UInt64(yv)
                        count += 1
                        x += stepX
                    }
                    y += stepY
                }
                let curr: UInt8
                if count == 0 {
                    let cy = min(max(y0, 0), height - 1)
                    let cx = min(max(x0, 0), width - 1)
                    let off = cy * stride + cx * 4
                    curr = rgbToYCbCr(pixels[off], pixels[off + 1], pixels[off + 2]).y
                } else {
                    curr = UInt8(sumY / count)
                }
                if c > 0 {
                    if prev > curr {
                        hash |= (1 << bit)
                    }
                    bit += 1
                }
                prev = curr
            }
        }

        // Pass 2 (bits 40..63): 4x2 coarse Y / Cr / Cb bits.
        var coarseIdx: UInt64 = 0
        for r in 0..<2 {
            let (y0, y1, stepY) = cellSpan(total: height, gridN: 2, idx: r)
            for c in 0..<4 {
                let (x0, x1, stepX) = cellSpan(total: width, gridN: 4, idx: c)
                var sumY: UInt64 = 0
                var sumCb: UInt64 = 0
                var sumCr: UInt64 = 0
                var count: UInt64 = 0
                var y = y0
                while y < y1 {
                    let rowOff = y * stride
                    var x = x0
                    while x < x1 {
                        let off = rowOff + x * 4
                        let (yv, cb, cr) = rgbToYCbCr(pixels[off], pixels[off + 1], pixels[off + 2])
                        sumY += UInt64(yv)
                        sumCb += UInt64(cb)
                        sumCr += UInt64(cr)
                        count += 1
                        x += stepX
                    }
                    y += stepY
                }
                let yv: UInt8
                let cb: UInt8
                let cr: UInt8
                if count == 0 {
                    let cy = min(max(y0, 0), height - 1)
                    let cx = min(max(x0, 0), width - 1)
                    let off = cy * stride + cx * 4
                    (yv, cb, cr) = rgbToYCbCr(pixels[off], pixels[off + 1], pixels[off + 2])
                } else {
                    yv = UInt8(sumY / count)
                    cb = UInt8(sumCb / count)
                    cr = UInt8(sumCr / count)
                }
                if yv > 128 {
                    hash |= (1 << (40 + coarseIdx))
                }
                if cr > 128 {
                    hash |= (1 << (48 + coarseIdx))
                }
                if cb > 128 {
                    hash |= (1 << (56 + coarseIdx))
                }
                coarseIdx += 1
            }
        }
        return hash
    }

    private static func cellSpan(total: Int, gridN: Int, idx: Int) -> (lo: Int, hi: Int, step: Int) {
        let lo = (idx * total) / gridN
        var hi = ((idx + 1) * total) / gridN
        if hi <= lo {
            hi = min(total, lo + 1)
        }
        let step = max(1, (hi - lo) / 4)
        return (lo, hi, step)
    }

    /// JFIF RGB -> YCbCr matching Go's `image/color.RGBToYCbCr` bit-for-bit.
    @inline(__always)
    private static func rgbToYCbCr(_ r: UInt8, _ g: UInt8, _ b: UInt8) -> (y: UInt8, cb: UInt8, cr: UInt8) {
        let r1 = Int32(r)
        let g1 = Int32(g)
        let b1 = Int32(b)
        let yy = (19595 &* r1 &+ 38470 &* g1 &+ 7471 &* b1 &+ (1 << 15)) >> 16
        let cbRaw = (-11056 &* r1 &- 21712 &* g1 &+ 32768 &* b1 &+ (257 << 15)) >> 16
        let crRaw = (32768 &* r1 &- 27440 &* g1 &- 5328 &* b1 &+ (257 << 15)) >> 16
        return (
            UInt8(min(max(yy, 0), 255)),
            UInt8(min(max(cbRaw, 0), 255)),
            UInt8(min(max(crRaw, 0), 255))
        )
    }

    static func formatDHashHex(_ hash: UInt64) -> String {
        String(format: "%016llx", hash)
    }

    static func parseDHashHex(_ hex: String) -> UInt64? {
        let cleaned = hex.trimmingCharacters(in: .whitespacesAndNewlines)
        guard cleaned.count == 16 else { return nil }
        return UInt64(cleaned, radix: 16)
    }

    static func hammingDistance(_ a: UInt64, _ b: UInt64) -> Int {
        (a ^ b).nonzeroBitCount
    }

    /// Must only be called on `sampleQueue` (owns `jpegQualityIndex` / `lockedQualityIndex`).
    private func encodeAdaptiveJpeg(
        _ image: CGImage,
        maxBytes: Int
    ) -> (data: Data, width: Int, height: Int)? {
        let qualityLocked = isActionQualityLocked
        let activeLockIdx: Int?
        let hardMax: Int?
        if qualityLocked {
            if lockedQualityIndex == nil {
                lockedQualityIndex = lastEncodedQualityIndex ?? jpegQualityIndex
            }
            activeLockIdx = lockedQualityIndex
            hardMax = isLoopbackServer ? Self.loopbackHardMaxJpegBytes : maxBytes
        } else {
            lockedQualityIndex = nil
            activeLockIdx = nil
            hardMax = nil
        }

        guard let result = Self.encodeJpegWithinBudgetAdaptive(
            image,
            maxBytes: maxBytes,
            startQualityIndex: jpegQualityIndex,
            lockedQualityIndex: activeLockIdx,
            hardMaxBytes: hardMax
        ) else {
            return nil
        }
        lastEncodedQualityIndex = result.usedQualityIndex
        if qualityLocked {
            lockedQualityIndex = result.usedQualityIndex
        }
        jpegQualityIndex = result.nextQualityIndex
        return (result.data, result.width, result.height)
    }

    static func encodeJpegWithinBudget(
        _ image: CGImage,
        maxBytes: Int
    ) -> (data: Data, width: Int, height: Int)? {
        guard let result = encodeJpegWithinBudgetAdaptive(
            image,
            maxBytes: maxBytes,
            startQualityIndex: 0
        ) else {
            return nil
        }
        return (result.data, result.width, result.height)
    }

    static func encodeJpegWithinBudgetAdaptive(
        _ image: CGImage,
        maxBytes: Int,
        startQualityIndex: Int,
        lockedQualityIndex: Int? = nil,
        hardMaxBytes: Int? = nil
    ) -> (data: Data, width: Int, height: Int, usedQualityIndex: Int, nextQualityIndex: Int)? {
        if let lockedIdx = lockedQualityIndex {
            let clampedLocked = min(max(lockedIdx, 0), jpegQualities.count - 1)
            let cap = max(maxBytes, hardMaxBytes ?? maxBytes)
            if let data = encodeJpeg(image, quality: jpegQualities[clampedLocked]), data.count <= cap {
                return (data, image.width, image.height, clampedLocked, clampedLocked)
            }
        }

        let clampedStart = min(max(lockedQualityIndex ?? startQualityIndex, 0), jpegQualities.count - 1)
        let stepUpThreshold = (maxBytes * 55) / 100
        let allowStepUp = (lockedQualityIndex == nil)

        for idx in clampedStart..<jpegQualities.count {
            let quality = jpegQualities[idx]
            if let data = encodeJpeg(image, quality: quality), data.count <= maxBytes {
                let nextIdx = (allowStepUp && idx == clampedStart && idx > 0 && data.count < stepUpThreshold)
                    ? (idx - 1)
                    : idx
                return (data, image.width, image.height, idx, nextIdx)
            }
        }
        let lowestIndex = jpegQualities.count - 1
        // Fallback: downscale to 75% width if image is unusually dense.
        let smallerW = max(320, (image.width * 3 / 4) & ~1)
        let smallerH = max(180, (image.height * 3 / 4) & ~1)
        guard let downscaled = resizeCGImage(image, width: smallerW, height: smallerH) else {
            guard let fallback = encodeJpeg(image, quality: 0.22) else { return nil }
            return (fallback, image.width, image.height, lowestIndex, lowestIndex)
        }
        guard let data = encodeJpeg(downscaled, quality: 0.32) ?? encodeJpeg(downscaled, quality: 0.20) else {
            return nil
        }
        return (data, downscaled.width, downscaled.height, lowestIndex, lowestIndex)
    }

    private static func encodeJpeg(_ image: CGImage, quality: CGFloat) -> Data? {
        guard let mutableData = CFDataCreateMutable(nil, 0),
              let destination = CGImageDestinationCreateWithData(
                mutableData,
                UTType.jpeg.identifier as CFString,
                1,
                nil
              )
        else {
            return nil
        }
        let options: [CFString: Any] = [
            kCGImageDestinationLossyCompressionQuality: quality
        ]
        CGImageDestinationAddImage(destination, image, options as CFDictionary)
        guard CGImageDestinationFinalize(destination) else { return nil }
        return mutableData as Data
    }

    private static func resizeCGImage(_ image: CGImage, width: Int, height: Int) -> CGImage? {
        guard let ctx = CGContext(
            data: nil,
            width: width,
            height: height,
            bitsPerComponent: 8,
            bytesPerRow: 0,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else {
            return nil
        }
        ctx.interpolationQuality = .medium
        ctx.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))
        return ctx.makeImage()
    }

    static func encodePng(_ image: CGImage) -> Data? {
        guard let mutableData = CFDataCreateMutable(nil, 0),
              let destination = CGImageDestinationCreateWithData(
                mutableData,
                UTType.png.identifier as CFString,
                1,
                nil
              )
        else {
            return nil
        }
        CGImageDestinationAddImage(destination, image, nil)
        guard CGImageDestinationFinalize(destination) else { return nil }
        return mutableData as Data
    }

    /// Crops `image` using normalized coordinates (0..`scale`, default 0..1000).
    static func cropNormalized(
        _ image: CGImage,
        x: Double,
        y: Double,
        width: Double,
        height: Double,
        scale: Double = 1000.0
    ) -> CGImage {
        let denom = scale > 0 ? scale : 1000.0
        let nx = min(max(x / denom, 0.0), 1.0)
        let ny = min(max(y / denom, 0.0), 1.0)
        let nw = min(max(width / denom, 0.0), 1.0 - nx)
        let nh = min(max(height / denom, 0.0), 1.0 - ny)
        guard nw > 0.001, nh > 0.001 else { return image }

        let imgW = Double(image.width)
        let imgH = Double(image.height)
        let px = min(max(Int((nx * imgW).rounded(.down)), 0), max(0, image.width - 1))
        let py = min(max(Int((ny * imgH).rounded(.down)), 0), max(0, image.height - 1))
        let pw = min(max(1, Int((nw * imgW).rounded())), image.width - px)
        let ph = min(max(1, Int((nh * imgH).rounded())), image.height - py)

        let cropRect = CGRect(x: px, y: py, width: pw, height: ph)
        return image.cropping(to: cropRect) ?? image
    }

    /// Encodes a sequence of `CGImage` frames into an H.264 MP4 file at `fps`.
    static func writeMP4(frames: [CGImage], fps: Int32, to outputURL: URL) async throws {
        guard let first = frames.first else {
            throw ScreenCaptureError.clipWriteFailed("no frames captured")
        }
        let width = max(2, first.width & ~1)
        let height = max(2, first.height & ~1)
        let safeFps = max(1, fps)

        if FileManager.default.fileExists(atPath: outputURL.path) {
            try? FileManager.default.removeItem(at: outputURL)
        }

        var completedSuccessfully = false
        defer {
            if !completedSuccessfully {
                try? FileManager.default.removeItem(at: outputURL)
            }
        }

        let writer = try AVAssetWriter(outputURL: outputURL, fileType: .mp4)
        let videoSettings: [String: Any] = [
            AVVideoCodecKey: AVVideoCodecType.h264,
            AVVideoWidthKey: width,
            AVVideoHeightKey: height,
        ]
        let input = AVAssetWriterInput(mediaType: .video, outputSettings: videoSettings)
        input.expectsMediaDataInRealTime = false

        let pixelAttrs: [String: Any] = [
            kCVPixelBufferPixelFormatTypeKey as String: Int(kCVPixelFormatType_32BGRA),
            kCVPixelBufferWidthKey as String: width,
            kCVPixelBufferHeightKey as String: height,
            kCVPixelBufferCGImageCompatibilityKey as String: true,
            kCVPixelBufferCGBitmapContextCompatibilityKey as String: true,
        ]
        let adaptor = AVAssetWriterInputPixelBufferAdaptor(
            assetWriterInput: input,
            sourcePixelBufferAttributes: pixelAttrs
        )

        guard writer.canAdd(input) else {
            throw ScreenCaptureError.clipWriteFailed("AVAssetWriter cannot add video input")
        }
        writer.add(input)
        guard writer.startWriting() else {
            throw ScreenCaptureError.clipWriteFailed(writer.error?.localizedDescription ?? "startWriting failed")
        }
        writer.startSession(atSourceTime: .zero)

        let bitmapInfo = CGBitmapInfo(
            rawValue: CGBitmapInfo.byteOrder32Little.rawValue | CGImageAlphaInfo.premultipliedFirst.rawValue
        )
        let colorSpace = CGColorSpaceCreateDeviceRGB()

        for (index, frame) in frames.enumerated() {
            var waitCount = 0
            while !input.isReadyForMoreMediaData && waitCount < 200 {
                try await Task.sleep(nanoseconds: 5_000_000)
                waitCount += 1
            }
            guard input.isReadyForMoreMediaData else {
                writer.cancelWriting()
                throw ScreenCaptureError.clipWriteFailed("AVAssetWriterInput timed out waiting for readiness")
            }

            var pixelBuffer: CVPixelBuffer?
            if let pool = adaptor.pixelBufferPool {
                CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, pool, &pixelBuffer)
            }
            if pixelBuffer == nil {
                CVPixelBufferCreate(
                    kCFAllocatorDefault,
                    width,
                    height,
                    kCVPixelFormatType_32BGRA,
                    pixelAttrs as CFDictionary,
                    &pixelBuffer
                )
            }
            guard let pb = pixelBuffer else {
                writer.cancelWriting()
                throw ScreenCaptureError.clipWriteFailed("failed to allocate CVPixelBuffer")
            }

            CVPixelBufferLockBaseAddress(pb, [])
            if let base = CVPixelBufferGetBaseAddress(pb),
               let ctx = CGContext(
                data: base,
                width: width,
                height: height,
                bitsPerComponent: 8,
                bytesPerRow: CVPixelBufferGetBytesPerRow(pb),
                space: colorSpace,
                bitmapInfo: bitmapInfo.rawValue
               )
            {
                ctx.interpolationQuality = .medium
                ctx.draw(frame, in: CGRect(x: 0, y: 0, width: width, height: height))
            }
            CVPixelBufferUnlockBaseAddress(pb, [])

            let pts = CMTime(value: CMTimeValue(index), timescale: safeFps)
            if !adaptor.append(pb, withPresentationTime: pts) {
                writer.cancelWriting()
                throw ScreenCaptureError.clipWriteFailed(writer.error?.localizedDescription ?? "append frame failed")
            }
        }

        input.markAsFinished()
        await writer.finishWriting()
        guard writer.status == .completed else {
            throw ScreenCaptureError.clipWriteFailed(writer.error?.localizedDescription ?? "finishWriting failed")
        }
        completedSuccessfully = true
    }

    /// Fallback animated PNG writer if H.264 MP4 export is unavailable.
    static func writeAnimatedPng(frames: [CGImage], fps: Int32, to outputURL: URL) throws {
        guard !frames.isEmpty else {
            throw ScreenCaptureError.clipWriteFailed("no frames captured")
        }
        let delay = 1.0 / Double(max(1, fps))
        guard let destination = CGImageDestinationCreateWithURL(
            outputURL as CFURL,
            UTType.png.identifier as CFString,
            frames.count,
            nil
        ) else {
            throw ScreenCaptureError.clipWriteFailed("failed to create APNG destination")
        }
        let fileProps: [CFString: Any] = [
            kCGImagePropertyPNGDictionary: [
                kCGImagePropertyAPNGLoopCount: 0,
            ],
        ]
        CGImageDestinationSetProperties(destination, fileProps as CFDictionary)
        let frameProps: [CFString: Any] = [
            kCGImagePropertyPNGDictionary: [
                kCGImagePropertyAPNGDelayTime: delay,
            ],
        ]
        for frame in frames {
            CGImageDestinationAddImage(destination, frame, frameProps as CFDictionary)
        }
        guard CGImageDestinationFinalize(destination) else {
            throw ScreenCaptureError.clipWriteFailed("failed to finalize APNG")
        }
    }
}
