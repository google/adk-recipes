// swift-tools-version: 5.9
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
import PackageDescription

private let cltFrameworksPath = "/Library/Developer/CommandLineTools/Library/Developer/Frameworks"
private let cltUsrLibPath = "/Library/Developer/CommandLineTools/Library/Developer/usr/lib"
private let hasCLTSwiftTesting = FileManager.default.fileExists(atPath: "\(cltFrameworksPath)/Testing.framework")

let testSwiftSettings: [SwiftSetting] = hasCLTSwiftTesting
    ? [.unsafeFlags(["-F", cltFrameworksPath])]
    : []
let testLinkerSettings: [LinkerSetting] = hasCLTSwiftTesting
    ? [.unsafeFlags([
        "-F", cltFrameworksPath,
        "-Xlinker", "-rpath", "-Xlinker", cltFrameworksPath,
        "-Xlinker", "-rpath", "-Xlinker", cltUsrLibPath,
    ])]
    : []

let package = Package(
    name: "AdkComputerUseMac",
    platforms: [
        .macOS(.v14)
    ],
    products: [
        .executable(name: "AdkComputerUseMac", targets: ["AdkComputerUseMac"])
    ],
    dependencies: [],
    targets: [
        .executableTarget(
            name: "AdkComputerUseMac",
            path: "Sources/AdkComputerUseMac",
            linkerSettings: [
                .linkedFramework("AppKit"),
                .linkedFramework("SwiftUI"),
                .linkedFramework("WebKit"),
                .linkedFramework("ScreenCaptureKit"),
                .linkedFramework("AVFoundation"),
                .linkedFramework("Carbon"),
                .linkedFramework("Security"),
                .linkedFramework("CoreGraphics"),
                .linkedFramework("CoreImage"),
                .linkedFramework("ApplicationServices"),
                .linkedFramework("CryptoKit"),
                .linkedFramework("ImageIO"),
                .linkedFramework("UniformTypeIdentifiers"),
                .linkedFramework("CoreMedia"),
                .linkedFramework("CoreVideo"),
                .linkedFramework("QuartzCore")
            ]
        ),
        .testTarget(
            name: "AdkComputerUseMacTests",
            dependencies: ["AdkComputerUseMac"],
            path: "Tests/AdkComputerUseMacTests",
            swiftSettings: testSwiftSettings,
            linkerSettings: testLinkerSettings
        )
    ]
)
