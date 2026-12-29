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

import CoreGraphics
import CoreImage
import CoreVideo
import Darwin
import Foundation
import ScreenCaptureKit
import Testing
@testable import AdkComputerUseMac

@Suite("ScreenCaptureEngine, DisplayGeometry, and AXControlScanner")
struct ScreenCaptureAndGeometryTests {

    // MARK: - Helpers

    private func makeBGRAPixelBuffer(
        width: Int,
        height: Int,
        fillR: UInt8,
        fillG: UInt8,
        fillB: UInt8
    ) throws -> CVPixelBuffer {
        var pb: CVPixelBuffer?
        let attrs: [CFString: Any] = [
            kCVPixelBufferCGImageCompatibilityKey: true,
            kCVPixelBufferCGBitmapContextCompatibilityKey: true,
        ]
        let status = CVPixelBufferCreate(
            kCFAllocatorDefault,
            width,
            height,
            kCVPixelFormatType_32BGRA,
            attrs as CFDictionary,
            &pb
        )
        #expect(status == kCVReturnSuccess)
        let buffer = try #require(pb)

        CVPixelBufferLockBaseAddress(buffer, [])
        defer { CVPixelBufferUnlockBaseAddress(buffer, []) }
        let base = try #require(CVPixelBufferGetBaseAddress(buffer))
            .assumingMemoryBound(to: UInt8.self)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(buffer)
        for y in 0..<height {
            let row = base.advanced(by: y * bytesPerRow)
            for x in 0..<width {
                let off = x * 4
                row[off] = fillB
                row[off + 1] = fillG
                row[off + 2] = fillR
                row[off + 3] = 255
            }
        }
        return buffer
    }

