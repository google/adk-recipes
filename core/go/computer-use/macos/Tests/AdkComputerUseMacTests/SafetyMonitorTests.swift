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

import Carbon
import CoreGraphics
import Foundation
import Testing
@testable import AdkComputerUseMac

@Suite("SafetyMonitor Turn-Start Grace & Synthetic Pointer Anchor Tests")
struct SafetyMonitorTests {

    @MainActor
    private func waitForSafetyState(
        _ monitor: SafetyMonitor,
        expected: SafetyState,
        maxTicks: Int = 20
    ) async {
        for _ in 0..<maxTicks {
            if monitor.currentStatus.state == expected {
                return
            }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(5))
        }
    }

    @Test("setAgentActing(false -> true) clears stale pending moves, suppresses grace jitter, and yields after grace")
    @MainActor
    func setAgentActingTransitionResetsAnchorsAndAppliesGrace() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(false)

        let t0 = ProcessInfo.processInfo.systemUptime
        // Establish an idle anchor and queue an exceeding physical mouse move right before acting begins.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 - 0.02
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 350, y: 350),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 - 0.01
        )

        // Transition false -> true must clear stale anchors/pending moves and open the 0.60s grace window.
        monitor.setAgentActing(true)
        monitor.setAgentExecutingOSInput(true)
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .active)

        // Large cursor drift off the composer during grace re-anchors instead of yielding.
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 420, y: 420),
                timestamp: t0 + 0.15
            ) == false
        )
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 460, y: 460),
                timestamp: t0 + 0.30
            ) == false
        )
        #expect(monitor.currentStatus.state == .active)

        // After grace expires, small jitter around the re-anchored point does not yield.
        let afterGrace = t0 + SafetyMonitor.turnStartMouseGraceSeconds + 0.40
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 464, y: 460),
                timestamp: afterGrace
            ) == false
        )

        // Redundant setAgentActing(true) while already acting must NOT reset anchors or re-open grace.
        monitor.setAgentActing(true)

        // An intentional physical move after grace yields immediately while executing OS input.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 530, y: 460),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace + 0.05
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_move")
    }

    @Test("noteUserCommandSubmitted and composer blur grant mouse-move grace without delaying explicit takeover")
    @MainActor
    func commandSubmitAndComposerBlurGraceKeepsExplicitInputInstant() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)

        // 1. Composer submit resets anchors and suppresses mouse-move self-cancel during grace.
        monitor.noteUserCommandSubmitted()
        let submitTs = ProcessInfo.processInfo.systemUptime
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 200, y: 200),
                timestamp: submitTs + 0.05
            ) == false
        )
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 280, y: 260),
                timestamp: submitTs + 0.15
            ) == false
        )
        #expect(monitor.currentStatus.state == .active)

        // 2. Composer blur (true -> false) also applies turn-start mouse-move grace.
        monitor.setComposerFocused(true)
        monitor.setComposerFocused(false)
        let blurTs = ProcessInfo.processInfo.systemUptime
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 400, y: 400),
                timestamp: blurTs + 0.10
            ) == false
        )
        #expect(monitor.currentStatus.state == .active)

        // 3. Physical left-click during grace yields immediately (zero delay).
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 300, y: 300),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: blurTs + 0.12
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_click")

        // 3b. Physical right-click during grace yields immediately with "mouse_click".
        monitor.resetToActive()
        monitor.noteUserCommandSubmitted()
        let rightClickTs = ProcessInfo.processInfo.systemUptime + 0.05
        monitor.handlePhysicalEvent(
            type: .rightMouseDown,
            location: CGPoint(x: 300, y: 300),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: rightClickTs
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_click")

        // 4. Physical scrollWheel during grace yields immediately.
        monitor.resetToActive()
        monitor.noteUserCommandSubmitted()
        let scrollTs = ProcessInfo.processInfo.systemUptime + 0.05
        monitor.handlePhysicalEvent(
            type: .scrollWheel,
            location: CGPoint(x: 300, y: 300),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: scrollTs
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "scroll")

        // 5. Physical keyDown during grace yields immediately.
        monitor.resetToActive()
        monitor.noteUserCommandSubmitted()
        let keyTs = ProcessInfo.processInfo.systemUptime + 0.05
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: CGPoint(x: 300, y: 300),
            keyCode: CGKeyCode(kVK_ANSI_A),
            flags: [],
            isAutorepeat: false,
            timestamp: keyTs
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "key_down")

        // 6. Esc x2 emergency stop during grace stops immediately.
        monitor.resetToActive()
        monitor.noteUserCommandSubmitted()
        let escTs = ProcessInfo.processInfo.systemUptime + 0.05
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: CGPoint(x: 300, y: 300),
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: escTs
        )
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: CGPoint(x: 300, y: 300),
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: escTs + 0.10
        )
        #expect(monitor.currentStatus.state == .stopped)
    }

    @Test("isPointerEventType covers all synthetic pointer event types and excludes keyboard events")
    func pointerEventTypeClassificationCoversAllPointerEvents() {
        let pointerTypes: [CGEventType] = [
            .mouseMoved,
            .leftMouseDragged,
            .rightMouseDragged,
            .otherMouseDragged,
            .leftMouseDown,
            .leftMouseUp,
            .rightMouseDown,
            .rightMouseUp,
            .otherMouseDown,
            .otherMouseUp,
            .scrollWheel,
        ]
        for type in pointerTypes {
            #expect(SafetyMonitor.isPointerEventType(type) == true)
        }

        let nonPointerTypes: [CGEventType] = [
            .keyDown,
            .keyUp,
            .flagsChanged,
        ]
        for type in nonPointerTypes {
            #expect(SafetyMonitor.isPointerEventType(type) == false)
        }
    }

    @Test("noteAgentPointerMove initializes anchors from nil and tracks subsequent agent hops")
    @MainActor
    func noteAgentPointerMoveSyncsAnchorsFromNilAndOnShift() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)

        // First synthetic pointer event after turn start (when _lastSeenPointerPoint == nil)
        // must initialize _lastPhysicalMousePoint and _initialDriftAnchorPoint to the agent point.
        monitor.noteAgentPointerMove(to: CGPoint(x: 800, y: 400))

        let afterGrace = ProcessInfo.processInfo.systemUptime + SafetyMonitor.turnStartMouseGraceSeconds + 0.40
        // Minor trackpad jitter at the agent's position must not exceed tolerance.
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 803, y: 400),
                timestamp: afterGrace
            ) == false
        )

        // Subsequent synthetic pointer jump (e.g. click, scroll, or CGWarpMouseCursorPosition)
        // shifts the anchors cleanly so jitter at the new location stays below tolerance.
        monitor.noteAgentPointerMove(to: CGPoint(x: 200, y: 150))
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 204, y: 152),
                timestamp: afterGrace + 0.05
            ) == false
        )

        // Minor bump up to 28px under .standard tolerance must not exceed threshold.
        #expect(PointerTolerance.sensitive.thresholdPx == 5.0)
        #expect(PointerTolerance.standard.thresholdPx == 28.0)
        #expect(PointerTolerance.controller.thresholdPx == 36.0)
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 220, y: 150),
                timestamp: afterGrace + 0.08
            ) == false
        )

        // Real physical movement > 28px away from the agent's location exceeds tolerance.
        #expect(
            monitor.evaluatePhysicalMouseMove(
                location: CGPoint(x: 250, y: 150),
                timestamp: afterGrace + 0.10
            ) == true
        )
    }

    @Test("drainPendingMouseMove ignores mouse moves timestamped before the active grace deadline")
    @MainActor
    func drainPendingMouseMoveDropsPreGraceQueuedMoves() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)
        monitor.setAgentExecutingOSInput(true)

        // Even if a pre-turn physical mouse event arrives after setAgentActing(true) with a
        // pre-grace timestamp, neither handlePhysicalEvent nor drainPendingMouseMove may yield.
        let staleTs = ProcessInfo.processInfo.systemUptime - 0.05
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: staleTs - 0.02
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 500, y: 500),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: staleTs
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .active)
    }

    @Test("mouse moves only auto-yield while executing OS input or within 2.0s after the last OS action")
    @MainActor
    func mouseMoveYieldRequiresExecutingOSInputOrRecentWindow() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)
        monitor.setAgentExecutingOSInput(false)

        let base = ProcessInfo.processInfo.systemUptime
        let afterGrace = base + SafetyMonitor.turnStartMouseGraceSeconds + 0.40

        // 1. Thinking-only (activeActionCount == 0, no OS input yet): passive mouse moves do NOT yield.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 320, y: 320),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace + 0.05
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .active)

        // 2. Entering OS input resets stale pre-action anchors (first move re-anchors cleanly),
        // then a physical move > 28px yields with lastYieldReason == "mouse_move".
        monitor.setAgentExecutingOSInput(true)
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 500, y: 500),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace + 0.10
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .active)

        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 540, y: 500),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace + 0.15
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_move")

        // 3. Within recentOSInputWindowSeconds (2.0s) after OS input ends, >28px move yields.
        monitor.resetToActive()
        monitor.setAgentExecutingOSInput(false)
        let withinWindow = ProcessInfo.processInfo.systemUptime + SafetyMonitor.turnStartMouseGraceSeconds + 0.40
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: withinWindow
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 150, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: withinWindow + 0.05
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_move")

        // 4. Past recentOSInputWindowSeconds (2.0s) after OS input ends, mouse move does NOT yield.
        monitor.resetToActive()
        let pastWindow = ProcessInfo.processInfo.systemUptime + SafetyMonitor.recentOSInputWindowSeconds + 0.50
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: pastWindow
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 350, y: 350),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: pastWindow + 0.05
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .active)
    }

    @Test("sessionless acting turns support Esc x2 stop and physical yield without clearing stop state")
    @MainActor
    func sessionlessActingSupportsEscStopAndPhysicalYield() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        // Simulate POST /api/run or CLI turn where sessionActive == false, isAgentActing == true.
        monitor.setSessionActive(false)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        // 1. Physical click yields immediately even without a voice session.
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 250, y: 250),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.05
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_click")

        // A state frame reporting sessionActive=false while still acting must not clear .yielded.
        monitor.setSessionActive(false)
        #expect(monitor.currentStatus.state == .yielded)

        // 2. Esc x2 triggers emergency stop even without a voice session.
        monitor.resetToActive()
        let escTs = ProcessInfo.processInfo.systemUptime + 0.05
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: CGPoint(x: 250, y: 250),
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: escTs
        )
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: CGPoint(x: 250, y: 250),
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: escTs + 0.10
        )
        #expect(monitor.currentStatus.state == .stopped)

        // Neither sessionActive(false) while acting nor sessionActive(true) may silently clear .stopped.
        monitor.setSessionActive(false)
        #expect(monitor.currentStatus.state == .stopped)
        monitor.setSessionActive(true)
        #expect(monitor.currentStatus.state == .stopped)

        // Explicit resume via resetToActive() clears .stopped.
        monitor.resetToActive()
        #expect(monitor.currentStatus.state == .active)
    }

    @Test("back-to-back serial OS actions preserve accumulated user mouse movement")
    @MainActor
    func serialBatchOSInputPreservesAccumulatedUserMouseMovement() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)
        monitor.setAgentExecutingOSInput(true)

        let afterGrace = ProcessInfo.processInfo.systemUptime + SafetyMonitor.turnStartMouseGraceSeconds + 0.40
        // Establish anchor and accumulate 18px of user movement (below 28px threshold).
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 118, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace + 0.02
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .active)

        // End action 1 and start action 2 within recentOSInputWindowSeconds (still armed).
        monitor.setAgentExecutingOSInput(false)
        monitor.setAgentExecutingOSInput(true)

        // Additional 15px move reaches 33px total from original anchor (>28px) and yields.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 133, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: afterGrace + 0.05
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_move")
    }

    @Test("physical mouse drag yields immediately during grace and thinking")
    @MainActor
    func physicalMouseDragYieldsDuringGraceAndThinking() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)
        monitor.setAgentExecutingOSInput(false)

        let t0 = ProcessInfo.processInfo.systemUptime
        // In-progress left drag during the 0.60s grace window and while thinking-only yields immediately.
        monitor.handlePhysicalEvent(
            type: .leftMouseDragged,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.05
        )
        monitor.handlePhysicalEvent(
            type: .leftMouseDragged,
            location: CGPoint(x: 140, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.08
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_move")

        // Right drag during grace while thinking-only also yields immediately.
        monitor.resetToActive()
        monitor.noteUserCommandSubmitted()
        let t1 = ProcessInfo.processInfo.systemUptime
        monitor.handlePhysicalEvent(
            type: .rightMouseDragged,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t1 + 0.05
        )
        monitor.handlePhysicalEvent(
            type: .rightMouseDragged,
            location: CGPoint(x: 240, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t1 + 0.08
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentStatus.state == .yielded)
        #expect(monitor.lastYieldReason == "mouse_move")
    }

    @Test("5px fine cursor movement reports userActive without triggering 28px yield")
    @MainActor
    func fineCursorMovementTriggersUserActivityWithoutYielding() {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)
        monitor.setAgentExecutingOSInput(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        // Sub-jitter 2px move must not report userActive.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 100, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.02
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 102, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.04
        )
        #expect(monitor.currentUserActivitySnapshot().userActive == false)
        #expect(monitor.currentStatus.state == .active)

        // 5px move (>4px jitter threshold, <=28px standard yield threshold) during grace reports userActive=true without yielding.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 105, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.06
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentUserActivitySnapshot().userActive == true)
        #expect(monitor.currentUserActivitySnapshot().pointerOnly == true)
        #expect(monitor.currentStatus.state == .active)

        // A click or key press immediately upgrades pointerOnly -> false.
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: CGPoint(x: 105, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.08
        )
        #expect(monitor.currentUserActivitySnapshot().userActive == true)
        #expect(monitor.currentUserActivitySnapshot().pointerOnly == false)

        // Moving the mouse >= 0.5s after the last click/key transitions pointerOnly back to true.
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 112, y: 100),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.65
        )
        monitor.drainPendingMouseMove()
        #expect(monitor.currentUserActivitySnapshot().userActive == true)
        #expect(monitor.currentUserActivitySnapshot().pointerOnly == true)
    }

    @Test("Passive mouse movement after acting stops does not indefinitely hold post-click yield")
    @MainActor
    func passiveMouseMoveAfterActingStopsDoesNotExtendPostClickYield() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        // User clicks Next Question during acting -> yields.
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 300, y: 300),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0
        )
        try? await Task.sleep(for: .milliseconds(30))
        #expect(monitor.currentStatus.state == .yielded)

        // Agent stops acting; user keeps moving the mouse > 28px while reading the new page.
        monitor.setAgentActing(false)
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 300, y: 300),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.60
        )
        monitor.handlePhysicalEvent(
            type: .mouseMoved,
            location: CGPoint(x: 420, y: 300),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.70
        )
        monitor.drainPendingMouseMove()

        // After userIdleResumeSeconds (1.5s) from the click, state resumes to .active despite passive moves.
        try? await Task.sleep(for: .milliseconds(1650))
        #expect(monitor.currentStatus.state == .active)
    }

    @Test("Esc x2 while acting followed by setSessionActive(false) clears stopped once acting ends")
    @MainActor
    func escDoublePressMidActionClearsStoppedWhenActingEnds() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        var emittedStates: [SafetyState] = []
        monitor.onSafetyStatusChanged = { status in
            emittedStates.append(status.state)
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        // Esc x2 while acting -> transitions to .stopped.
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: .zero,
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: t0
        )
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: .zero,
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.15
        )
        await waitForSafetyState(monitor, expected: .stopped)
        #expect(monitor.currentStatus.state == .stopped)

        // Session ends while the agent is still unwinding its active step:
        // state MUST stay .stopped while acting so in-flight OS actions still abort.
        monitor.setSessionActive(false)
        #expect(monitor.currentStatus.state == .stopped)

        // Once acting ends, pending clear must reset .stopped -> .active and emit status.
        monitor.setAgentActing(false)
        #expect(monitor.currentStatus.state == .active)
        #expect(emittedStates.last == .active)

        // Starting a fresh session keeps state .active (never permanently stuck .stopped).
        monitor.setSessionActive(true)
        #expect(monitor.currentStatus.state == .active)
    }

    @Test("Esc x2 while acting without session still reaches stopped after first Esc yield ends acting")
    @MainActor
    func escDoublePressWithoutSessionAfterYieldClearsActingReachesStopped() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        var emergencyStops = 0
        monitor.onEmergencyStop = {
            emergencyStops += 1
        }

        // Acting without an active Live session (e.g. text command / background watcher).
        monitor.setSessionActive(false)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        // First Esc records _lastEscTime and triggers yield.
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: .zero,
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: t0
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)

        // Yield aborts acting without a session; clearing .yielded must preserve _lastEscTime.
        monitor.setSessionActive(false)
        monitor.setAgentActing(false)
        #expect(monitor.currentStatus.state == .active)

        // Second Esc 150ms later must still transition to .stopped and fire onEmergencyStop.
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: .zero,
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.15
        )
        await waitForSafetyState(monitor, expected: .stopped)
        for _ in 0..<20 {
            if emergencyStops > 0 {
                break
            }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(5))
        }
        #expect(monitor.currentStatus.state == .stopped)
        #expect(emergencyStops == 1)
    }

    @Test("Synthetic clicks from other local processes are never treated as physical approval")
    @MainActor
    func syntheticClicksFromOtherLocalProcessesNeverAuthorizePhysicalApproval() async {
        // Pure event-source classifier checks.
        #expect(
            SafetyMonitor.isHardwareHIDEventSource(
                sourceUnixProcessID: 0,
                sourceStateID: Int64(CGEventSourceStateID.hidSystemState.rawValue)
            ) == true
        )
        #expect(
            SafetyMonitor.isHardwareHIDEventSource(
                sourceUnixProcessID: 0,
                sourceStateID: Int64(CGEventSourceStateID.combinedSessionState.rawValue)
            ) == true
        )
        #expect(
            SafetyMonitor.isHardwareHIDEventSource(
                sourceUnixProcessID: 4321,
                sourceStateID: Int64(CGEventSourceStateID.combinedSessionState.rawValue)
            ) == false
        )
        #expect(
            SafetyMonitor.isHardwareHIDEventSource(
                sourceUnixProcessID: 0,
                sourceStateID: Int64(CGEventSourceStateID.privateState.rawValue)
            ) == false
        )

        let monitor = SafetyMonitor()
        defer { monitor.stop() }
        monitor.setSafetyGateActive(true)

        var downCount = 0
        var upCount = 0
        monitor.onPhysicalMouseDown = { _, _ in downCount += 1 }
        monitor.onPhysicalMouseUp = { _, _ in upCount += 1 }

        let t0 = ProcessInfo.processInfo.systemUptime
        // Synthetic click from another local process (isHardwareHID: false) must NOT trigger approval callbacks.
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0,
            isHardwareHID: false
        )
        monitor.handlePhysicalEvent(
            type: .leftMouseUp,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.02,
            isHardwareHID: false
        )
        for _ in 0..<10 {
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(5))
        }
        #expect(downCount == 0)
        #expect(upCount == 0)

        // Genuine hardware HID click (isHardwareHID: true) MUST trigger approval callbacks.
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.05,
            isHardwareHID: true
        )
        monitor.handlePhysicalEvent(
            type: .leftMouseUp,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.07,
            isHardwareHID: true
        )
        for _ in 0..<20 {
            if downCount == 1 && upCount == 1 { break }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(5))
        }
        #expect(downCount == 1)
        #expect(upCount == 1)
    }

    @Test("Secure Event Input Carbon Esc fallback registers only when acting and triggers Esc x2 emergency stop")
    @MainActor
    func secureInputEscapeHotKeyPredicateAndDoublePressEmergencyStop() async {
        // Never swallow normal Esc when Secure Input is off or while idle (not acting).
        #expect(
            SafetyMonitor.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: false,
                isAgentActing: true,
                hasPendingEscapeWindow: false,
                isComposerFocused: false,
                state: .active
            ) == false
        )
        #expect(
            SafetyMonitor.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: true,
                isAgentActing: false,
                hasPendingEscapeWindow: false,
                isComposerFocused: false,
                state: .active
            ) == false
        )
        // Registers while Secure Input is active AND agent is acting (or completing Esc x2 window).
        #expect(
            SafetyMonitor.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: true,
                isAgentActing: true,
                hasPendingEscapeWindow: false,
                isComposerFocused: false,
                state: .active
            ) == true
        )
        #expect(
            SafetyMonitor.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: true,
                isAgentActing: false,
                hasPendingEscapeWindow: true,
                isComposerFocused: false,
                state: .yielded
            ) == true
        )
        // Unregisters when composer is focused or once already .stopped.
        #expect(
            SafetyMonitor.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: true,
                isAgentActing: true,
                hasPendingEscapeWindow: false,
                isComposerFocused: true,
                state: .active
            ) == false
        )
        #expect(
            SafetyMonitor.shouldRegisterSecureInputEscapeHotKey(
                secureInputEnabled: true,
                isAgentActing: true,
                hasPendingEscapeWindow: false,
                isComposerFocused: false,
                state: .stopped
            ) == false
        )

        let monitor = SafetyMonitor()
        defer {
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        var emergencyStops = 0
        monitor.onEmergencyStop = { emergencyStops += 1 }
        monitor.setSessionActive(true)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        // If Secure Input already turned off, Carbon duplicate must be ignored.
        monitor.handleCarbonEscapeHotKey(timestamp: t0, secureInputEnabled: false)
        #expect(monitor.currentStatus.state == .active)

        // Two Esc presses via Carbon fallback while Secure Input is active -> .stopped + emergency stop.
        monitor.handleCarbonEscapeHotKey(timestamp: t0 + 0.10, secureInputEnabled: true)
        #expect(monitor.currentStatus.state == .yielded)
        monitor.handleCarbonEscapeHotKey(timestamp: t0 + 0.25, secureInputEnabled: true)
        await waitForSafetyState(monitor, expected: .stopped)
        for _ in 0..<20 {
            if emergencyStops > 0 { break }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(5))
        }
        #expect(monitor.currentStatus.state == .stopped)
        #expect(emergencyStops == 1)
    }

    @Test("Secure Input transitions emit both onSafetyStatusChanged and onUserActivityChanged (os:user_idle)")
    @MainActor
    func secureInputChangesEmitBothSafetyStatusAndUserActivity() {
        let monitor = SafetyMonitor()
        defer { monitor.stop() }

        var emittedSafety: [Bool] = []
        var emittedActivity: [Bool] = []
        monitor.onSafetyStatusChanged = { status in
            emittedSafety.append(status.secureInputEnabled)
        }
        monitor.onUserActivityChanged = { snapshot in
            emittedActivity.append(snapshot.secureInput)
        }

        let t0 = ProcessInfo.processInfo.systemUptime
        monitor.applySystemSecurityState(secureInputEnabled: true, now: t0)
        #expect(emittedSafety == [true])
        #expect(emittedActivity == [true])

        // Carbon hotkey seeing Secure Input ended must emit BOTH callbacks so Go server sees secure_input=false.
        monitor.handleCarbonEscapeHotKey(timestamp: t0 + 0.10, secureInputEnabled: false)
        #expect(emittedSafety == [true, false])
        #expect(emittedActivity == [true, false])
    }

    @Test("Physical mouse_move keeps extending yield idle timer while soft-yield paused")
    @MainActor
    func mouseMoveExtendsYieldWhileTurnPausedForYield() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setTurnPausedForYield(false)
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        monitor.setSessionActive(true)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)

        // Server transitions to mode == "paused": acting is false, soft-yield pause is true.
        monitor.setAgentActing(false)
        monitor.setTurnPausedForYield(true)

        // Keep moving the mouse across > 1.8s (exceeding userIdleResumeSeconds == 1.5s).
        for step in 1...6 {
            try? await Task.sleep(for: .milliseconds(300))
            let ts = ProcessInfo.processInfo.systemUptime
            monitor.handlePhysicalEvent(
                type: .mouseMoved,
                location: CGPoint(x: 200 + CGFloat(step * 60), y: 200),
                keyCode: 0,
                flags: [],
                isAutorepeat: false,
                timestamp: ts
            )
            monitor.drainPendingMouseMove()
        }
        #expect(monitor.currentStatus.state == .yielded)
    }

    @Test("setSessionActive(false) preserves .yielded while soft-yield paused and clears once pause ends")
    @MainActor
    func setSessionActiveFalsePreservesYieldWhileTurnPausedForYield() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setTurnPausedForYield(false)
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        // Typed/API turn without a voice session (`session_active == false`).
        monitor.setSessionActive(false)
        monitor.setAgentActing(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        monitor.handlePhysicalEvent(
            type: .leftMouseDown,
            location: CGPoint(x: 200, y: 200),
            keyCode: 0,
            flags: [],
            isAutorepeat: false,
            timestamp: t0
        )
        await waitForSafetyState(monitor, expected: .yielded)
        #expect(monitor.currentStatus.state == .yielded)

        // State frame arrives with soft_yield_active=true, session_active=false, mode="paused".
        monitor.setTurnPausedForYield(true)
        monitor.setSessionActive(false)
        monitor.setAgentActing(false)
        #expect(monitor.currentStatus.state == .yielded)

        // Subsequent state frame with session_active=false while not acting must still preserve .yielded.
        monitor.setSessionActive(false)
        #expect(monitor.currentStatus.state == .yielded)

        // Physical mouse movement keeps extending yield past userIdleResumeSeconds (1.5s).
        for step in 1...6 {
            try? await Task.sleep(for: .milliseconds(300))
            let ts = ProcessInfo.processInfo.systemUptime
            monitor.handlePhysicalEvent(
                type: .mouseMoved,
                location: CGPoint(x: 200 + CGFloat(step * 60), y: 200),
                keyCode: 0,
                flags: [],
                isAutorepeat: false,
                timestamp: ts
            )
            monitor.drainPendingMouseMove()
        }
        #expect(monitor.currentStatus.state == .yielded)

        // Ending soft-yield pause clears the deferred .yielded state cleanly to .active.
        monitor.setTurnPausedForYield(false)
        #expect(monitor.currentStatus.state == .active)
    }

    @Test("Esc x2 while soft-yield paused without session triggers emergency stop")
    @MainActor
    func escDoublePressWhileSoftYieldPausedWithoutSessionTriggersEmergencyStop() async {
        let monitor = SafetyMonitor()
        defer {
            monitor.setTurnPausedForYield(false)
            monitor.setAgentActing(false)
            monitor.setSessionActive(false)
            monitor.stop()
        }

        var emergencyStops = 0
        monitor.onEmergencyStop = {
            emergencyStops += 1
        }

        monitor.setSessionActive(false)
        monitor.setAgentActing(false)
        monitor.setTurnPausedForYield(true)

        let t0 = ProcessInfo.processInfo.systemUptime
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: .zero,
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: t0
        )
        monitor.handlePhysicalEvent(
            type: .keyDown,
            location: .zero,
            keyCode: CGKeyCode(kVK_Escape),
            flags: [],
            isAutorepeat: false,
            timestamp: t0 + 0.15
        )
        await waitForSafetyState(monitor, expected: .stopped)
        for _ in 0..<20 {
            if emergencyStops > 0 {
                break
            }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(5))
        }
        #expect(monitor.currentStatus.state == .stopped)
        #expect(emergencyStops == 1)

        // Ending soft-yield pause must not clear a fresh .stopped state back to .active.
        monitor.setTurnPausedForYield(false)
        #expect(monitor.currentStatus.state == .stopped)
    }
}
