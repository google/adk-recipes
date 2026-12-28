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

import assert from "node:assert/strict";
import test from "node:test";
import {
  AUDIO_FRAME_PREFIX,
  BrowserMicController,
  computeAudioLevel,
  downsampleFloat32ToPCM16,
  encodeAudioBinaryFrame,
} from "./browserMic.ts";

test("downsampleFloat32ToPCM16 resamples 48kHz to 16kHz and clamps [-1, 1]", () => {
  // 480 samples at 48kHz -> 160 samples at 16kHz (10ms).
  const input = new Float32Array(480);
  for (let i = 0; i < input.length; i++) {
    input[i] = i < 240 ? 1.5 : -1.5; // test clamping
  }
  const pcm = downsampleFloat32ToPCM16(input, 48000, 16000);
  assert.equal(pcm.length, 160);
  assert.equal(pcm[0], 32767);
  assert.equal(pcm[pcm.length - 1], -32768);
});

test("encodeAudioBinaryFrame prepends 0x01 wire prefix and little-endian PCM16 payload", () => {
  const pcm = new Int16Array([0x0102, -32768]);
  const pkt = encodeAudioBinaryFrame(pcm);
  assert.equal(pkt.byteLength, 1 + 4);
  assert.equal(pkt[0], AUDIO_FRAME_PREFIX);
  const view = new DataView(pkt.buffer, pkt.byteOffset + 1, 4);
  assert.equal(view.getInt16(0, true), 0x0102);
  assert.equal(view.getInt16(2, true), -32768);
});

test("computeAudioLevel scales RMS into [0, 1]", () => {
  assert.equal(computeAudioLevel(new Float32Array(16)), 0);
  const loud = new Float32Array(16).fill(0.8);
  assert.equal(computeAudioLevel(loud), 1);
  const mid = new Float32Array(16).fill(0.1);
  const lvl = computeAudioLevel(mid);
  assert.ok(lvl > 0.2 && lvl < 0.5, `unexpected mid level ${lvl}`);
});