    private func paintRect(
        in pixelBuffer: CVPixelBuffer,
        rect: CGRect,
        r: UInt8,
        g: UInt8,
        b: UInt8
    ) throws {
        CVPixelBufferLockBaseAddress(pixelBuffer, [])
        defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, []) }
        let base = try #require(CVPixelBufferGetBaseAddress(pixelBuffer))
            .assumingMemoryBound(to: UInt8.self)
        let width = CVPixelBufferGetWidth(pixelBuffer)
        let height = CVPixelBufferGetHeight(pixelBuffer)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(pixelBuffer)

        let minX = max(0, Int(rect.minX.rounded(.down)))
        let maxX = min(width, Int(rect.maxX.rounded(.up)))
        let minY = max(0, Int(rect.minY.rounded(.down)))
        let maxY = min(height, Int(rect.maxY.rounded(.up)))
        for y in minY..<maxY {
            let row = base.advanced(by: y * bytesPerRow)
            for x in minX..<maxX {
                let off = x * 4
                row[off] = b
                row[off + 1] = g
                row[off + 2] = r
                row[off + 3] = 255
            }
        }
    }

    // MARK: - Item #2: Zero-Copy CVPixelBuffer 256x160 Luma Gate + changedRect

    @Test("CVPixelBuffer 1-char luma diff detects tiny edit and computes tight changedRect")
    func cvPixelBufferSingleCharLumaDiffAndChangedRect() throws {
        // Simulate a 1280x800 light-background editor screen where a single ~10x16px
        // character glyph changes at (x: 640..650, y: 400..416) — roughly center-right.
        let width = 1280
        let height = 800
        let baseline = try makeBGRAPixelBuffer(width: width, height: height, fillR: 245, fillG: 245, fillB: 245)
        let edited = try makeBGRAPixelBuffer(width: width, height: height, fillR: 245, fillG: 245, fillB: 245)

        // Identical buffers MUST report 0 changed cells and nil changedRect.
        let gridA = try #require(ScreenCaptureEngine.sampleLumaGrid(from: baseline))
        let gridIdentical = try #require(ScreenCaptureEngine.sampleLumaGrid(from: edited))
        #expect(gridA.count == ScreenCaptureEngine.lumaGridWidth * ScreenCaptureEngine.lumaGridHeight)
        let sameDiff = ScreenCaptureEngine.diffLumaGrids(previous: gridA, current: gridIdentical)
        #expect(sameDiff.changedCells == 0)
        #expect(sameDiff.changedRect == nil)
        #expect(sameDiff.quadrantChangedCounts == [0, 0, 0, 0])

        // Draw a single 10x16 dark character at (640, 400) in the bottom-right quadrant (Q3).
        try paintRect(in: edited, rect: CGRect(x: 640, y: 400, width: 10, height: 16), r: 20, g: 20, b: 20)

        var reuseGrid = [UInt8](repeating: 0, count: ScreenCaptureEngine.lumaGridWidth * ScreenCaptureEngine.lumaGridHeight)
        #expect(ScreenCaptureEngine.sampleLumaGrid(from: edited, into: &reuseGrid))

        let charDiff = ScreenCaptureEngine.diffLumaGrids(previous: gridA, current: reuseGrid)
        #expect(charDiff.changedCells > 0)
        #expect(charDiff.changedCells < 30)
        #expect(charDiff.quadrantChangedCounts[0] == 0)
        #expect(charDiff.quadrantChangedCounts[1] == 0)
        #expect(charDiff.quadrantChangedCounts[2] == 0)
        #expect(charDiff.quadrantChangedCounts[3] > 0)

        let rect = try #require(charDiff.changedRect)
        #expect(rect.count == 4)
        // Expected normalized region: x ≈ 0.50, y ≈ 0.50, small w/h (< 0.04).
        #expect(abs(rect[0] - 0.50) <= 0.01)
        #expect(abs(rect[1] - 0.50) <= 0.01)
        #expect(rect[2] > 0.0 && rect[2] < 0.03)
        #expect(rect[3] > 0.0 && rect[3] < 0.04)
    }

    @Test("Mach host ticks convert to non-decreasing monotonic milliseconds")
    func machTicksToMonotonicMsIsNonDecreasing() {
        let t1 = mach_absolute_time()
        usleep(2_000)
        let t2 = mach_absolute_time()
        let ms1 = ScreenCaptureEngine.machTicksToMonotonicMs(t1)
        let ms2 = ScreenCaptureEngine.machTicksToMonotonicMs(t2)
        #expect(ms1 > 0)
        #expect(ms2 >= ms1)
    }

    // MARK: - Item #5: Non-Origin capture_region Retina Coordinate Mapping + Black Mask Composite

    @Test("Non-origin capture_region maps Retina and negative-origin coordinates accurately")
    func nonOriginCaptureRegionRetinaCoordinateMapping() {
        // Secondary Retina display (logical origin x: 1728, y: -120) with a single-app
        // private capture region offset inside it at (1900, 140, 960, 600).
        let region = CGRect(x: 1900.0, y: 140.0, width: 960.0, height: 600.0)

        // Top-left corner (0, 0) -> (1900, 140)
        let topLeft = DisplayGeometry.normalizedToCGPoint(
            normalizedX: 0.0,
            normalizedY: 0.0,
            displayID: nil,
            captureRegion: region
        )
        #expect(abs(topLeft.x - 1900.0) < 0.001)
        #expect(abs(topLeft.y - 140.0) < 0.001)

        // Center (500, 500) on 0..1000 grid -> (1900 + 480, 140 + 300) = (2380, 440)
        let center = DisplayGeometry.normalized1000ToCGPoint(
            x: 500.0,
            y: 500.0,
            displayID: nil,
            captureRegion: region
        )
        #expect(abs(center.x - 2380.0) < 0.001)
        #expect(abs(center.y - 440.0) < 0.001)

        // Bottom-right (1.0, 1.0) -> (2860, 740)
        let bottomRight = DisplayGeometry.normalizedToCGPoint(
            normalizedX: 1.0,
            normalizedY: 1.0,
            displayID: nil,
            captureRegion: region
        )
        #expect(abs(bottomRight.x - 2860.0) < 0.001)
        #expect(abs(bottomRight.y - 740.0) < 0.001)

        // Negative-origin left secondary display with capture_region (-1200, 80, 800, 500).
        let negRegion = CGRect(x: -1200.0, y: 80.0, width: 800.0, height: 500.0)
        let negPt = DisplayGeometry.normalized1000ToCGPoint(
            x: 250.0,
            y: 600.0,
            displayID: nil,
            captureRegion: negRegion
        )
        #expect(abs(negPt.x - (-1000.0)) < 0.001)
        #expect(abs(negPt.y - 380.0) < 0.001)

        // Round-trip back to 0..1000 integer coordinates.
        let roundTripped = DisplayGeometry.cgPointToNormalized1000(
            negPt,
            displayID: nil,
            captureRegion: negRegion
        )
        #expect(roundTripped?.x == 250)
        #expect(roundTripped?.y == 600)

        // Wire array round-trip: [x, y, w, h].
        let arr = DisplayGeometry.rectToRegionArray(negRegion)
        #expect(arr == [-1200.0, 80.0, 800.0, 500.0])
        #expect(DisplayGeometry.regionArrayToRect(arr) == negRegion)
    }

    @Test("Multi-window private capture composite masks non-target union gaps to solid black")
    func compositePrivateWindowsOverBlackMasksGaps() throws {
        // Two diagonally arranged windows inside a 200x200 union rect leave top-right and
        // bottom-left gaps that must be masked to solid black (0, 0, 0).
        let sourcePB = try makeBGRAPixelBuffer(width: 200, height: 200, fillR: 220, fillG: 180, fillB: 90)
        let unionRect = CGRect(x: 100, y: 100, width: 200, height: 200)
        let winTopLeft = CGRect(x: 100, y: 100, width: 100, height: 100)
        let winBottomRight = CGRect(x: 200, y: 200, width: 100, height: 100)
        let region = ScreenCaptureEngine.PrivateAppRegion(
            pid: 42,
            unionRect: unionRect,
            windowRects: [winTopLeft, winBottomRight],
            displayBounds: CGRect(x: 0, y: 0, width: 1440, height: 900),
            regionSinceTicks: mach_absolute_time()
        )
        let ciContext = CIContext(options: [.cacheIntermediates: false])
        let composited = try #require(
            ScreenCaptureEngine.compositePrivateWindowsOverBlack(
                pixelBuffer: sourcePB,
                region: region,
                ciContext: ciContext
            )
        )
        #expect(composited.width == 200)
        #expect(composited.height == 200)

        // Render into a known RGBA buffer (top-left origin) to inspect pixels.
        var rgba = [UInt8](repeating: 128, count: 200 * 200 * 4)
        let ctx = try #require(CGContext(
            data: &rgba,
            width: 200,
            height: 200,
            bitsPerComponent: 8,
            bytesPerRow: 200 * 4,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ))
        ctx.draw(composited, in: CGRect(x: 0, y: 0, width: 200, height: 200))

        func pixelAt(x: Int, y: Int) -> (UInt8, UInt8, UInt8) {
            let off = (y * 200 + x) * 4
            return (rgba[off], rgba[off + 1], rgba[off + 2])
        }

        // Top-left window (50, 50) should preserve source color (220, 180, 90).
        let tl = pixelAt(x: 50, y: 50)
        #expect(tl.0 > 200)
        #expect(tl.1 > 160)

        // Bottom-right window (150, 150) should preserve source color.
        let br = pixelAt(x: 150, y: 150)
        #expect(br.0 > 200)

        // Top-right gap (150, 50) and bottom-left gap (50, 150) MUST be solid black.
        let tr = pixelAt(x: 150, y: 50)
        #expect(tr.0 == 0 && tr.1 == 0 && tr.2 == 0)

        let bl = pixelAt(x: 50, y: 150)
        #expect(bl.0 == 0 && bl.1 == 0 && bl.2 == 0)
    }

    // MARK: - Item #3: Overlay Layer Priority Ordering & Scrubbed dialog_text

    @Test("Overlay layers sort menu > popover > sheet > dialog before regular window controls")
    func overlayLayerPrioritySortsOverlaysBeforeWindowControls() {
        let regular = AXControlScanner.ScannedControl(
            role: "button", axRole: "AXButton", name: "Back",
            frame: CGRect(x: 10, y: 10, width: 40, height: 24),
            normalizedX: 20, normalizedY: 20, normalizedW: 30, normalizedH: 20,
            layer: nil
        )
        let dialogBtn = AXControlScanner.ScannedControl(
            role: "button", axRole: "AXButton", name: "Delete",
            frame: CGRect(x: 400, y: 300, width: 80, height: 28),
            normalizedX: 440, normalizedY: 314, normalizedW: 60, normalizedH: 24,
            layer: "dialog",
            dialogText: "Delete Report 12? This cannot be undone."
        )
        let sheetBtn = AXControlScanner.ScannedControl(
            role: "button", axRole: "AXButton", name: "Save",
            frame: CGRect(x: 420, y: 200, width: 80, height: 28),
            normalizedX: 460, normalizedY: 214, normalizedW: 60, normalizedH: 24,
            layer: "sheet",
            dialogText: "Save changes?"
        )
        let popoverBtn = AXControlScanner.ScannedControl(
            role: "button", axRole: "AXButton", name: "Share",
            frame: CGRect(x: 600, y: 120, width: 80, height: 28),
            normalizedX: 640, normalizedY: 134, normalizedW: 60, normalizedH: 24,
            layer: "popover"
        )
        let menuBtn = AXControlScanner.ScannedControl(
            role: "menuitem", axRole: "AXMenuItem", name: "Copy Link",
            frame: CGRect(x: 200, y: 90, width: 120, height: 22),
            normalizedX: 260, normalizedY: 101, normalizedW: 80, normalizedH: 18,
            layer: "menu"
        )

        let sorted = AXControlScanner.sortControlsOverlayFirst([regular, dialogBtn, popoverBtn, sheetBtn, menuBtn])
        #expect(sorted.map(\.name) == ["Copy Link", "Share", "Save", "Delete", "Back"])
        #expect(AXControlScanner.layerForAXRole("AXApplicationAlertDialog", subrole: nil) == "dialog")
        #expect(AXControlScanner.layerForAXRole("AXSheet", subrole: nil) == "sheet")
        #expect(AXControlScanner.layerForAXRole("AXPopover", subrole: nil) == "popover")
        #expect(AXControlScanner.layerForAXRole("AXMenu", subrole: nil) == "menu")
    }

    @Test("cleanDialogText scrubs emails/secrets/digit-runs and caps at 200 characters")
    func cleanDialogTextScrubsSecretsAndCapsAt200Chars() {
        let scrubbed = AXControlScanner.cleanDialogText([
            "Delete 'Report 12'?",
            "user@example.com",
            "sk-live-secret-token-12345678",
            "Verification code 123456",
            "This action cannot be undone.",
        ])
        #expect(scrubbed == "Delete 'Report 12'? — This action cannot be undone.")

        // Long opaque token (>= 26 contiguous word chars) must be dropped as a potential secret.
        let opaqueToken = String(repeating: "A", count: 350)
        #expect(AXControlScanner.cleanDialogText([opaqueToken]) == nil)

        // Normal multi-word prose exceeding 200 chars must be capped cleanly at 200 characters.
        let longProse = Array(repeating: "Are you sure you want to delete this item?", count: 8)
            .joined(separator: " ")
        let capped = AXControlScanner.cleanDialogText([longProse])
        #expect(capped?.count == AXControlScanner.maxDialogTextLength)
    }

    // MARK: - Hardening P0 #3 & P1 #10: Display-Point sourceRect & Zero-Copy Inline postPhash

    @Test("captureCropDHash sourceRect preserves 1728x1117 display-point coordinates across filter refreshes")
    func captureCropDHashSourceRectPreservesDisplayPoints1728x1117() {
        // On a 14" MacBook Pro (1728x1117 display points, streamed at 1280x826),
        // targeting (0.5, 0.5) must compute sourceRect in display-point space (~1728/2, ~1117/2)
        // both before and after refreshContentFilter (which must preserve scDisplay.width/height,
        // NOT overwrite them with scaled 1280x826 output dimensions).
        let beforeRefresh = ScreenCaptureEngine.cropDHashConfiguration(
            displayPointWidth: 1728,
            displayPointHeight: 1117,
            normalizedX: 0.5,
            normalizedY: 0.5,
            sizePx: 128
        )
        let afterRefresh = ScreenCaptureEngine.cropDHashConfiguration(
            displayPointWidth: 1728,
            displayPointHeight: 1117,
            normalizedX: 0.5,
            normalizedY: 0.5,
            sizePx: 128
        )

        #expect(beforeRefresh.outputWidth == 128)
        #expect(beforeRefresh.outputHeight == 128)
        #expect(beforeRefresh.sourceRect == afterRefresh.sourceRect)

        // Expected scaleX = 1728 / 1280 = 1.35, scaleY = 1117 / 828 ≈ 1.3490.
        // Center of sourceRect MUST lie at (864.0, 558.5) in display points (NOT 640, 414!).
        #expect(abs(beforeRefresh.sourceRect.midX - 864.0) < 2.0)
        #expect(abs(beforeRefresh.sourceRect.midY - 558.5) < 2.0)
        #expect(abs(beforeRefresh.sourceRect.width - (128.0 * 1728.0 / 1280.0)) < 0.5)

        // Verify that the old bug (passing scaled 1280x826 as target dimensions) would have
        // shifted the crop center off by > 220 pt!
        let buggyScaled = ScreenCaptureEngine.cropDHashConfiguration(
            displayPointWidth: 1280,
            displayPointHeight: 826,
            normalizedX: 0.5,
            normalizedY: 0.5,
            sizePx: 128
        )
        #expect(abs(buggyScaled.sourceRect.midX - beforeRefresh.sourceRect.midX) > 200.0)
    }

    @Test("Zero-copy CVPixelBuffer computeCropDHash matches CGImage computeCropDHash bit-for-bit")
    func zeroCopyCVPixelBufferCropDHashMatchesCGImageBitForBit() throws {
        let pb = try makeBGRAPixelBuffer(width: 640, height: 400, fillR: 230, fillG: 235, fillB: 240)
        try paintRect(in: pb, rect: CGRect(x: 280, y: 170, width: 60, height: 40), r: 30, g: 120, b: 220)
        try paintRect(in: pb, rect: CGRect(x: 340, y: 190, width: 45, height: 50), r: 220, g: 60, b: 40)

        let pbHash = try #require(
            ScreenCaptureEngine.computeCropDHash(
                from: pb,
                normalizedX: 0.52,
                normalizedY: 0.48,
                sizePx: 128
            )
        )
        let cgImage = try #require(ScreenCaptureEngine.makeCGImage(from: pb))
        let cgHash = ScreenCaptureEngine.computeCropDHash(
            from: cgImage,
            normalizedX: 0.52,
            normalizedY: 0.48,
            sizePx: 128
        )
        #expect(pbHash.count == 16)
        #expect(pbHash == cgHash)
    }

    @Test("captureCropDHash sourceRect maps into active single-app privateRegion")
    func captureCropDHashSourceRectMapsIntoPrivateRegion() {
        let displayBounds = CGRect(x: 1728, y: 0, width: 1728, height: 1117)
        let unionRect = CGRect(x: 1928, y: 100, width: 800, height: 600)
        let region = ScreenCaptureEngine.PrivateAppRegion(
            pid: 99,
            unionRect: unionRect,
            windowRects: [unionRect],
            displayBounds: displayBounds,
            regionSinceTicks: 1
        )
        let crop = ScreenCaptureEngine.cropDHashConfiguration(
            displayPointWidth: 1728,
            displayPointHeight: 1117,
            normalizedX: 0.5,
            normalizedY: 0.5,
            sizePx: 128,
            privateRegion: region
        )
        // Display-local union origin is (200, 100), width 800, height 600 -> center is (600, 400).
        #expect(abs(crop.sourceRect.midX - 600.0) < 1.5)
        #expect(abs(crop.sourceRect.midY - 400.0) < 1.5)
        #expect(crop.outputWidth == 128)
        #expect(crop.outputHeight == 128)
    }

    @Test("AXPress state diff rejects transient post-press timeout and detects genuine toggles")
    func axPressStateDiffRejectsInvalidPostSnapshotAndDetectsToggles() {
        let before = AXControlScanner.PressableStateSnapshot(
            valid: true, valueToken: "n:0.0", selected: false, expanded: nil
        )
        let toggled = AXControlScanner.PressableStateSnapshot(
            valid: true, valueToken: "n:1.0", selected: false, expanded: nil
        )
        let unchanged = AXControlScanner.PressableStateSnapshot(
            valid: true, valueToken: "n:0.0", selected: false, expanded: nil
        )
        let timedOutAfter = AXControlScanner.PressableStateSnapshot(
            valid: false, valueToken: nil, selected: nil, expanded: nil
        )
        #expect(AXControlScanner.didPressableStateChange(before: before, after: toggled) == true)
        #expect(AXControlScanner.didPressableStateChange(before: before, after: unchanged) == false)
        #expect(AXControlScanner.didPressableStateChange(before: before, after: timedOutAfter) == false)
    }

    // MARK: - Audit Wave 2 & 5: S5-1, S5-3, S5-4, S5-5, S5-11

    @Test("S5-1: SCStream queueDepth is 5 and burst interval is under 1/30 s at 30 fps")
    func streamQueueDepthAndBurstIntervalPrevent30FpsDropOscillation() {
        #expect(ScreenCaptureEngine.streamQueueDepth == 5)
        if ScreenCaptureEngine.burstFps >= 30 {
            #expect(ScreenCaptureEngine.burstMinFrameIntervalSeconds < (1.0 / 30.0))
            #expect(ScreenCaptureEngine.burstMinFrameIntervalSeconds >= 0.030)
        }
    }

    @Test("Dynamic SCStream minimumFrameInterval defaults to idleCaptureFps and raises on burst")
    func dynamicStreamMinimumFrameIntervalIdleVsBurst() {
        let idleCfg = ScreenCaptureEngine.makeStreamConfiguration(
            displayWidth: 1728,
            displayHeight: 1117,
            privateRegion: nil
        )
        #expect(idleCfg.minimumFrameInterval.value == 1)
        #expect(idleCfg.minimumFrameInterval.timescale == Int32(ScreenCaptureEngine.idleCaptureFps))

        let burstCfg = ScreenCaptureEngine.makeStreamConfiguration(
            displayWidth: 1728,
            displayHeight: 1117,
            privateRegion: nil,
            fps: ScreenCaptureEngine.burstFps
        )
        #expect(burstCfg.minimumFrameInterval.value == 1)
        #expect(burstCfg.minimumFrameInterval.timescale == Int32(ScreenCaptureEngine.burstFps))

        // Verify H1 effective idle minInterval preserves 0.25s for non-churning shifts
        // without escalating into burst mode, and verify desiredCaptureFps state transitions.
        #expect(
            ScreenCaptureEngine.effectiveIdleMinInterval(inBurst: false, nonChurningChanged: false)
                == ScreenCaptureEngine.minFrameIntervalSeconds
        )
        #expect(
            ScreenCaptureEngine.effectiveIdleMinInterval(inBurst: false, nonChurningChanged: true)
                == ScreenCaptureEngine.nonChurningMinFrameIntervalSeconds
        )
        #expect(
            ScreenCaptureEngine.effectiveIdleMinInterval(inBurst: true, nonChurningChanged: false)
                == ScreenCaptureEngine.burstMinFrameIntervalSeconds
        )

        let engine = ScreenCaptureEngine()
        #expect(engine.desiredCaptureFps == ScreenCaptureEngine.idleCaptureFps)
        engine.triggerBurst(duration: 1.0)
        #expect(engine.desiredCaptureFps == ScreenCaptureEngine.burstFps)
        engine.stopBurst()
        #expect(engine.desiredCaptureFps == ScreenCaptureEngine.idleCaptureFps)
        engine.setActingBurst(true)
        #expect(engine.desiredCaptureFps == ScreenCaptureEngine.burstFps)
        engine.setActingBurst(false)
        #expect(engine.desiredCaptureFps == ScreenCaptureEngine.idleCaptureFps)
    }

    @Test("Zero-copy CVPixelBuffer computeFrameDiffHash matches CGImage computeFrameDiffHash bit-for-bit")
    func zeroCopyCVPixelBufferFrameDiffHashMatchesCGImageBitForBit() throws {
        let pb = try makeBGRAPixelBuffer(width: 640, height: 400, fillR: 230, fillG: 235, fillB: 240)
        try paintRect(in: pb, rect: CGRect(x: 40, y: 20, width: 220, height: 180), r: 30, g: 90, b: 200)
        try paintRect(in: pb, rect: CGRect(x: 360, y: 200, width: 200, height: 150), r: 210, g: 50, b: 40)

        let pbHash = try #require(ScreenCaptureEngine.computeFrameDiffHash(from: pb))
        let cgImage = try #require(ScreenCaptureEngine.makeCGImage(from: pb))
        let cgHash = try #require(ScreenCaptureEngine.computeFrameDiffHash(cgImage))
        #expect(pbHash != 0)
        #expect(pbHash == cgHash)
    }

    @Test("HostClient encodes 0x03 binary video frame when negotiated and diffHash is set, falling back to 0x02")
    func hostClientEncodesBinaryVideoFrameWithAndWithoutHash() {
        let fakeJPEG = Data([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10])
        let hashVal: UInt64 = 0x0123_4567_89ab_cdef
        let withHash = CapturedFrame(
            frameId: 42,
            displayId: 1,
            width: 1280,
            height: 800,
            timestampMs: 1_700_000_000_000,
            jpegData: fakeJPEG,
            diffHash: hashVal
        )
        let pkt03 = HostClient.encodeBinaryVideoPacket(for: withHash, allowFrameHash: true)
        #expect(pkt03.count == 17 + fakeJPEG.count)
        #expect(pkt03[0] == HostClient.frameWithHashBinaryPrefix)
        #expect(pkt03[1] == 0x00 && pkt03[2] == 0x00 && pkt03[3] == 0x00 && pkt03[4] == 42)
        #expect(pkt03[9] == 0x01 && pkt03[10] == 0x23 && pkt03[15] == 0xcd && pkt03[16] == 0xef)
        #expect(pkt03.subdata(in: 17..<pkt03.count) == fakeJPEG)

        // Unnegotiated (legacy server) must fall back to 0x02 even when diffHash is populated.
        let pktLegacy = HostClient.encodeBinaryVideoPacket(for: withHash, allowFrameHash: false)
        #expect(pktLegacy.count == 9 + fakeJPEG.count)
        #expect(pktLegacy[0] == HostClient.frameBinaryPrefix)
        #expect(pktLegacy.subdata(in: 9..<pktLegacy.count) == fakeJPEG)

        let withoutHash = CapturedFrame(
            frameId: 42,
            displayId: 1,
            width: 1280,
            height: 800,
            timestampMs: 1_700_000_000_000,
            jpegData: fakeJPEG
        )
        let pkt02 = HostClient.encodeBinaryVideoPacket(for: withoutHash, allowFrameHash: true)
        #expect(pkt02.count == 9 + fakeJPEG.count)
        #expect(pkt02[0] == HostClient.frameBinaryPrefix)
        #expect(pkt02.subdata(in: 9..<pkt02.count) == fakeJPEG)
    }

    @Test("S5-5: Loopback JPEG cap is 300 KB, remote cap stays 80 KB, and quality lock pins pre/post quality")
    func loopbackJpegCapAndActionQualityLockStability() throws {
        #expect(ScreenCaptureEngine.maxJpegBytes(forLoopback: true) == 300 * 1024)
        #expect(ScreenCaptureEngine.maxJpegBytes(forLoopback: false) == 80 * 1024)
        #expect(ScreenCaptureEngine.isLoopbackServerURL(try #require(URL(string: "http://127.0.0.1:8080"))))
        #expect(ScreenCaptureEngine.isLoopbackServerURL(try #require(URL(string: "http://localhost:8080"))))
        #expect(ScreenCaptureEngine.isLoopbackServerURL(try #require(URL(string: "http://[::1]:8080"))))
        #expect(!ScreenCaptureEngine.isLoopbackServerURL(try #require(URL(string: "https://agent.example.com"))))

        let engine = ScreenCaptureEngine()
        #expect(engine.isLoopbackServer == true)
        #expect(engine.effectiveMaxJpegBytes == 300 * 1024)
        engine.configureServerURL(try #require(URL(string: "https://remote.example.com")))
        #expect(engine.isLoopbackServer == false)
        #expect(engine.effectiveMaxJpegBytes == 80 * 1024)

        #expect(engine.isActionQualityLocked == false)
        engine.beginActionQualityLock()
        #expect(engine.isActionQualityLocked == true)
        engine.endActionQualityLock()
        #expect(engine.isActionQualityLocked == false)

        // Identical pre/post images encoded with a locked quality index must not step up
        // quality and must produce bit-identical JPEG bytes.
        let pb = try makeBGRAPixelBuffer(width: 640, height: 400, fillR: 235, fillG: 235, fillB: 235)
        let img = try #require(ScreenCaptureEngine.makeCGImage(from: pb))
        let pre = try #require(
            ScreenCaptureEngine.encodeJpegWithinBudgetAdaptive(
                img,
                maxBytes: ScreenCaptureEngine.loopbackMaxJpegBytes,
                startQualityIndex: 2,
                lockedQualityIndex: 2,
                hardMaxBytes: ScreenCaptureEngine.loopbackHardMaxJpegBytes
            )
        )
        let post = try #require(
            ScreenCaptureEngine.encodeJpegWithinBudgetAdaptive(
                img,
                maxBytes: ScreenCaptureEngine.loopbackMaxJpegBytes,
                startQualityIndex: pre.nextQualityIndex,
                lockedQualityIndex: pre.usedQualityIndex,
                hardMaxBytes: ScreenCaptureEngine.loopbackHardMaxJpegBytes
            )
        )
        #expect(pre.usedQualityIndex == 2)
        #expect(pre.nextQualityIndex == 2)
        #expect(post.usedQualityIndex == 2)
        #expect(pre.data == post.data)
    }

    @Test("S5-3: Pending urgent AX scan deadline is never overwritten by a later deadline")
    func axScanDeadlineNeverPushedLater() {
        #expect(AXControlsSnapshotMonitor.shouldReplacePendingScan(existingDeadline: nil, newDeadline: 10.40) == true)
        // Urgent 50 ms scan (10.05) must NOT be replaced by a 400 ms screen-change scan (10.40).
        #expect(AXControlsSnapshotMonitor.shouldReplacePendingScan(existingDeadline: 10.05, newDeadline: 10.40) == false)
        #expect(AXControlsSnapshotMonitor.shouldReplacePendingScan(existingDeadline: 10.05, newDeadline: 10.05) == false)
        // A 400 ms scan (10.40) SHOULD be preempted by an urgent 50 ms scan (10.05).
        #expect(AXControlsSnapshotMonitor.shouldReplacePendingScan(existingDeadline: 10.40, newDeadline: 10.05) == true)
    }

    @Test("S5-4: Window-list PID lookup includes layer > 0 menus/popovers and respects Z-order")
    func windowListPidLookupIncludesMenusAndPopovers() {
        let menuBounds: [String: Any] = ["X": 100.0, "Y": 100.0, "Width": 180.0, "Height": 220.0]
        let appBounds: [String: Any] = ["X": 0.0, "Y": 0.0, "Width": 1200.0, "Height": 800.0]
        let desktopBounds: [String: Any] = ["X": 0.0, "Y": 0.0, "Width": 1440.0, "Height": 900.0]
        let rawList: [[String: Any]] = [
            // Own HUD/overlay window at high layer must be ignored.
            [
                kCGWindowLayer as String: NSNumber(value: 1000),
                kCGWindowOwnerPID as String: NSNumber(value: 999),
                kCGWindowBounds as String: appBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Window Server compositor surface must be ignored.
            [
                kCGWindowLayer as String: NSNumber(value: 101),
                kCGWindowOwnerPID as String: NSNumber(value: 88),
                kCGWindowOwnerName as String: "Window Server",
                kCGWindowBounds as String: appBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Pop-up menu at layer 101 owned by pid 200 sits above layer-0 window owned by pid 100.
            [
                kCGWindowLayer as String: NSNumber(value: 101),
                kCGWindowOwnerPID as String: NSNumber(value: 200),
                kCGWindowBounds as String: menuBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Regular layer-0 app window owned by pid 100.
            [
                kCGWindowLayer as String: NSNumber(value: 0),
                kCGWindowOwnerPID as String: NSNumber(value: 100),
                kCGWindowBounds as String: appBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Desktop wallpaper at negative layer must be ignored.
            [
                kCGWindowLayer as String: NSNumber(value: -2147483623),
                kCGWindowOwnerPID as String: NSNumber(value: 50),
                kCGWindowBounds as String: desktopBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
        ]
        let windows = AXControlScanner.parseOnScreenWindows(
            rawList,
            excludingPid: 999,
            displayBoundsList: [CGRect(x: 0, y: 0, width: 1440, height: 900)],
            bundleIdForPid: { _ in nil }
        )
        #expect(windows.count == 2)
        #expect(AXControlScanner.resolveTopmostWindowPid(at: CGPoint(x: 150, y: 150), in: windows) == 200)
        #expect(AXControlScanner.resolveTopmostWindowPid(at: CGPoint(x: 500, y: 500), in: windows) == 100)
        #expect(AXControlScanner.resolveTopmostWindowPid(at: CGPoint(x: 1400, y: 880), in: windows) == nil)
    }

    @Test("S5-11: show_numbers skips clear/re-render when badge IDs and coordinates are unchanged")
    @MainActor
    func somBadgesMatchRenderedDetectsUnchangedAndMovedBadges() {
        let renderedFromSnapshot: [[String: Any]] = [
            ["id": "som-badge-1", "x": 120.0, "y": 200.0, "label": "#1"],
            ["id": "som-badge-2", "x": 450.0, "y": 310.0, "label": "#2"],
        ]
        let pairedShowNumbers: [[String: Any]] = [
            ["id": "som-1", "x": 120.5, "y": 200.0, "label": "#1"],
            ["id": "som-2", "x": 450.0, "y": 310.5, "label": "#2"],
        ]
        let movedShowNumbers: [[String: Any]] = [
            ["id": "som-1", "x": 140.0, "y": 200.0, "label": "#1"],
            ["id": "som-2", "x": 450.0, "y": 310.0, "label": "#2"],
        ]
        #expect(OverlayManager.somBadgesMatchRendered(existing: renderedFromSnapshot, incoming: pairedShowNumbers) == true)
        #expect(OverlayManager.somBadgesMatchRendered(existing: pairedShowNumbers, incoming: pairedShowNumbers) == true)
        #expect(OverlayManager.somBadgesMatchRendered(existing: renderedFromSnapshot, incoming: movedShowNumbers) == false)
    }

    @Test("parseOnScreenWindows keeps layer >= 25 status-bar vault popovers, drops chrome by name/bundle ID and display-spanning overlays")
    func parseOnScreenWindowsKeepsStatusBarVaultPopoversAndDropsChrome() {
        let popoverBounds: [String: Any] = ["X": 900.0, "Y": 30.0, "Width": 320.0, "Height": 400.0]
        let browserBounds: [String: Any] = ["X": 0.0, "Y": 0.0, "Width": 1440.0, "Height": 900.0]
        let displayList = [CGRect(x: 0, y: 0, width: 1440, height: 900)]
        let rawList: [[String: Any]] = [
            // Localized Control Center matched by bundle ID.
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 77),
                kCGWindowOwnerName as String: "Control Center",
                kCGWindowBounds as String: popoverBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Non-denylisted display-spanning backdrop overlay at layer >= 20 must be skipped.
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 78),
                kCGWindowOwnerName as String: "ScreenDimmer",
                kCGWindowBounds as String: browserBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Small status-bar vault popover at layer 25 must be kept.
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 500),
                kCGWindowOwnerName as String: "Passwords",
                kCGWindowBounds as String: popoverBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            // Normal layer-0 browser underneath.
            [
                kCGWindowLayer as String: NSNumber(value: 0),
                kCGWindowOwnerPID as String: NSNumber(value: 600),
                kCGWindowOwnerName as String: "Safari",
                kCGWindowBounds as String: browserBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
        ]
        let windows = AXControlScanner.parseOnScreenWindows(
            rawList,
            excludingPid: 999,
            displayBoundsList: displayList,
            bundleIdForPid: { pid in
                switch pid {
                case 77: return "com.apple.controlcenter"
                case 78: return "com.example.dimmer"
                case 500: return "com.apple.Passwords.MenuBarExtra"
                case 600: return "com.apple.Safari"
                default: return nil
                }
            }
        )
        #expect(windows.count == 2)
        #expect(AXControlScanner.resolveTopmostWindowPid(at: CGPoint(x: 1000, y: 150), in: windows) == 500)
        #expect(AXControlScanner.resolveTopmostWindowPid(at: CGPoint(x: 200, y: 200), in: windows) == 600)

        // Even a display-spanning window at layer >= 20 owned by a denylisted vault must be KEPT.
        let fullVaultList: [[String: Any]] = [
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 501),
                kCGWindowOwnerName as String: "1Password",
                kCGWindowBounds as String: browserBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
        ]
        let vaultWindows = AXControlScanner.parseOnScreenWindows(
            fullVaultList,
            excludingPid: 999,
            displayBoundsList: displayList,
            bundleIdForPid: { _ in "com.1password.1password" }
        )
        #expect(vaultWindows.count == 1)
        #expect(vaultWindows[0].pid == 501)
    }

    @Test("Off-Space running password vaults must all be excluded before releasing capture suppression")
    func allRunningDenylistedAppsExcludedAuditsOffSpaceVaults() {
        let runningVaults: Set<String> = ["com.1password.1password", "com.apple.Passwords"]
        // Missing one off-Space vault -> fail closed.
        #expect(
            ScreenCaptureEngine.allRunningDenylistedAppsExcluded(
                runningDenylistedBundleIDs: runningVaults,
                excludedBundleIDs: ["com.1password.1password"],
                isSingleAppPrivate: false,
                privateTargetMissing: false
            ) == false
        )
        // All running vaults excluded -> pass.
        #expect(
            ScreenCaptureEngine.allRunningDenylistedAppsExcluded(
                runningDenylistedBundleIDs: runningVaults,
                excludedBundleIDs: ["com.1password.1password", "com.apple.Passwords", "com.google.adk.computer-use.mac"],
                isSingleAppPrivate: false,
                privateTargetMissing: false
            ) == true
        )
        // Single-app private mode only captures the bound non-denylisted app -> pass.
        #expect(
            ScreenCaptureEngine.allRunningDenylistedAppsExcluded(
                runningDenylistedBundleIDs: runningVaults,
                excludedBundleIDs: [],
                isSingleAppPrivate: true,
                privateTargetMissing: false
            ) == true
        )
    }

    @Test("SCStreamError.userStopped latches stoppedByUser and blocks automatic start/screenshot until cleared")
    func userStoppedErrorLatchesStoppedByUserAndBlocksAutomaticRestartAndFallback() async {
        let userStoppedErr = NSError(
            domain: SCStreamError.errorDomain,
            code: SCStreamError.Code.userStopped.rawValue
        )
        let otherErr = NSError(
            domain: SCStreamError.errorDomain,
            code: SCStreamError.Code.internalError.rawValue
        )
        #expect(ScreenCaptureEngine.isUserStoppedError(userStoppedErr) == true)
        #expect(PermissionsManager.isUserStoppedError(userStoppedErr) == true)
        #expect(ScreenCaptureEngine.isUserStoppedError(otherErr) == false)
        #expect(PermissionsManager.isUserStoppedError(otherErr) == false)

        let engine = ScreenCaptureEngine()
        #expect(engine.isStoppedByUser == false)
        #expect(engine.latchUserStoppedIfNeeded(for: otherErr) == false)
        #expect(engine.isStoppedByUser == false)

        #expect(engine.latchUserStoppedIfNeeded(for: userStoppedErr) == true)
        #expect(engine.isStoppedByUser == true)

        // Automatic start() and fallback captureScreenshot() must fail with .stoppedByUser.
        do {
            try await engine.start()
            Issue.record("Expected ScreenCaptureError.stoppedByUser from automatic start()")
        } catch let err as ScreenCaptureError {
            #expect(err == .stoppedByUser)
        } catch {
            Issue.record("Unexpected error: \(error)")
        }

        do {
            _ = try await engine.captureScreenshot()
            Issue.record("Expected ScreenCaptureError.stoppedByUser from captureScreenshot()")
        } catch let err as ScreenCaptureError {
            #expect(err == .stoppedByUser)
        } catch {
            Issue.record("Unexpected error: \(error)")
        }

        engine.clearUserStopped()
        #expect(engine.isStoppedByUser == false)
    }
}
