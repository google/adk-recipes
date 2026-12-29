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
import Foundation
import Vision

/// Single OCR candidate hit on ADK Computer Use's normalized 0..1000 grid.
struct TextSnapCandidate: Sendable, Equatable {
    let x: Int
    let y: Int
    let matchedText: String
    let confidence: Float
    let quadrant: String
}

/// Result of on-device Vision OCR text snapping on ADK Computer Use's normalized 0..1000 grid.
struct TextSnapResult: Sendable, Equatable {
    let found: Bool
    let x: Int
    let y: Int
    let matchedText: String
    let confidence: Float
    let latencyMs: Double
    let candidates: [TextSnapCandidate]

    init(
        found: Bool = true,
        x: Int,
        y: Int,
        matchedText: String,
        confidence: Float,
        latencyMs: Double,
        candidates: [TextSnapCandidate] = []
    ) {
        self.found = found
        self.x = x
        self.y = y
        self.matchedText = matchedText
        self.confidence = confidence
        self.latencyMs = latencyMs
        self.candidates = candidates
    }
}

/// Fast local text locator backed by Apple's built-in Vision framework.
/// Returns `nil` when no confident unambiguous match exists so the server falls
/// back to cloud `precision_locate`.
enum TextSnapper {
    static let minimumConfidence: Float = 0.65

    private static let controlSuffixes: [String] = [
        " button",
        " tab",
        " link",
        " icon",
        " toggle",
    ]

    private static let leadingIconGlyphRegex: NSRegularExpression = {
        // swiftlint:disable:next force_try
        try! NSRegularExpression(
            pattern: #"^(?:ii|ll|il|li|1|\|{1,2}|\[|\])$"#,
            options: [.caseInsensitive]
        )
    }()

    private enum MatchTier: Int, Comparable {
        case substring = 1
        case word = 2
        case exactStripped = 3
        case exact = 4

        static func < (lhs: MatchTier, rhs: MatchTier) -> Bool {
            lhs.rawValue < rhs.rawValue
        }
    }

    private struct CandidateHit {
        let tier: MatchTier
        let boundingBox: CGRect
        let matchedText: String
        let confidence: Float
    }

    private struct CachedObservation {
        let sourceText: String
        let contentRange: Range<String.Index>
        let boundingBox: CGRect
        let confidence: Float
        let candidate: VNRecognizedText
    }

    private final class OCRCache: @unchecked Sendable {
        private let lock = NSLock()
        private var cachedImageId: ObjectIdentifier?
        private var cachedImage: CGImage?
        private var cachedObservations: [CachedObservation]?
        private var didPrewarm: Bool = false

        func claimPrewarm() -> Bool {
            lock.lock()
            defer { lock.unlock() }
            guard !didPrewarm else { return false }
            didPrewarm = true
            return true
        }

        func lookup(for image: CGImage) -> [CachedObservation]? {
            let id = ObjectIdentifier(image)
            lock.lock()
            defer { lock.unlock() }
            guard cachedImageId == id else { return nil }
            return cachedObservations
        }

        func store(_ observations: [CachedObservation], for image: CGImage) {
            let id = ObjectIdentifier(image)
            lock.lock()
            cachedImageId = id
            cachedImage = image
            cachedObservations = observations
            lock.unlock()
        }
    }

    private static let cache = OCRCache()

    /// Runs a tiny 32x32 blank image through fast Vision OCR once to load Vision models
    /// off the critical path.
    static func prewarm() {
        guard cache.claimPrewarm() else { return }

        let width = 32
        let height = 32
        guard let ctx = CGContext(
            data: nil,
            width: width,
            height: height,
            bitsPerComponent: 8,
            bytesPerRow: width * 4,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ),
        let blank = ctx.makeImage()
        else {
            return
        }

        let request = VNRecognizeTextRequest()
        request.recognitionLevel = .fast
        request.usesLanguageCorrection = false
        let handler = VNImageRequestHandler(cgImage: blank, options: [:])
        try? handler.perform([request])
    }

