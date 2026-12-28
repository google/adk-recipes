// @ts-nocheck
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

// AudioWorkletProcessor that resamples browser microphone float32 mono audio
// to 16 kHz s16le PCM frames (320 samples / 20 ms per chunk) off the main thread.

class ComputerUsePCM16Processor extends AudioWorkletProcessor {
  constructor() {
    super();
    this._targetRate = 16000;
    this._chunkSamples = 320; // 20ms @ 16kHz
    this._phase = 0;
    this._out = new Int16Array(this._chunkSamples);
    this._outLen = 0;
    this._energySq = 0;
    this._energyCount = 0;
  }

  process(inputs) {
    const input = inputs?.[0];
    if (!input || input.length === 0 || !input[0] || input[0].length === 0) {
      return true;
    }
    const ch = input[0];
    const inRate = sampleRate > 0 ? sampleRate : 48000;
    const step = inRate / this._targetRate;

    let pos = this._phase;
    while (pos < ch.length) {
      const i0 = Math.floor(pos);
      const i1 = i0 + 1 < ch.length ? i0 + 1 : i0;
      const frac = pos - i0;
      const sample = ch[i0] + (ch[i1] - ch[i0]) * frac;
      const clamped = sample < -1 ? -1 : sample > 1 ? 1 : sample;
      this._out[this._outLen++] =
        clamped < 0 ? Math.round(clamped * 32768) : Math.round(clamped * 32767);
      this._energySq += clamped * clamped;
      this._energyCount++;

      if (this._outLen >= this._chunkSamples) {
        const rms = Math.sqrt(this._energySq / Math.max(1, this._energyCount));
        const level = Math.min(1, rms * 3.5);
        const copy = new Int16Array(this._out);
        this.port.postMessage({ pcm16: copy.buffer, level }, [copy.buffer]);
        this._outLen = 0;
        this._energySq = 0;
        this._energyCount = 0;
      }
      pos += step;
    }
    this._phase = pos - ch.length;
    return true;
  }
}

registerProcessor("adkcu-pcm16-processor", ComputerUsePCM16Processor);
