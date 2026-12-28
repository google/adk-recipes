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
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestSupervisorMonitorFailoverUsesFastModel(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "gemini-4-neon")

	r := NewPlanner(Config{})
	var (
		mu     sync.Mutex
		models []string
	)
	r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		mu.Lock()
		models = append(models, model)
		n := len(models)
		mu.Unlock()
		if n == 1 {
			return nil, errors.New("Error 503, Message: overloaded")
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText("OK")}}},
			},
		}, nil
	}
	_, _, _ = r.callSupervisorWithDeltaOpts(
		context.Background(),
		"monitor",
		"goal",
		nil,
		makeTestJPEG(t, 64, 48, 1),
		"",
		false,
		false,
	)
	mu.Lock()
	defer mu.Unlock()
	if len(models) != 2 || models[1] != ResolveComplexModel() {
		t.Fatalf("desktop monitor failover must use ResolveComplexModel() (%q), got %v", ResolveComplexModel(), models)
	}
}

func TestCallSupervisorWithDeltaOptsDownscalesLargeBaselineOnly(t *testing.T) {
	r := NewPlanner(Config{})
	var capturedParts []*genai.Part
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if len(contents) > 0 {
			capturedParts = contents[0].Parts
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("COMPLETE")},
			}}},
		}, nil
	}

	baseline := makeTestPatternJPEG(t, 1280, 800, 1)
	liveFrame := makeTestPatternJPEG(t, 1280, 800, 2)
	reply, _, err := r.callSupervisorWithDeltaOpts(
		context.Background(),
		"audit",
		"Submit form",
		baseline,
		liveFrame,
		"step 1",
		false,
		false,
	)
	if err != nil || reply != "COMPLETE" {
		t.Fatalf("callSupervisorWithDeltaOpts = (%q, %v), want (COMPLETE, nil)", reply, err)
	}

	var imgs [][]byte
	for _, p := range capturedParts {
		if p != nil && p.InlineData != nil && p.InlineData.MIMEType == "image/jpeg" {
			imgs = append(imgs, p.InlineData.Data)
		}
	}
	if len(imgs) != 2 {
		t.Fatalf("expected 2 JPEG parts [baseline, live], got %d", len(imgs))
	}
	baseCfg, err := jpeg.DecodeConfig(bytes.NewReader(imgs[0]))
	if err != nil {
		t.Fatalf("decode baseline JPEG config: %v", err)
	}
	if baseCfg.Width > 768 || baseCfg.Height > 480 {
		t.Fatalf("baseline JPEG dimensions = %dx%d, want <= 768x480", baseCfg.Width, baseCfg.Height)
	}
	if !bytes.Equal(imgs[1], liveFrame) {
		t.Fatal("current live frameBytes must be sent unchanged at native resolution")
	}
	liveCfg, err := jpeg.DecodeConfig(bytes.NewReader(imgs[1]))
	if err != nil {
		t.Fatalf("decode live JPEG config: %v", err)
	}
	if liveCfg.Width != 1280 || liveCfg.Height != 800 {
		t.Fatalf("live JPEG dimensions = %dx%d, want 1280x800", liveCfg.Width, liveCfg.Height)
	}
}

func TestCallSupervisorStreamsSSEAndSkipsThoughts(t *testing.T) {
	var (
		mu       sync.Mutex
		reqPaths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqPaths = append(reqPaths, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"internal reasoning should be skipped"}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"CONTINUE: "}]}}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":4,"totalTokenCount":124}}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"still thinking"},{"text":"click Send"}]}}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":11,"thoughtsTokenCount":18,"totalTokenCount":149}}`,
		}
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	var (
		usageMu    sync.Mutex
		usageCalls int
		gotUsage   *genai.GenerateContentResponseUsageMetadata
	)
	r := NewPlanner(Config{
		GenAIClient: gc,
		OnUsage: func(_ string, u *genai.GenerateContentResponseUsageMetadata) {
			usageMu.Lock()
			usageCalls++
			gotUsage = u
			usageMu.Unlock()
		},
	})

	reply, err := r.callSupervisor(
		context.Background(),
		"audit",
		"Send the message",
		makeTestJPEG(t, 64, 48, 1),
		"step 1",
		false,
	)
	if err != nil {
		t.Fatalf("callSupervisor error: %v", err)
	}
	if reply != "CONTINUE: click Send" {
		t.Fatalf("reply = %q, want %q", reply, "CONTINUE: click Send")
	}

	mu.Lock()
	paths := append([]string(nil), reqPaths...)
	mu.Unlock()
	if len(paths) != 1 || !strings.Contains(paths[0], ":streamGenerateContent") {
		t.Fatalf("expected 1 :streamGenerateContent SSE call, got %v", paths)
	}

	usageMu.Lock()
	defer usageMu.Unlock()
	if usageCalls != 1 || gotUsage == nil {
		t.Fatalf("expected 1 OnUsage callback with non-nil usage, got calls=%d usage=%+v", usageCalls, gotUsage)
	}
	if gotUsage.PromptTokenCount != 120 || gotUsage.CandidatesTokenCount != 11 || gotUsage.ThoughtsTokenCount != 18 {
		t.Fatalf("unexpected UsageMetadata: %+v", gotUsage)
	}
}

func TestSupervisorAuditPromptIncludesUnsentInputClause(t *testing.T) {
	sys, _ := buildSupervisorSystemAndUser("audit", "Ask the assistant for the Q3 revenue", "")
	if !strings.Contains(sys, "(i)") || !strings.Contains(sys, "Send/Submit") || !strings.Contains(sys, "draft only") {
		t.Fatalf("audit prompt missing unsent chat/form input clause (i): %s", sys)
	}
}