    /// Locates `query` in `image` using fast Vision OCR and returns its center on
    /// ADK Computer Use's top-left `0..1000` normalized grid, or `nil` if not found or ambiguous.
    static func locateText(_ query: String, in image: CGImage) -> TextSnapResult? {
        let baseQuery = normalizeText(query)
        guard !baseQuery.isEmpty else { return nil }
        let fullQuery = stripLeadingThe(baseQuery)
        guard !fullQuery.isEmpty else { return nil }
        let strippedQuery = stripTrailingControlSuffix(fullQuery)

        let startTime = ProcessInfo.processInfo.systemUptime

        let cachedEntries: [CachedObservation]
        if let existing = cache.lookup(for: image) {
            cachedEntries = existing
        } else {
            let request = VNRecognizeTextRequest()
            request.recognitionLevel = .fast
            request.usesLanguageCorrection = false

            let handler = VNImageRequestHandler(cgImage: image, options: [:])
            do {
                try handler.perform([request])
            } catch {
                return nil
            }

            let rawObservations = request.results ?? []
            var extracted: [CachedObservation] = []
            extracted.reserveCapacity(rawObservations.count)
            for observation in rawObservations {
                guard let candidate = observation.topCandidates(1).first else {
                    continue
                }
                let rawString = candidate.string
                if candidate.confidence >= minimumConfidence {
                    extracted.append(
                        CachedObservation(
                            sourceText: rawString,
                            contentRange: rawString.startIndex..<rawString.endIndex,
                            boundingBox: observation.boundingBox,
                            confidence: candidate.confidence,
                            candidate: candidate
                        )
                    )
                } else if let cleanedRange = rangeAfterStrippingLeadingIconGlyph(
                    in: rawString,
                    confidence: candidate.confidence
                ) {
                    let tightBox = (try? candidate.boundingBox(for: cleanedRange)?.boundingBox)
                        ?? observation.boundingBox
                    extracted.append(
                        CachedObservation(
                            sourceText: rawString,
                            contentRange: cleanedRange,
                            boundingBox: tightBox,
                            confidence: candidate.confidence,
                            candidate: candidate
                        )
                    )
                }
            }
            cache.store(extracted, for: image)
            cachedEntries = extracted
        }

        guard !cachedEntries.isEmpty else {
            return nil
        }

        var hits: [CandidateHit] = []
        for entry in cachedEntries {
            let viewText = String(entry.sourceText[entry.contentRange])
            let normalizedText = normalizeText(viewText)
            guard !normalizedText.isEmpty else { continue }

            if normalizedText == fullQuery {
                hits.append(
                    CandidateHit(
                        tier: .exact,
                        boundingBox: entry.boundingBox,
                        matchedText: viewText,
                        confidence: entry.confidence
                    )
                )
                continue
            }

            if strippedQuery != fullQuery, !strippedQuery.isEmpty, normalizedText == strippedQuery {
                hits.append(
                    CandidateHit(
                        tier: .exactStripped,
                        boundingBox: entry.boundingBox,
                        matchedText: viewText,
                        confidence: entry.confidence
                    )
                )
                continue
            }

            // Scan case-insensitive ranges inside the source candidate's contentRange
            // so tight per-word Vision bounding boxes can be extracted for toolbar lines.
            var ranges = findCaseInsensitiveRanges(
                of: fullQuery,
                in: entry.sourceText,
                searchRange: entry.contentRange
            )
            if ranges.isEmpty, strippedQuery != fullQuery, !strippedQuery.isEmpty {
                ranges = findCaseInsensitiveRanges(
                    of: strippedQuery,
                    in: entry.sourceText,
                    searchRange: entry.contentRange
                )
            }
            for range in ranges {
                let tier: MatchTier = isWholeWordMatch(range, in: entry.sourceText, bounds: entry.contentRange)
                    ? .word
                    : .substring
                let box = (try? entry.candidate.boundingBox(for: range)?.boundingBox)
                    ?? entry.boundingBox
                hits.append(
                    CandidateHit(
                        tier: tier,
                        boundingBox: box,
                        matchedText: String(entry.sourceText[range]),
                        confidence: entry.confidence
                    )
                )
            }
        }

        guard let bestTier = hits.map(\.tier).max() else {
            return nil
        }
        let bestHits = hits.filter { $0.tier == bestTier }
        let latencyMs = (ProcessInfo.processInfo.systemUptime - startTime) * 1000.0
        // When 2..6 equal-score hits exist, return candidates so the server can
        // disambiguate them via low-latency Decisions API (~200ms) instead of a full VLM call.
        if bestHits.count > 1 {
            guard bestHits.count <= 6 else { return nil }
            let mapped: [TextSnapCandidate] = bestHits.map { hit in
                let cx = min(max(Double(hit.boundingBox.midX), 0.0), 1.0)
                let cy = min(max(Double(hit.boundingBox.midY), 0.0), 1.0)
                let nx = min(max(Int((cx * 1000.0).rounded()), 0), 1000)
                let ny = min(max(Int(((1.0 - cy) * 1000.0).rounded()), 0), 1000)
                return TextSnapCandidate(
                    x: nx,
                    y: ny,
                    matchedText: hit.matchedText,
                    confidence: hit.confidence,
                    quadrant: quadrantLabel(x: nx, y: ny)
                )
            }.sorted { ($0.y, $0.x) < ($1.y, $1.x) }
            return TextSnapResult(
                found: false,
                x: 0,
                y: 0,
                matchedText: "",
                confidence: 0,
                latencyMs: latencyMs,
                candidates: mapped
            )
        }
        guard let winner = bestHits.first else {
            return nil
        }

        // Convert Vision bottom-left [0,1] bounding box center to ADK Computer Use top-left 0..1000 grid.
        let clampedMidX = min(max(Double(winner.boundingBox.midX), 0.0), 1.0)
        let clampedMidY = min(max(Double(winner.boundingBox.midY), 0.0), 1.0)
        let normX = Int((clampedMidX * 1000.0).rounded())
        let normY = Int(((1.0 - clampedMidY) * 1000.0).rounded())

        return TextSnapResult(
            found: true,
            x: min(max(normX, 0), 1000),
            y: min(max(normY, 0), 1000),
            matchedText: winner.matchedText,
            confidence: winner.confidence,
            latencyMs: latencyMs
        )
    }