test("BrowserMicController uses AudioWorklet when available and falls back to ScriptProcessor otherwise", async () => {
  const g = globalThis as Record<string, unknown>;
  const origNav = g.navigator;
  const origAudioCtx = g.AudioContext;
  const origWorkletNode = g.AudioWorkletNode;

  let stoppedTracks = 0;
  const fakeStream = {
    getTracks: () => [
      {
        stop: () => {
          stoppedTracks++;
        },
      },
    ],
  };

  // Case 1: AudioWorklet available.
  const hooks: {
    postedHandler:
      | ((ev: { data: { pcm16: ArrayBuffer; level: number } }) => void)
      | null;
    audioProcessCb:
      | ((ev: {
          inputBuffer: { getChannelData: (c: number) => Float32Array };
        }) => void)
      | null;
  } = {
    postedHandler: null,
    audioProcessCb: null,
  };
  class FakeWorkletNode {
    port = {
      set onmessage(fn:
        | ((ev: { data: { pcm16: ArrayBuffer; level: number } }) => void)
        | null) {
        hooks.postedHandler = fn;
      },
      get onmessage() {
        return hooks.postedHandler;
      },
    };
    connect() {}
    disconnect() {}
  }

  class FakeAudioCtxWorklet {
    state = "running";
    sampleRate = 48000;
    destination = {};
    audioWorklet = {
      addModule: async (_url: string) => {},
    };
    createMediaStreamSource() {
      return { connect() {}, disconnect() {} };
    }
    createGain() {
      return { gain: { value: 1 }, connect() {}, disconnect() {} };
    }
    close() {
      return Promise.resolve();
    }
  }

  Object.defineProperty(g, "navigator", {
    configurable: true,
    value: { mediaDevices: { getUserMedia: async () => fakeStream } },
  });
  g.AudioContext = FakeAudioCtxWorklet;
  g.AudioWorkletNode = FakeWorkletNode;

  try {
    const frames: Uint8Array[] = [];
    const levels: number[] = [];
    const mic = new BrowserMicController();
    const ok = await mic.start({
      onFrame: (pkt) => frames.push(pkt),
      onLevel: (lvl) => levels.push(lvl),
    });
    assert.equal(ok, true);
    assert.equal(mic.getMode(), "worklet");

    const sampleBuf = new Int16Array([100, -100]).buffer;
    assert.ok(
      hooks.postedHandler,
      "worklet onmessage handler should be registered",
    );
    hooks.postedHandler({ data: { pcm16: sampleBuf, level: 0.42 } });
    assert.equal(frames.length, 1);
    assert.equal(frames[0][0], 0x01);
    assert.equal(frames[0].byteLength, 5);
    assert.equal(levels[0], 0.42);
    mic.stop();
    assert.equal(mic.getMode(), "idle");
    assert.equal(stoppedTracks, 1);

    // Case 2: AudioWorklet unavailable -> ScriptProcessor fallback!
    class FakeAudioCtxFallback {
      state = "running";
      sampleRate = 48000;
      destination = {};
      createMediaStreamSource() {
        return { connect() {}, disconnect() {} };
      }
      createGain() {
        return { gain: { value: 1 }, connect() {}, disconnect() {} };
      }
      createScriptProcessor() {
        return {
          set onaudioprocess(fn: typeof hooks.audioProcessCb) {
            hooks.audioProcessCb = fn;
          },
          get onaudioprocess() {
            return hooks.audioProcessCb;
          },
          connect() {},
          disconnect() {},
        };
      }
      close() {
        return Promise.resolve();
      }
    }
    g.AudioContext = FakeAudioCtxFallback;
    delete g.AudioWorkletNode;

    const fbFrames: Uint8Array[] = [];
    const fbLevels: number[] = [];
    const mic2 = new BrowserMicController();
    const ok2 = await mic2.start({
      onFrame: (pkt) => fbFrames.push(pkt),
      onLevel: (lvl) => fbLevels.push(lvl),
    });
    assert.equal(ok2, true);
    assert.equal(mic2.getMode(), "script_processor");
    assert.ok(
      hooks.audioProcessCb,
      "ScriptProcessor onaudioprocess should be attached",
    );
    const capturedCb = hooks.audioProcessCb;
    capturedCb({
      inputBuffer: {
        getChannelData: () => new Float32Array(480).fill(0.25),
      },
    });
    assert.equal(fbFrames.length, 1);
    assert.equal(fbLevels.length, 1);
    assert.equal(fbFrames[0][0], 0x01);
    assert.equal(fbFrames[0].byteLength, 1 + 160 * 2);
    mic2.stop();
    assert.equal(mic2.isActive(), false);
    // Stale in-flight ScriptProcessor callbacks after stop() must be ignored via runGen guard.
    capturedCb({
      inputBuffer: {
        getChannelData: () => new Float32Array(480).fill(0.5),
      },
    });
    assert.equal(fbFrames.length, 1);
    assert.equal(fbLevels.length, 1);

    // Case 3: stop() called while getUserMedia() is still pending MUST stop the resolved track and not leak an active mic.
    let resolveMedia!: (stream: unknown) => void;
    let leakedStopped = 0;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: {
        mediaDevices: {
          getUserMedia: () =>
            new Promise((resolve) => {
              resolveMedia = resolve;
            }),
        },
      },
    });
    const mic3 = new BrowserMicController();
    const startPromise = mic3.start({ onFrame: () => {} });
    mic3.stop();
    resolveMedia({
      getTracks: () => [
        {
          stop: () => {
            leakedStopped++;
          },
        },
      ],
    });
    const ok3 = await startPromise;
    assert.equal(ok3, false);
    assert.equal(mic3.isActive(), false);
    assert.equal(
      leakedStopped,
      1,
      "resolved MediaStream track must be stopped immediately if stop() raced start()",
    );
  } finally {
    if (origNav === undefined) delete g.navigator;
    else
      Object.defineProperty(g, "navigator", {
        configurable: true,
        value: origNav,
      });
    if (origAudioCtx === undefined) delete g.AudioContext;
    else g.AudioContext = origAudioCtx;
    if (origWorkletNode === undefined) delete g.AudioWorkletNode;
    else g.AudioWorkletNode = origWorkletNode;
  }
});

