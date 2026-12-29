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
import Testing
@testable import AdkComputerUseMac

@Suite("Unified Pill & Top-Right Window Mode Tests")
struct HudModesAndLongTextTests {

    @Test("HudPanel defaults to top-right floating pill anchor and keeps right edge pinned across compact/expanded sizes")
    func defaultTopRightPillAnchorAndExpansion() {
        let visible = NSRect(x: 0, y: 40, width: 1512, height: 902)
        #expect(HudPanel.defaultAnchor == .topRight)
        #expect(HudPanel.defaultAnchor.isBottom == false)
        #expect(HudPanel.defaultAnchor.horizontalAlign == "right")

        let initial = HudPanel.frameForAnchor(HudPanel.defaultAnchor, size: HudPanel.defaultSize, visibleFrame: visible)
        #expect(initial.maxX == visible.maxX - HudPanel.topRightPillInset)
        #expect(initial.maxY == visible.maxY - 8)
        let anchorX = HudPanel.defaultAnchor.horizontalAnchorX(for: initial)

        // Shrinking to compact pill width (~302px) keeps maxX locked with 0px shift.
        let compact = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 302, height: 78),
            anchor: HudPanel.defaultAnchor,
            anchorX: anchorX,
            anchorEdgeY: initial.maxY,
            visibleFrame: visible
        )
        #expect(compact.maxX == initial.maxX)
        #expect(compact.maxY == initial.maxY)

        // Expanding to a 440px reply card underneath keeps maxX locked with 0px shift.
        let expanded = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 472, height: 320),
            anchor: HudPanel.defaultAnchor,
            anchorX: anchorX,
            anchorEdgeY: initial.maxY,
            visibleFrame: visible
        )
        #expect(expanded.maxX == initial.maxX)
        #expect(expanded.maxY == initial.maxY)
        #expect(expanded.height == 320)
    }

    @Test("HudPanel anchor-preserving resize grows upward from bottom-center and downward from top-center")
    func pillAnchorPreservingExpansionGeometry() {
        let visible = NSRect(x: 0, y: 40, width: 1512, height: 902)

        let compactBottom = HudPanel.frameForAnchor(.bottomCenter, size: HudPanel.defaultSize, visibleFrame: visible)
        #expect(compactBottom.minY == visible.minY + 12)
        let expandedBottom = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 512, height: 320),
            anchor: .bottomCenter,
            anchorX: compactBottom.midX,
            anchorEdgeY: compactBottom.minY,
            visibleFrame: visible
        )
        #expect(expandedBottom.minY == compactBottom.minY)
        #expect(expandedBottom.height == 320)
        #expect(expandedBottom.width == 512)
        #expect(abs(expandedBottom.midX - compactBottom.midX) <= 1.0)

        let compactTop = HudPanel.frameForAnchor(.topCenter, size: HudPanel.defaultSize, visibleFrame: visible)
        #expect(compactTop.maxY == visible.maxY - 8)
        let expandedTop = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 512, height: 320),
            anchor: .topCenter,
            anchorX: compactTop.midX,
            anchorEdgeY: compactTop.maxY,
            visibleFrame: visible
        )
        #expect(expandedTop.maxY == compactTop.maxY)
        #expect(expandedTop.height == 320)
    }

    @Test("Unified Top-Right Window Mode docks cleanly and supports free resizing from 240x180 up to screen bounds")
    func topRightWindowModeFramePositioningAndFreeResize() {
        let mbpVisible = NSRect(x: 0, y: 64, width: 1512, height: 878)
        let docked = HudPanel.topRightWindowFrame(in: mbpVisible)
        #expect(docked.width == HudPanel.defaultWindowSize.width)
        #expect(docked.height == HudPanel.defaultWindowSize.height)
        #expect(docked.maxX == mbpVisible.maxX - HudPanel.edgeMargin)
        #expect(docked.maxY == mbpVisible.maxY - HudPanel.edgeMargin)
        #expect(docked.minY >= mbpVisible.minY + HudPanel.edgeMargin)

        let leftDisplay = NSRect(x: -1920, y: 0, width: 1920, height: 1055)
        let leftDocked = HudPanel.topRightWindowFrame(
            size: CGSize(width: 420, height: 520),
            in: leftDisplay
        )
        #expect(leftDocked.width == 420)
        #expect(leftDocked.height == 520)
        #expect(leftDocked.maxX == leftDisplay.maxX - 16)
        #expect(leftDocked.maxY == leftDisplay.maxY - 16)

        let compactUser = HudPanel.clampedWindowFrame(
            NSRect(x: 1100, y: 500, width: 260, height: 220),
            in: mbpVisible
        )
        #expect(compactUser.width == 260)
        #expect(compactUser.height == 220)

        let wideUser = HudPanel.clampedWindowFrame(
            NSRect(x: 200, y: 100, width: 900, height: 760),
            in: mbpVisible
        )
        #expect(wideUser.width == 900)
        #expect(wideUser.height == 760)

        let offscreen = NSRect(x: 2400, y: -200, width: 400, height: 500)
        let clamped = HudPanel.clampedWindowFrame(offscreen, in: mbpVisible)
        #expect(clamped.maxX <= mbpVisible.maxX - 16)
        #expect(clamped.minY >= mbpVisible.minY + 16)
    }

    @Test("HudDisplayMode toggles cleanly and persists via HudDisplayModeStore")
    func hudDisplayModeToggleAndPersistence() {
        let suiteName = "com.google.adk.computer-use.tests.hudmode.\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suiteName)!
        defer { defaults.removePersistentDomain(forName: suiteName) }

        #expect(HudDisplayModeStore.load(defaults: defaults) == .pill)
        #expect(HudDisplayMode.pill.toggled == .window)
        #expect(HudDisplayMode.window.toggled == .pill)

        HudDisplayModeStore.save(.window, defaults: defaults)
        #expect(HudDisplayModeStore.load(defaults: defaults) == .window)

        HudDisplayModeStore.save(.pill, defaults: defaults)
        #expect(HudDisplayModeStore.load(defaults: defaults) == .pill)
    }

    @Test("Dragging Window Mode down past collapse threshold snaps back to Floating Pill")
    func windowCollapseToPillThreshold() {
        #expect(HudPanel.shouldCollapseWindowToPill(height: 64) == true)
        #expect(HudPanel.shouldCollapseWindowToPill(height: 120) == true)
        #expect(HudPanel.shouldCollapseWindowToPill(height: 121) == false)
        #expect(HudPanel.shouldCollapseWindowToPill(height: 300) == false)
    }

    @Test("Floating Pill keeps exact free-drop position anywhere on screen without magnetic snapping")
    func floatingPillFreePlacementWithoutMagneticSnap() {
        let visible = NSRect(x: 0, y: 40, width: 1512, height: 902)
        let midDrop = NSRect(x: 612, y: 488, width: 220, height: 52)
        let kept = HudPanel.clampedFreePillFrame(midDrop, in: visible)
        #expect(kept == midDrop)

        let offscreen = NSRect(x: 1600, y: -40, width: 220, height: 52)
        let clamped = HudPanel.clampedFreePillFrame(offscreen, in: visible)
        #expect(clamped.maxX == visible.maxX - HudPanel.freePillEdgeInset)
        #expect(clamped.minY == visible.minY + HudPanel.freePillEdgeInset)
    }

    @Test("Dropping pill at the right or left edge and resizing causes 0pt horizontal jump")
    func edgeDropFollowedByResizeHasZeroHorizontalJump() {
        let visible = NSRect(x: 0, y: 40, width: 1512, height: 902)

        // Drop past the right edge: clampedFreePillFrame and clampedPillFrame share freePillEdgeInset.
        let droppedRight = HudPanel.clampedFreePillFrame(
            NSRect(x: 1450, y: 820, width: 240, height: 56),
            in: visible
        )
        #expect(droppedRight.maxX == visible.maxX - HudPanel.freePillEdgeInset)

        let rightAnchorX = HudSnapAnchor.topRight.horizontalAnchorX(for: droppedRight)
        let expandedRight = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 472, height: 280),
            anchor: .topRight,
            anchorX: rightAnchorX,
            anchorEdgeY: droppedRight.maxY,
            visibleFrame: visible
        )
        #expect(expandedRight.maxX == droppedRight.maxX)
        #expect(expandedRight.maxY == droppedRight.maxY)

        let shrunkRight = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 210, height: 56),
            anchor: .topRight,
            anchorX: rightAnchorX,
            anchorEdgeY: droppedRight.maxY,
            visibleFrame: visible
        )
        #expect(shrunkRight.maxX == droppedRight.maxX)

        // Drop past the left edge: resizing preserves minX with 0pt horizontal jump.
        let droppedLeft = HudPanel.clampedFreePillFrame(
            NSRect(x: -40, y: 820, width: 240, height: 56),
            in: visible
        )
        #expect(droppedLeft.minX == visible.minX + HudPanel.freePillEdgeInset)

        let leftAnchorX = HudSnapAnchor.topLeft.horizontalAnchorX(for: droppedLeft)
        let expandedLeft = HudPanel.clampedPillFrame(
            requestedSize: CGSize(width: 472, height: 280),
            anchor: .topLeft,
            anchorX: leftAnchorX,
            anchorEdgeY: droppedLeft.maxY,
            visibleFrame: visible
        )
        #expect(expandedLeft.minX == droppedLeft.minX)
        #expect(expandedLeft.maxY == droppedLeft.maxY)
    }

    @Test("OverlayWindow and HudPanel stay strictly below macOS TCC modalPanel level to prevent Allow/Don't Allow click occlusion")
    func overlayAndHudWindowLevelsStayBelowTCCModalPanel() {
        let floating = Int(CGWindowLevelForKey(.floatingWindow))
        let modalPanel = Int(CGWindowLevelForKey(.modalPanelWindow))
        #expect(OverlayManager.overlayWindowLevel.rawValue >= floating)
        #expect(HudPanel.hudWindowLevel.rawValue > OverlayManager.overlayWindowLevel.rawValue)
        #expect(HudPanel.hudWindowLevel.rawValue < modalPanel)

        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"add_annotation","annotation":{"id":"a1"}}"#) == .show)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"show_numbers","badges":[{"id":"1","x":100,"y":100}]}"#) == .show)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"show_numbers","badges":[]}"#) == .unchanged)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"clear","include_pinned":true}"#) == .hide)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"clear"}"#) == .unchanged)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"clear","ids":["a1"]}"#) == .unchanged)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"snapshot","snapshot":{"annotations":[],"cards":[]}}"#) == .hide)
        #expect(OverlayManager.classifyOverlayContentTransition(jsonString: #"{"type":"snapshot","snapshot":{"annotations":[{"id":"a1"}],"cards":[]}}"#) == .show)
    }
}