    private static func quadrantLabel(x: Int, y: Int) -> String {
        let v = y < 333 ? "top" : (y < 667 ? "middle" : "bottom")
        let h = x < 333 ? "left" : (x < 667 ? "center" : "right")
        return "\(v)-\(h)"
    }

    private static func normalizeText(_ raw: String) -> String {
        let components = raw
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .components(separatedBy: .whitespacesAndNewlines)
            .filter { !$0.isEmpty }
        return components.joined(separator: " ").lowercased()
    }

    private static func stripLeadingThe(_ text: String) -> String {
        guard text.hasPrefix("the ") else { return text }
        let remainder = String(text.dropFirst(4)).trimmingCharacters(in: .whitespaces)
        return remainder.isEmpty ? text : remainder
    }

    private static func stripTrailingControlSuffix(_ text: String) -> String {
        for suffix in controlSuffixes where text.hasSuffix(suffix) {
            let remainder = String(text.dropLast(suffix.count)).trimmingCharacters(in: .whitespaces)
            if !remainder.isEmpty {
                return remainder
            }
        }
        return text
    }

    /// Strips a leading low-confidence icon-glyph artifact (`/^(?:ii|ll|il|li|1|\||\[|\])$/i`
    /// when `confidence < 0.65`) from a multi-token OCR observation and returns the
    /// `Range<String.Index>` of the remaining text inside `raw`.
    private static func rangeAfterStrippingLeadingIconGlyph(
        in raw: String,
        confidence: Float
    ) -> Range<String.Index>? {
        guard confidence < minimumConfidence else { return nil }
        var idx = raw.startIndex
        while idx < raw.endIndex, raw[idx].isWhitespace {
            idx = raw.index(after: idx)
        }
        guard idx < raw.endIndex else { return nil }

        let tokenStart = idx
        while idx < raw.endIndex, !raw[idx].isWhitespace {
            idx = raw.index(after: idx)
        }
        let firstToken = String(raw[tokenStart..<idx])
        let tokenRange = NSRange(firstToken.startIndex..<firstToken.endIndex, in: firstToken)
        guard leadingIconGlyphRegex.firstMatch(in: firstToken, options: [], range: tokenRange) != nil else {
            return nil
        }

        while idx < raw.endIndex, raw[idx].isWhitespace {
            idx = raw.index(after: idx)
        }
        guard idx < raw.endIndex else { return nil }

        var endIdx = raw.endIndex
        while endIdx > idx, raw[raw.index(before: endIdx)].isWhitespace {
            endIdx = raw.index(before: endIdx)
        }
        guard idx < endIdx else { return nil }
        return idx..<endIdx
    }

    private static func findCaseInsensitiveRanges(
        of needle: String,
        in haystack: String,
        searchRange: Range<String.Index>
    ) -> [Range<String.Index>] {
        var results: [Range<String.Index>] = []
        var searchStart = searchRange.lowerBound
        while searchStart < searchRange.upperBound,
              let range = haystack.range(
                  of: needle,
                  options: [.caseInsensitive, .diacriticInsensitive],
                  range: searchStart..<searchRange.upperBound
              )
        {
            results.append(range)
            searchStart = range.upperBound
        }
        return results
    }

    private static func isWholeWordMatch(
        _ range: Range<String.Index>,
        in text: String,
        bounds: Range<String.Index>
    ) -> Bool {
        let isWordChar: (Character) -> Bool = { ch in
            ch.unicodeScalars.contains { CharacterSet.alphanumerics.contains($0) || $0 == "_" }
        }
        if range.lowerBound > bounds.lowerBound {
            let before = text[text.index(before: range.lowerBound)]
            if isWordChar(before) { return false }
        }
        if range.upperBound < bounds.upperBound {
            let after = text[range.upperBound]
            if isWordChar(after) { return false }
        }
        return true
    }
}
