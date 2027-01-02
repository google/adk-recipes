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

package live

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestInvalidateCacheOnlyOnCacheErrors(t *testing.T) {
	t.Parallel()

	p := NewPlanner(Config{})
	future := time.Now().Add(20 * time.Minute)
	const (
		keyA  = "gemini-3.5-flash-lite|js=only"
		keyB  = "gemini-3.5-flash-lite|cdp|js=only"
		nameA = "projects/p/locations/global/cachedContents/aaa"
		nameB = "projects/p/locations/global/cachedContents/bbb"
	)

	seed := func() {
		p.prefixCache.mu.Lock()
		p.prefixCache.entries = map[string]*explicitCacheEntry{
			keyA: {name: nameA, expiresAt: future},
			keyB: {name: nameB, expiresAt: future},
		}
		p.prefixCache.mu.Unlock()
	}

	assertEntry := func(key, wantName string) {
		t.Helper()
		p.prefixCache.mu.Lock()
		got := ""
		if e := p.prefixCache.entries[key]; e != nil {
			got = e.name
		}
		p.prefixCache.mu.Unlock()
		if got != wantName {
			t.Fatalf("entry[%q].name = %q, want %q", key, got, wantName)
		}
	}

	// Non-cache and transient errors must preserve all cache entries.
	seed()
	keepErrs := []error{
		genai.APIError{Code: 429, Message: "resource exhausted"},
		&genai.APIError{Code: 429, Message: "cached content rate limit"},
		genai.APIError{Code: 503, Message: "service unavailable"},
		&genai.APIError{Code: 500, Message: "internal cache backend error"},
		genai.APIError{Code: 400, Message: "invalid argument: bad image"},
		&genai.APIError{Code: 400, Message: "malformed request payload"},
		genai.APIError{Code: 404, Message: "model not found"},
		errors.New("Error 404: CachedContent expired"),
		context.Canceled,
		context.DeadlineExceeded,
	}
	for _, err := range keepErrs {
		p.invalidateExplicitCacheOnAPIError(nameA, err)
		assertEntry(keyA, nameA)
		assertEntry(keyB, nameB)
	}

	// Empty cacheName is a no-op even on a cache error.
	p.invalidateExplicitCacheOnAPIError("", genai.APIError{Code: 400, Message: "CachedContent expired"})
	assertEntry(keyA, nameA)
	assertEntry(keyB, nameB)

	// Value genai.APIError 400 mentioning cache clears ONLY the matching entry.
	p.invalidateExplicitCacheOnAPIError(
		nameA,
		fmt.Errorf("stream: %w", genai.APIError{Code: 400, Message: "CachedContent has expired"}),
	)
	assertEntry(keyA, "")
	assertEntry(keyB, nameB)

	// Pointer *genai.APIError 404 mentioning cache clears ONLY the matching entry.
	seed()
	p.invalidateExplicitCacheOnAPIError(
		nameA,
		fmt.Errorf("stream: %w", &genai.APIError{Code: 404, Message: "Requested cache resource not found"}),
	)
	assertEntry(keyA, "")
	assertEntry(keyB, nameB)

	// Value genai.APIError 404 mentioning cache clears ONLY nameB.
	seed()
	p.invalidateExplicitCacheOnAPIError(nameB, genai.APIError{Code: 404, Message: "CachedContent not found"})
	assertEntry(keyA, nameA)
	assertEntry(keyB, "")
}

func TestEvictionAlignsWithCompaction(t *testing.T) {
	t.Parallel()

	imgPart := func(id int) *genai.Part {
		return genai.NewPartFromBytes([]byte(fmt.Sprintf("frame-%d", id)), "image/jpeg")
	}

	// Turn 0 has the pinned initial screenshot.
	contents := []*genai.Content{{
		Role: genai.RoleUser,
		Parts: []*genai.Part{
			genai.NewPartFromText("Goal: complete 35-step workflow"),
			imgPart(0),
		},
	}}

	keepPairs := plannerLongKeepRecentStepPairs
	compactTarget := plannerLongCompactTargetPairs
	maxRetainedFrames := plannerLongMaxRetainedFrames
	pruneTarget := framePruneTarget(maxRetainedFrames)

	var (
		compactionSteps      []int
		standalonePruneSteps []int
		allInvalidationSteps []int
	)

	// Simulate 36 steps with 1 image appended per step, running the exact top-of-step
	// compaction/eviction policy from planner_loop.go.
	for step := 0; step <= 35; step++ {
		if step >= 2 && len(contents) > 1+keepPairs*2 {
			imgsBefore := countIntermediateImages(contents)
			contents = compactLongHorizonContentsWithMemory(
				contents,
				keepPairs,
				compactTarget,
				pruneTarget,
				"complete 35-step workflow",
				false,
				"",
				"",
				nil,
			)
			imgsAfter := countIntermediateImages(contents)
			if imgsBefore != maxRetainedFrames+1 || imgsAfter != pruneTarget {
				t.Fatalf("step %d compaction out of phase with image eviction: imgs %d -> %d, want %d -> %d",
					step, imgsBefore, imgsAfter, maxRetainedFrames+1, pruneTarget)
			}
			compactionSteps = append(compactionSteps, step)
			allInvalidationSteps = append(allInvalidationSteps, step)
		} else if step >= 2 {
			if countIntermediateImages(contents) > maxRetainedFrames {
				pruneOlderFrames(contents, pruneTarget)
				standalonePruneSteps = append(standalonePruneSteps, step)
				allInvalidationSteps = append(allInvalidationSteps, step)
			}
		}

		// Append 1 model + 1 user step pair with 1 screenshot.
		contents = append(contents,
			&genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("step(%d)", step)},
						},
					},
				},
			},
			&genai.Content{
				Role: genai.RoleUser,
				Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{Name: "run_js", Response: map[string]any{"ok": true}}},
					imgPart(step + 1),
				},
			},
		)
	}

	if len(standalonePruneSteps) != 0 {
		t.Fatalf("standalonePruneSteps = %v, want [] (zero mid-window image-eviction KV busts)", standalonePruneSteps)
	}
	if !slices.Equal(compactionSteps, []int{24, 33}) {
		t.Fatalf("compactionSteps = %v, want [24 33]", compactionSteps)
	}
	if !slices.Equal(allInvalidationSteps, []int{24, 33}) {
		t.Fatalf("allInvalidationSteps = %v, want [24 33]", allInvalidationSteps)
	}
}
