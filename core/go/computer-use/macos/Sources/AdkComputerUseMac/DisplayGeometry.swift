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

struct DisplayDescriptor: Codable, Equatable, Sendable {
    let displayId: UInt32
    let x: Double
    let y: Double
    let width: Double
    let height: Double
    let scaleFactor: Double
    let isPrimary: Bool

    enum CodingKeys: String, CodingKey {
        case displayId = "display_id"
        case x
        case y
        case width
        case height
        case scaleFactor = "scale_factor"
        case isPrimary = "is_primary"
    }
}

/// Converts between CoreGraphics (top-left primary origin), AppKit (bottom-left
/// primary origin), and ADK Computer Use normalized `[0, 1]` / `0..1000` display or
/// single-app `capture_region` coordinates without mixing spaces.
enum DisplayGeometry {
    static func displayID(for screen: NSScreen) -> CGDirectDisplayID? {
        guard let number = screen.deviceDescription[NSDeviceDescriptionKey("NSScreenNumber")] as? NSNumber else {
            return nil
        }
        return CGDirectDisplayID(number.uint32Value)
    }

    static func screen(for displayID: CGDirectDisplayID) -> NSScreen? {
        NSScreen.screens.first { self.displayID(for: $0) == displayID }
    }

    static var primaryDisplayHeight: CGFloat {
        CGDisplayBounds(CGMainDisplayID()).height
    }

    static func cgPointToAppKit(_ point: CGPoint) -> CGPoint {
        CGPoint(x: point.x, y: primaryDisplayHeight - point.y)
    }

    static func appKitRectToCG(_ rect: CGRect) -> CGRect {
        CGRect(
            x: rect.minX,
            y: primaryDisplayHeight - rect.maxY,
            width: rect.width,
            height: rect.height
        )
    }

    /// Maps normalized `[0, 1]` coordinates on a specific display — or within an
    /// active single-app `captureRegion` (in global CoreGraphics points) — into
    /// global CoreGraphics point coordinates.
    static func normalizedToCGPoint(
        normalizedX: Double,
        normalizedY: Double,
        displayID: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> CGPoint {
        let bounds = effectiveBounds(displayID: displayID, captureRegion: captureRegion)
        let clampedX = min(max(normalizedX, 0.0), 1.0)
        let clampedY = min(max(normalizedY, 0.0), 1.0)
        return CGPoint(
            x: bounds.minX + clampedX * bounds.width,
            y: bounds.minY + clampedY * bounds.height
        )
    }

    /// Maps `0..1000` normalized coordinates (respecting optional single-app `captureRegion`)
    /// into global CoreGraphics point coordinates.
    static func normalized1000ToCGPoint(
        x: Double,
        y: Double,
        displayID: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> CGPoint {
        normalizedToCGPoint(
            normalizedX: x / 1000.0,
            normalizedY: y / 1000.0,
            displayID: displayID,
            captureRegion: captureRegion
        )
    }

    /// Maps a global CoreGraphics point into `0..1000` normalized integer coordinates
    /// relative to `captureRegion` (when present) or `displayID`.
    static func cgPointToNormalized1000(
        _ point: CGPoint,
        displayID: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> (x: Int, y: Int)? {
        let bounds = effectiveBounds(displayID: displayID, captureRegion: captureRegion)
        guard bounds.width > 0, bounds.height > 0, bounds.contains(point) else {
            return nil
        }
        let nx = Int((((point.x - bounds.minX) / bounds.width) * 1000.0).rounded())
        let ny = Int((((point.y - bounds.minY) / bounds.height) * 1000.0).rounded())
        guard (0...1000).contains(nx), (0...1000).contains(ny) else {
            return nil
        }
        return (nx, ny)
    }

    /// Serializes a `CGRect` into `[x, y, w, h]` for `frame_meta.capture_region`.
    static func rectToRegionArray(_ rect: CGRect?) -> [Double]? {
        guard let rect,
              !rect.isNull,
              !rect.isEmpty,
              rect.minX.isFinite, rect.minY.isFinite,
              rect.width.isFinite, rect.height.isFinite,
              rect.width > 0, rect.height > 0
        else {
            return nil
        }
        return [Double(rect.minX), Double(rect.minY), Double(rect.width), Double(rect.height)]
    }

    /// Parses a `[x, y, w, h]` `capture_region` array into a valid `CGRect`.
    static func regionArrayToRect(_ array: [Double]?) -> CGRect? {
        guard let array, array.count == 4 else { return nil }
        let x = array[0], y = array[1], w = array[2], h = array[3]
        guard x.isFinite, y.isFinite, w.isFinite, h.isFinite, w > 0, h > 0 else {
            return nil
        }
        return CGRect(x: x, y: y, width: w, height: h)
    }

    static func effectiveBounds(
        displayID: CGDirectDisplayID? = nil,
        captureRegion: CGRect? = nil
    ) -> CGRect {
        if let region = captureRegion,
           !region.isNull,
           !region.isEmpty,
           region.minX.isFinite, region.minY.isFinite,
           region.width.isFinite, region.height.isFinite,
           region.width > 0, region.height > 0
        {
            return region
        }
        let targetID = displayID ?? CGMainDisplayID()
        let rawBounds = CGDisplayBounds(targetID)
        return rawBounds.isEmpty ? CGDisplayBounds(CGMainDisplayID()) : rawBounds
    }

    static func allDisplayDescriptors() -> [DisplayDescriptor] {
        let mainID = CGMainDisplayID()
        return NSScreen.screens.compactMap { screen in
            guard let id = displayID(for: screen) else { return nil }
            let cgBounds = CGDisplayBounds(id)
            return DisplayDescriptor(
                displayId: id,
                x: Double(cgBounds.minX),
                y: Double(cgBounds.minY),
                width: Double(cgBounds.width),
                height: Double(cgBounds.height),
                scaleFactor: Double(screen.backingScaleFactor),
                isPrimary: id == mainID
            )
        }
    }
}
