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

// Browser microphone streamer for Web UI users.
// Captures mono microphone audio via getUserMedia, uses AudioWorklet (served
// from 'self' to keep strict CSP intact) with automatic ScriptProcessor
// fallback, resamples to 16 kHz s16le PCM, and frames packets with leading
// binary byte 0x01 for ADK Computer Use's audio wire protocol.

export const AUDIO_FRAME_PREFIX = 0x01;
export const TARGET_SAMPLE_RATE = 16000;

export type BrowserMicMode = "idle" | "worklet" | "script_processor";

export interface BrowserMicCallbacks {
  onFrame: (packet: Uint8Array<ArrayBuffer>) => void;
  onLevel?: (level: number) => void;
  onError?: (message: string) => void;
}

export function computeAudioLevel(samples: Float32Array): number {
  if (samples.length === 0) return 0;
  let sumSq = 0;
  for (let i = 0; i < samples.length; i++) {
    const s = samples[i];
    sumSq += s * s;
  }
  const rms = Math.sqrt(sumSq / samples.length);
  return Math.max(0, Math.min(1, rms * 3.5));
}

export function downsampleFloat32ToPCM16(
  input: Float32Array,
  inputSampleRate: number,
  targetSampleRate = TARGET_SAMPLE_RATE,
): Int16Array {
  if (input.length === 0 || inputSampleRate <= 0 || targetSampleRate <= 0) {
    return new Int16Array(0);
  }
  const ratio = inputSampleRate / targetSampleRate;
  const outLen = Math.max(1, Math.floor(input.length / ratio));
  const out = new Int16Array(outLen);
  for (let i = 0; i < outLen; i++) {
    const srcPos = i * ratio;
    const i0 = Math.floor(srcPos);
    const i1 = Math.min(input.length - 1, i0 + 1);
    const frac = srcPos - i0;
    const s = input[i0] + (input[i1] - input[i0]) * frac;
    const clamped = s < -1 ? -1 : s > 1 ? 1 : s;
    out[i] =
      clamped < 0 ? Math.round(clamped * 32768) : Math.round(clamped * 32767);
  }
  return out;
}

export function encodeAudioBinaryFrame(
  pcm16: Int16Array | ArrayBuffer | Uint8Array,
): Uint8Array<ArrayBuffer> {
  let payload: Uint8Array;
  if (pcm16 instanceof Uint8Array) {
    payload = pcm16;
  } else if (pcm16 instanceof ArrayBuffer) {
    payload = new Uint8Array(pcm16);
  } else {
    payload = new Uint8Array(pcm16.buffer, pcm16.byteOffset, pcm16.byteLength);
  }
  const frame = new Uint8Array(new ArrayBuffer(1 + payload.byteLength));
  frame[0] = AUDIO_FRAME_PREFIX;
  frame.set(payload, 1);
  return frame;
}

type AudioContextCtor = new (
  contextOptions?: AudioContextOptions,
) => AudioContext;

export class BrowserMicController {
  private stream: MediaStream | null = null;
  private ctx: AudioContext | null = null;
  private source: MediaStreamAudioSourceNode | null = null;
  private workletNode: AudioWorkletNode | null = null;
  private scriptNode: ScriptProcessorNode | null = null;
  private silentGain: GainNode | null = null;
  private mode: BrowserMicMode = "idle";
  private pendingStartGen = 0;
  private runGen = 0;

  isActive(): boolean {
    return this.mode !== "idle";
  }

  getMode(): BrowserMicMode {
    return this.mode;
  }

  private static cleanupLocal(parts: {
    workletNode?: AudioWorkletNode | null;
    scriptNode?: ScriptProcessorNode | null;
    source?: MediaStreamAudioSourceNode | null;
    silentGain?: GainNode | null;
    stream?: MediaStream | null;
    ctx?: AudioContext | null;
  }) {
    if (parts.workletNode) {
      try {
        parts.workletNode.port.onmessage = null;
        parts.workletNode.port.close?.();
        parts.workletNode.disconnect();
      } catch {
        // ignore teardown errors
      }
    }
    if (parts.scriptNode) {
      try {
        parts.scriptNode.onaudioprocess = null;
        parts.scriptNode.disconnect();
      } catch {
        // ignore teardown errors
      }
    }
    if (parts.source) {
      try {
        parts.source.disconnect();
      } catch {
        // ignore teardown errors
      }
    }
    if (parts.silentGain) {
      try {
        parts.silentGain.disconnect();
      } catch {
        // ignore teardown errors
      }
    }
    if (parts.stream) {
      for (const track of parts.stream.getTracks()) {
        try {
          track.stop();
        } catch {
          // ignore track stop error
        }
      }
    }
    if (parts.ctx) {
      try {
        void parts.ctx.close();
      } catch {
        // ignore close error
      }
    }
  }

