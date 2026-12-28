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
import Testing
@testable import AdkComputerUseMac

@Suite("Status Bar Action Speed Menu Tests")
struct StatusBarSpeedMenuTests {

    @Test("StatusBarSnapshot defaults actionSpeed to fast and preserves explicit overrides")
    func statusBarSnapshotActionSpeed() {
        let defaultSnap = StatusBarSnapshot(
            state: .ready,
            isHudVisible: false,
            isVoiceActive: false,
            allPermissionsGranted: true
        )
        #expect(defaultSnap.actionSpeed == .fast)

        let balancedSnap = StatusBarSnapshot(
            state: .acting,
            isHudVisible: true,
            isVoiceActive: true,
            allPermissionsGranted: true,
            displayMode: .window,
            actionSpeed: .balanced
        )
        #expect(balancedSnap.actionSpeed == .balanced)
        #expect(defaultSnap != balancedSnap)
    }

    @Test("StatusBarController formats action speed labels consistently")
    @MainActor
    func statusBarSpeedTitles() {
        #expect(StatusBarController.actionSpeedTitle(.fast) == "Fast")
        #expect(StatusBarController.actionSpeedTitle(.balanced) == "Balanced")
        #expect(StatusBarController.actionSpeedTitle(.deliberate) == "Slow")

        #expect(StatusBarController.speedMenuTitle(.fast) == "Speed: Fast")
        #expect(StatusBarController.speedMenuTitle(.balanced) == "Speed: Balanced")
        #expect(StatusBarController.speedMenuTitle(.deliberate) == "Speed: Slow")
    }

    @Test("HostClient defaultActionSpeed matches server default fast")
    @MainActor
    func hostClientDefaultActionSpeedIsFast() throws {
        let url = try #require(URL(string: "http://127.0.0.1:18787"))
        let client = HostClient(serverURL: url, keychain: KeychainStore())
        #expect(client.defaultActionSpeed == .fast)
    }
}