test("BrowserMicController on -> off -> on race supersedes aborted start without leaving mic dead (S5-10)", async () => {
  const g = globalThis as Record<string, unknown>;
  const origNav = g.navigator;
  const origAudioCtx = g.AudioContext;
  const origWorkletNode = g.AudioWorkletNode;

  const pendingResolvers: Array<{
    resolve: (stream: unknown) => void;
    reject: (err: Error) => void;
  }> = [];
  let getUserMediaCalls = 0;
  let stream1Stopped = 0;
  let stream2Stopped = 0;

  class FakeAudioCtxFallback {
    state = "running";
    sampleRate = 48000;
    destination = {};
    createMediaStreamSource() {
      return { connect() {}, disconnect() {} };
    }
    createGain() {
      return { gain: { value: 1 }, connect() {}, disconnect() {} };
    }
    createScriptProcessor() {
      return {
        onaudioprocess: null,
        connect() {},
        disconnect() {},
      };
    }
    close() {
      return Promise.resolve();
    }
  }

  Object.defineProperty(g, "navigator", {
    configurable: true,
    value: {
      mediaDevices: {
        getUserMedia: () => {
          getUserMediaCalls++;
          return new Promise((resolve, reject) => {
            pendingResolvers.push({ resolve, reject });
          });
        },
      },
    },
  });
  g.AudioContext = FakeAudioCtxFallback;
  delete g.AudioWorkletNode;

  try {
    const errors: string[] = [];
    const mic = new BrowserMicController();

    // 1. Toggle ON -> getUserMedia #1 pending.
    const start1 = mic.start({
      onFrame: () => {},
      onError: (m) => errors.push(m),
    });
    assert.equal(getUserMediaCalls, 1);

    // 2. Toggle OFF while #1 is pending -> increments runGen and clears pendingStartGen.
    mic.stop();

    // 3. Toggle ON again while #1 is still pending -> MUST invoke getUserMedia #2 instead of short-circuiting.
    const start2 = mic.start({
      onFrame: () => {},
      onError: (m) => errors.push(m),
    });
    assert.equal(
      getUserMediaCalls,
      2,
      "second start() after stop() must supersede pending start()",
    );

    // 4. Duplicate start() while #2 is actively pending must still deduplicate.
    const start2Dup = await mic.start({ onFrame: () => {} });
    assert.equal(start2Dup, true);
    assert.equal(
      getUserMediaCalls,
      2,
      "duplicate start() for current pending generation must not double-open",
    );

    // 5. Aborted #1 resolves late -> must stop its own tracks, return false, and NOT clobber #2.
    pendingResolvers[0].resolve({
      getTracks: () => [
        {
          stop: () => {
            stream1Stopped++;
          },
        },
      ],
    });
    assert.equal(await start1, false);
    assert.equal(
      stream1Stopped,
      1,
      "aborted first stream track must be stopped immediately",
    );

    // 6. Active #2 resolves -> mic transitions to active ScriptProcessor fallback cleanly!
    pendingResolvers[1].resolve({
      getTracks: () => [
        {
          stop: () => {
            stream2Stopped++;
          },
        },
      ],
    });
    assert.equal(await start2, true);
    assert.equal(mic.isActive(), true);
    assert.equal(mic.getMode(), "script_processor");
    assert.equal(stream2Stopped, 0);
    assert.equal(errors.length, 0);

    mic.stop();
    assert.equal(mic.isActive(), false);
    assert.equal(stream2Stopped, 1);

    // 7. Rejection of an aborted start must not kill or report an error for a newer start.
    const abortedStart = mic.start({
      onFrame: () => {},
      onError: (m) => errors.push(m),
    });
    mic.stop();
    const freshStart = mic.start({
      onFrame: () => {},
      onError: (m) => errors.push(m),
    });
    assert.equal(getUserMediaCalls, 4);

    pendingResolvers[2].reject(new Error("Permission dismissed"));
    assert.equal(await abortedStart, false);
    assert.equal(errors.length, 0, "aborted start error must not leak to UI");

    let stream4Stopped = 0;
    pendingResolvers[3].resolve({
      getTracks: () => [
        {
          stop: () => {
            stream4Stopped++;
          },
        },
      ],
    });
    assert.equal(await freshStart, true);
    assert.equal(mic.isActive(), true);
    mic.stop();
    assert.equal(stream4Stopped, 1);
  } finally {
    if (origNav === undefined) delete g.navigator;
    else
      Object.defineProperty(g, "navigator", {
        configurable: true,
        value: origNav,
      });
    if (origAudioCtx === undefined) delete g.AudioContext;
    else g.AudioContext = origAudioCtx;
    if (origWorkletNode === undefined) delete g.AudioWorkletNode;
    else g.AudioWorkletNode = origWorkletNode;
  }
});