  async start(cb: BrowserMicCallbacks): Promise<boolean> {
    if (this.mode !== "idle") return true;
    if (this.pendingStartGen !== 0 && this.pendingStartGen === this.runGen)
      return true;
    if (
      typeof navigator === "undefined" ||
      !navigator.mediaDevices ||
      typeof navigator.mediaDevices.getUserMedia !== "function"
    ) {
      cb.onError?.("Browser microphone API (getUserMedia) is unavailable");
      return false;
    }

    const globalObj = globalThis as unknown as {
      AudioContext?: AudioContextCtor;
      webkitAudioContext?: AudioContextCtor;
    };
    const AudioCtx = globalObj.AudioContext ?? globalObj.webkitAudioContext;
    if (!AudioCtx) {
      cb.onError?.("Web Audio API (AudioContext) is unavailable");
      return false;
    }

    const gen = ++this.runGen;
    this.pendingStartGen = gen;
    let stream: MediaStream | null = null;
    let ctx: AudioContext | null = null;
    let source: MediaStreamAudioSourceNode | null = null;
    let silentGain: GainNode | null = null;
    let workletNode: AudioWorkletNode | null = null;
    try {
      stream = await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
        },
        video: false,
      });
      if (gen !== this.runGen) {
        BrowserMicController.cleanupLocal({ stream });
        return false;
      }

      try {
        ctx = new AudioCtx({ sampleRate: TARGET_SAMPLE_RATE });
      } catch {
        ctx = new AudioCtx();
      }
      if (ctx.state === "suspended" && typeof ctx.resume === "function") {
        await ctx.resume();
      }
      if (gen !== this.runGen) {
        BrowserMicController.cleanupLocal({ stream, ctx });
        return false;
      }

      source = ctx.createMediaStreamSource(stream);
      silentGain = ctx.createGain();
      silentGain.gain.value = 0;
      silentGain.connect(ctx.destination);

      // Prefer off-thread AudioWorklet served from 'self' (CSP-safe).
      workletNode = await this.tryStartWorklet(
        ctx,
        source,
        silentGain,
        cb,
        gen,
      );
      if (gen !== this.runGen) {
        BrowserMicController.cleanupLocal({
          workletNode,
          source,
          silentGain,
          stream,
          ctx,
        });
        return false;
      }
      if (workletNode) {
        this.stream = stream;
        this.ctx = ctx;
        this.source = source;
        this.silentGain = silentGain;
        this.workletNode = workletNode;
        this.mode = "worklet";
        return true;
      }

      // Automatic fallback to ScriptProcessorNode if AudioWorklet is unavailable.
      if (typeof ctx.createScriptProcessor === "function") {
        const activeCtx = ctx;
        const proc = activeCtx.createScriptProcessor(2048, 1, 1);
        proc.onaudioprocess = (ev: AudioProcessingEvent) => {
          if (gen !== this.runGen) return;
          const input = ev.inputBuffer.getChannelData(0);
          if (!input || input.length === 0) return;
          const pcm = downsampleFloat32ToPCM16(
            input,
            activeCtx.sampleRate || 48000,
            TARGET_SAMPLE_RATE,
          );
          if (pcm.length > 0) {
            cb.onFrame(encodeAudioBinaryFrame(pcm));
          }
          if (cb.onLevel) {
            cb.onLevel(computeAudioLevel(input));
          }
        };
        source.connect(proc);
        proc.connect(silentGain);
        this.stream = stream;
        this.ctx = activeCtx;
        this.source = source;
        this.silentGain = silentGain;
        this.scriptNode = proc;
        this.mode = "script_processor";
        return true;
      }

      BrowserMicController.cleanupLocal({ source, silentGain, stream, ctx });
      cb.onError?.(
        "Neither AudioWorklet nor ScriptProcessor is available in this browser",
      );
      return false;
    } catch (e) {
      BrowserMicController.cleanupLocal({
        workletNode,
        source,
        silentGain,
        stream,
        ctx,
      });
      if (gen === this.runGen) {
        this.stop();
        cb.onError?.(e instanceof Error ? e.message : String(e));
      }
      return false;
    } finally {
      if (this.pendingStartGen === gen) {
        this.pendingStartGen = 0;
      }
    }
  }

  private async tryStartWorklet(
    ctx: AudioContext,
    source: MediaStreamAudioSourceNode,
    silentGain: GainNode,
    cb: BrowserMicCallbacks,
    gen: number,
  ): Promise<AudioWorkletNode | null> {
    if (!ctx.audioWorklet || typeof ctx.audioWorklet.addModule !== "function") {
      return null;
    }
    const WorkletNodeCtor = (
      globalThis as unknown as { AudioWorkletNode?: typeof AudioWorkletNode }
    ).AudioWorkletNode;
    if (!WorkletNodeCtor) {
      return null;
    }
    try {
      const moduleUrl = new URL("./pcm16-worklet.js?no-inline", import.meta.url)
        .href;
      await ctx.audioWorklet.addModule(moduleUrl);
      if (gen !== this.runGen) {
        return null;
      }
      const node = new WorkletNodeCtor(ctx, "adkcu-pcm16-processor", {
        numberOfInputs: 1,
        numberOfOutputs: 1,
        channelCount: 1,
      });
      node.port.onmessage = (
        ev: MessageEvent<{ pcm16?: ArrayBuffer; level?: number }>,
      ) => {
        if (gen !== this.runGen) return;
        const data = ev.data;
        if (!data) return;
        if (data.pcm16 instanceof ArrayBuffer && data.pcm16.byteLength > 0) {
          cb.onFrame(encodeAudioBinaryFrame(data.pcm16));
        }
        if (typeof data.level === "number" && Number.isFinite(data.level)) {
          cb.onLevel?.(data.level);
        }
      };
      source.connect(node);
      node.connect(silentGain);
      return node;
    } catch {
      return null;
    }
  }

  stop() {
    this.runGen++;
    this.pendingStartGen = 0;
    this.mode = "idle";
    BrowserMicController.cleanupLocal({
      workletNode: this.workletNode,
      scriptNode: this.scriptNode,
      source: this.source,
      silentGain: this.silentGain,
      stream: this.stream,
      ctx: this.ctx,
    });
    this.workletNode = null;
    this.scriptNode = null;
    this.source = null;
    this.silentGain = null;
    this.stream = null;
    this.ctx = null;
  }
}
