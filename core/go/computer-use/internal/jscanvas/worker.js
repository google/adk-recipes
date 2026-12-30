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

const { AsyncLocalStorage } = require("node:async_hooks");
const readline = require("node:readline");
const vm = require("node:vm");

const rl = readline.createInterface({
  input: process.stdin,
  crlfDelay: Infinity,
});

const evalReqStorage = new AsyncLocalStorage();
const activeEvals = new Map();

process.on("unhandledRejection", (reason) => {
  const reqId = evalReqStorage.getStore();
  if (reqId !== undefined) {
    const active = activeEvals.get(reqId);
    if (active && !active.unhandledErr) {
      const msg =
        reason && typeof reason === "object" && reason.message
          ? String(reason.message)
          : String(reason);
      const err = new Error(msg);
      if (reason && typeof reason === "object" && reason.stack) {
        err.stack = String(reason.stack);
      }
      active.unhandledErr = err;
    }
  }
});

let nextCallId = 1;
const MAX_PENDING_RPCS = 32;
const pendingCalls = new Map();
const sessions = new Map();

function writeMsg(obj) {
  process.stdout.write(`${JSON.stringify(obj)}\n`);
}

function hostCall(sessionId, reqId, op, args) {
  if (pendingCalls.size >= MAX_PENDING_RPCS) {
    return Promise.reject(
      new Error(`pending RPC limit exceeded (max ${MAX_PENDING_RPCS})`),
    );
  }
  return new Promise((resolve, reject) => {
    const callId = nextCallId++;
    pendingCalls.set(callId, { sessionId, reqId, resolve, reject });
    writeMsg({
      type: "call",
      req_id: reqId || 0,
      session_id: sessionId,
      call_id: callId,
      op,
      args: args || {},
    });
  });
}

function abortSessionPendingCalls(sessionId, reason) {
  for (const [callId, entry] of pendingCalls.entries()) {
    if (entry.sessionId === sessionId) {
      pendingCalls.delete(callId);
      entry.reject(new Error(reason));
    }
  }
}

function abortReqPendingCalls(sessionId, reqId, reason) {
  for (const [callId, entry] of pendingCalls.entries()) {
    if (entry.sessionId === sessionId && entry.reqId === reqId) {
      pendingCalls.delete(callId);
      entry.reject(new Error(reason));
    }
  }
}

function createSession(sessionId) {
  const sandbox = Object.create(null);
  const ctx = vm.createContext(sandbox, {
    codeGeneration: { strings: false, wasm: false },
  });

  // Expose a single internal RPC hook that always round-trips JSON so no outer
  // realm objects leak into the sandbox on either success or error.
  sandbox.__rpc = (op, argsJson) => {
    const reqId = evalReqStorage.getStore() || 0;
    let parsedArgs = {};
    if (typeof argsJson === "string" && argsJson.length > 0) {
      parsedArgs = JSON.parse(argsJson);
    }
    return hostCall(sessionId, reqId, String(op), parsedArgs).then(
      (data) => {
        const serialized = JSON.stringify({
          ok: true,
          data: data === undefined ? null : data,
        });
        return vm.runInContext(
          `JSON.parse(${JSON.stringify(serialized)})`,
          ctx,
        );
      },
      (err) => {
        const serialized = JSON.stringify({
          ok: false,
          error: err?.message ? String(err.message) : String(err),
          retryable: Boolean(err?.retryable),
          status: err?.status ? String(err.status) : "",
        });
        return vm.runInContext(
          `JSON.parse(${JSON.stringify(serialized)})`,
          ctx,
        );
      },
    );
  };

  // Bootstrap the OS-agnostic Screen-JS DSL inside the sandbox realm so every
  // helper function, Error, Promise, and object belongs strictly to ctx.
  const bootstrap = `
(function() {
  const _rpc = globalThis.__rpc;
  delete globalThis.__rpc;
  const rpc = async (op, args) => {
    const res = await _rpc(op, JSON.stringify(args || {}));
    if (!res || !res.ok) {
      const e = new Error((res && res.error) ? String(res.error) : 'host call failed');
      e.retryable = Boolean(res && res.retryable);
      if (res && res.status) e.status = String(res.status);
      throw e;
    }
    return res.data;
  };

  let _blockSteps = [];
  let _blockLogs = [];
  let _blockLogsTruncated = false;
  let _blockLogChars = 0;
  let _blockDone = false;
  let _blockSummary = '';
  let _nextTimerId = 1;
  const _activeTimers = new Set();

  const _clearBlockTimers = () => {
    _activeTimers.clear();
  };

  const _resetBlockTrace = () => {
    _blockSteps = [];
    _blockLogs = [];
    _blockLogsTruncated = false;
    _blockLogChars = 0;
    _blockDone = false;
    _blockSummary = '';
    _activeTimers.clear();
  };

  const _readBlockTrace = () => ({
    steps: _blockSteps,
    logs: _blockLogs,
    logs_truncated: _blockLogsTruncated,
    done: _blockDone,
    summary: _blockSummary,
  });

  const setTimeout = (fn, ms, ...cbArgs) => {
    const id = _nextTimerId++;
    _activeTimers.add(id);
    const delay = Math.max(0, Number(ms) || 0);
    Promise.resolve().then(async () => {
      if (!_activeTimers.has(id)) return;
      if (delay === 0) {
        await rpc('sleep_local', { duration_ms: 0 });
      } else {
        let remaining = delay;
        while (remaining > 0 && _activeTimers.has(id)) {
          const chunk = Math.min(remaining, 2000);
          await rpc('sleep_local', { duration_ms: chunk });
          remaining -= chunk;
        }
      }
      if (!_activeTimers.has(id)) return;
      _activeTimers.delete(id);
      if (typeof fn === 'function') {
        fn(...cbArgs);
      }
    }).catch(() => {});
    return id;
  };

  const clearTimeout = (id) => {
    _activeTimers.delete(Number(id));
  };

  const targetArgs = (a, b) => {
    if (typeof a === 'string') return { target: a };
    if (a && typeof a === 'object') {
      const out = {};
      if (typeof a.ref === 'string') out.target = a.ref;
      else if (typeof a.target === 'string') out.target = a.target;
      else if (typeof a.x === 'number' && typeof a.y === 'number') { out.x = a.x; out.y = a.y; }
      else if (typeof a.label === 'string') out.target = a.label;
      if (a.verify !== undefined) out.verify = Boolean(a.verify);
      return out;
    }
    return { x: Number(a), y: Number(b) };
  };

  const click = (a, b) => rpc('click', targetArgs(a, b));
  const doubleClick = (a, b) => rpc('double_click', targetArgs(a, b));
  const tripleClick = (a, b) => rpc('triple_click', targetArgs(a, b));
  const rightClick = (a, b) => rpc('right_click', targetArgs(a, b));
  const hover = (a, b) => rpc('hover', targetArgs(a, b));
  const move = (a, b) => rpc('move', targetArgs(a, b));
  const drag = (a, b, c, d) => {
    if (typeof a === 'number' && typeof b === 'number' && typeof c === 'number' && typeof d === 'number') {
      return rpc('drag', { x: a, y: b, to_x: c, to_y: d });
    }
    if (b === undefined && a && typeof a === 'object') {
      const args = {};
      if (a.from !== undefined) args.from = targetArgs(a.from);
      if (a.to !== undefined) args.to = targetArgs(a.to);
      const x = a.x !== undefined ? a.x : a.from_x;
      const y = a.y !== undefined ? a.y : a.from_y;
      const toX = a.to_x !== undefined ? a.to_x : a.x2;
      const toY = a.to_y !== undefined ? a.to_y : a.y2;
      if (x !== undefined) args.x = Number(x);
      if (y !== undefined) args.y = Number(y);
      if (toX !== undefined) args.to_x = Number(toX);
      if (toY !== undefined) args.to_y = Number(toY);
      if (a.verify !== undefined) args.verify = Boolean(a.verify);
      return rpc('drag', args);
    }
    if (b !== undefined && c === undefined && d === undefined) {
      return rpc('drag', { from: targetArgs(a), to: targetArgs(b) });
    }
    return rpc('drag', { x: Number(a), y: Number(b), to_x: Number(c), to_y: Number(d) });
  };
  const dragPath = (points) => {
    if (!Array.isArray(points) || points.length < 2) {
      throw new Error('dragPath requires an array of at least 2 [x, y] points');
    }
    if (points.length > 32) {
      throw new Error('dragPath supports at most 32 waypoints');
    }
    const pts = points.map((p, idx) => {
      let x, y;
      if (Array.isArray(p) && p.length >= 2) {
        x = Number(p[0]);
        y = Number(p[1]);
      } else if (p && typeof p === 'object') {
        x = Number(p.x);
        y = Number(p.y);
      } else {
        throw new Error('dragPath point ' + idx + ' must be [x, y] or {x, y}');
      }
      if (!Number.isFinite(x) || !Number.isFinite(y)) {
        throw new Error('dragPath point ' + idx + ' has non-finite coordinates');
      }
      return [x, y];
    });
    const first = pts[0];
    const last = pts[pts.length - 1];
    return rpc('drag', { x: first[0], y: first[1], to_x: last[0], to_y: last[1], points: pts });
  };
  const scroll = (dx, dy, x, y) => {
    if (dy === undefined && dx && typeof dx === 'object') {
      const o = dx;
      const ndx = Number(o.dx !== undefined ? o.dx : (o.delta_x || 0));
      const ndy = Number(o.dy !== undefined ? o.dy : (o.delta_y || 0));
      const args = { dx: ndx, dy: ndy, delta_x: ndx, delta_y: ndy };
      if (typeof o.x === 'number' && typeof o.y === 'number') {
        args.x = o.x;
        args.y = o.y;
      }
      return rpc('scroll', args);
    }
    const ndx = Number(dx || 0);
    const ndy = Number(dy || 0);
    const args = { dx: ndx, dy: ndy, delta_x: ndx, delta_y: ndy };
    if (typeof x === 'number' && typeof y === 'number') {
      args.x = x;
      args.y = y;
    }
    return rpc('scroll', args);
  };
  const type = (text) => rpc('type_text', { text: String(text) });
  const press = (key) => rpc('press_key', { key: String(key) });
  const normalizeKeyName = (k) => {
    const s = String(k || '').trim();
    if (/^Key[A-Z]$/.test(s)) return s.slice(3).toLowerCase();
    if (/^Digit[0-9]$/.test(s)) return s.slice(5);
    return s;
  };
  const hotkey = (...keys) => {
    const flat = keys.length === 1 && Array.isArray(keys[0]) ? keys[0] : keys;
    return rpc('hotkey', { keys: flat.map(normalizeKeyName) });
  };
  const modHotkey = async (...keys) => {
    const flat = (keys.length === 1 && Array.isArray(keys[0]) ? keys[0] : keys).map(normalizeKeyName);
    const st = await state();
    const mod = (st && st.mod_key) ? st.mod_key : 'ctrl';
    // Deduplicate if caller already included Meta/Cmd/Ctrl/Control as first arg.
    if (flat.length > 1 && /^(meta|cmd|command|ctrl|control)$/i.test(flat[0])) {
      return hotkey(mod, ...flat.slice(1));
    }
    return hotkey(mod, ...flat);
  };
  const selectLine = async (a, b) => tripleClick(a, b);
  const replaceField = async (target, text) => {
    await click(target);
    await modHotkey('a');
    await press('BackSpace');
    return type(text);
  };
  const wait = (ms) => rpc('wait', { duration_ms: Number(ms || 0) });
  const openApp = (name) => rpc('open_app', { app: String(name) });
  const openUrl = (url) => rpc('open_url', { url: String(url) });
  const captureClip = (kind) => rpc('capture_clip', { kind: String(kind || 'screenshot') });

  const runShell = (cmdOrOpts, opts) => {
    const args = (cmdOrOpts && typeof cmdOrOpts === 'object' && !Array.isArray(cmdOrOpts))
      ? Object.assign({}, cmdOrOpts)
      : Object.assign({}, (opts && typeof opts === 'object') ? opts : {}, { command: String(cmdOrOpts || '') });
    return rpc('run_shell', args);
  };
  const viewFile = (pathOrOpts, opts) => {
    const args = (pathOrOpts && typeof pathOrOpts === 'object' && !Array.isArray(pathOrOpts))
      ? Object.assign({}, pathOrOpts)
      : Object.assign({}, (opts && typeof opts === 'object') ? opts : {}, { path: String(pathOrOpts || '') });
    return rpc('view_file', args);
  };
  const recallDoc = (idOrOpts) => {
    const args = (idOrOpts && typeof idOrOpts === 'object' && !Array.isArray(idOrOpts))
      ? Object.assign({}, idOrOpts)
      : { id: String(idOrOpts || '') };
    return rpc('recall_doc', args);
  };
  const waitSeconds = (secOrOpts) => {
    const args = (secOrOpts && typeof secOrOpts === 'object' && !Array.isArray(secOrOpts))
      ? Object.assign({}, secOrOpts)
      : { seconds: Number(secOrOpts || 1) };
    return rpc('wait_seconds', args);
  };
  const browserInspect = (actionOrOpts, opts) => {
    const args = (actionOrOpts && typeof actionOrOpts === 'object' && !Array.isArray(actionOrOpts))
      ? Object.assign({}, actionOrOpts)
      : Object.assign({}, (opts && typeof opts === 'object') ? opts : {}, { action: String(actionOrOpts || '') });
    return rpc('browser_inspect', args);
  };
  const browserAct = (opsOrOpts, tabIdx) => {
    let args;
    if (Array.isArray(opsOrOpts)) {
      args = { ops: opsOrOpts };
      if (tabIdx && typeof tabIdx === 'object') {
        const ti = tabIdx.tab_index !== undefined ? tabIdx.tab_index : tabIdx.tabIndex;
        if (ti !== undefined && ti !== null) args.tab_index = Number(ti);
      } else if (tabIdx !== undefined && tabIdx !== null) {
        args.tab_index = Number(tabIdx);
      }
    } else if (opsOrOpts && typeof opsOrOpts === 'object') {
      args = Object.assign({}, opsOrOpts);
    } else {
      args = { ops: [] };
    }
    return rpc('browser_act', args);
  };

  const state = () => rpc('state', {});
  const controls = (filter) => rpc('controls', filter ? { filter: String(filter) } : {});
  const find = (query) => rpc('find', { query: String(query) });
  const waitForChange = (timeoutMs) => rpc('wait_for_change', { timeout_ms: Number(timeoutMs || 2000) });

  const say = (text) => rpc('say', { text: text === undefined || text === null ? '' : String(text) });
  const ask = (question) => rpc('ask', { question: question === undefined || question === null ? '' : String(question) });
  const draw = (args) => rpc('draw', (args && typeof args === 'object' && !Array.isArray(args)) ? args : {});
  const annotate = draw;
  const infeasible = (reason) => rpc('infeasible', { reason: reason === undefined || reason === null ? '' : String(reason) });
  const clearCanvas = async () => {
    const res = await rpc('clear_canvas', {});
    _storeData = Object.create(null);
    _storeSet = Object.create(null);
    _storeDeleted = new Set();
    return res;
  };

  const classify = (questions, opts) => {
    if (!questions || typeof questions !== 'object' || Array.isArray(questions)) {
      throw new Error('classify requires a questions object');
    }
    const normalized = {};
    for (const [k, v] of Object.entries(questions)) {
      if (typeof v === 'string') {
        normalized[k] = { type: 'noul', instructions: v };
      } else if (Array.isArray(v)) {
        normalized[k] = {
          type: 'choice',
          options: v.map((o) => String(o)),
          instructions: 'Select the matching option for ' + k,
        };
      } else if (v && typeof v === 'object') {
        const hasOpts = Array.isArray(v.options) && v.options.length > 0;
        const q = {
          type: v.type ? String(v.type) : (hasOpts ? 'choice' : 'noul'),
          instructions: v.instructions ? String(v.instructions) : '',
        };
        if (Array.isArray(v.options)) {
          q.options = v.options.map((o) => String(o));
        }
        normalized[k] = q;
      } else {
        throw new Error('invalid classify question for key ' + k);
      }
    }
    const o = (opts && typeof opts === 'object') ? opts : {};
    const includeScreenshot = o.include_screenshot !== undefined
      ? Boolean(o.include_screenshot)
      : (o.includeScreenshot !== undefined ? Boolean(o.includeScreenshot) : true);
    const resolution = o.resolution ? String(o.resolution) : 'low';
    const payload = {
      questions: normalized,
      include_screenshot: includeScreenshot,
      resolution,
    };
    if (o.roi !== undefined && o.roi !== null) {
      if (!Array.isArray(o.roi)) {
        throw new Error('classify roi must be an array [x1, y1, x2, y2]');
      }
      payload.roi = o.roi.map((n) => Number(n));
    }
    return rpc('classify', payload);
  };

  const MAX_STORE_VALUE_BYTES = 256 * 1024;
  const MAX_STORE_TOTAL_BYTES = 1024 * 1024;
  let _storeData = Object.create(null);
  let _storeSet = Object.create(null);
  let _storeDeleted = new Set();

  const _utf8Bytes = (s) => {
    let bytes = 0;
    for (let i = 0; i < s.length; i++) {
      const c = s.charCodeAt(i);
      if (c < 0x80) {
        bytes += 1;
      } else if (c < 0x800) {
        bytes += 2;
      } else if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
        const c2 = s.charCodeAt(i + 1);
        if (c2 >= 0xdc00 && c2 <= 0xdfff) {
          bytes += 4;
          i++;
        } else {
          bytes += 3;
        }
      } else {
        bytes += 3;
      }
    }
    return bytes;
  };

  const _initStore = (snapshotJson) => {
    _storeData = Object.create(null);
    _storeSet = Object.create(null);
    _storeDeleted = new Set();
    if (!snapshotJson) return;
    const parsed = JSON.parse(snapshotJson);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      for (const [k, v] of Object.entries(parsed)) {
        const s = JSON.stringify(v);
        if (s !== undefined) {
          _storeData[k] = s;
        }
      }
    }
  };

  const deleteStore = (key) => {
    const k = String(key);
    const existed = Object.prototype.hasOwnProperty.call(_storeData, k);
    delete _storeData[k];
    delete _storeSet[k];
    _storeDeleted.add(k);
    return existed;
  };

  const store = (key, val) => {
    const k = String(key);
    if (!k || k === '__proto__' || k === 'constructor' || k === 'prototype') {
      throw new Error('invalid store key: ' + k);
    }
    if (val === undefined) {
      deleteStore(k);
      return undefined;
    }
    let serialized;
    try {
      serialized = JSON.stringify(val);
    } catch (e) {
      throw new Error('store value must be JSON-serializable: ' + (e && e.message ? e.message : String(e)));
    }
    if (serialized === undefined) {
      deleteStore(k);
      return undefined;
    }
    const valBytes = _utf8Bytes(serialized);
    if (valBytes > MAX_STORE_VALUE_BYTES) {
      throw new Error('store value for ' + k + ' exceeds 256 KiB limit (' + valBytes + ' bytes)');
    }
    let totalBytes = valBytes;
    for (const [ek, ev] of Object.entries(_storeData)) {
      if (ek !== k) totalBytes += _utf8Bytes(ev);
    }
    if (totalBytes > MAX_STORE_TOTAL_BYTES) {
      throw new Error('store total size exceeds 1 MiB limit (' + totalBytes + ' bytes)');
    }
    _storeData[k] = serialized;
    _storeSet[k] = serialized;
    _storeDeleted.delete(k);
    return JSON.parse(serialized);
  };

  const load = (key) => {
    const k = String(key);
    if (!Object.prototype.hasOwnProperty.call(_storeData, k)) {
      return undefined;
    }
    return JSON.parse(_storeData[k]);
  };

  const _readStoreWrites = () => {
    const setObj = {};
    let hasSet = false;
    for (const [k, s] of Object.entries(_storeSet)) {
      setObj[k] = JSON.parse(s);
      hasSet = true;
    }
    const delArr = Array.from(_storeDeleted);
    if (!hasSet && delArr.length === 0) return null;
    return { set: setObj, delete: delArr };
  };

  const waitUntil = async (predOrLabel, timeoutMs = 4000, pollMs = 25) => {
    const deadline = Date.now() + Math.max(50, Math.min(Number(timeoutMs) || 4000, 20000));
    const stepMs = Math.max(10, Math.min(Number(pollMs) || 25, 500));
    const isFn = typeof predOrLabel === 'function';
    while (true) {
      const val = isFn ? await predOrLabel() : await find(String(predOrLabel));
      if (val) return val;
      if (Date.now() >= deadline) {
        throw new Error('waitUntil timed out after ' + timeoutMs + 'ms');
      }
      await rpc('sleep_local', { duration_ms: stepMs });
    }
  };

  const waitStable = async (quietMs = 180, timeoutMs = 2500) => {
    const quiet = Math.max(20, Math.min(Number(quietMs) || 180, 10000));
    const limit = Math.max(20, Math.min(Number(timeoutMs) || 2500, 20000));
    const start = Date.now();
    const deadline = start + limit;
    let st = await state();
    let lastHash = st && st.hash ? String(st.hash) : '';
    let stableSince = Date.now();
    const pollMs = Math.max(15, Math.min(50, Math.floor(quiet / 3)));
    while (true) {
      const now = Date.now();
      if (now - stableSince >= quiet) {
        return { stable: true, hash: lastHash, elapsed_ms: now - start, state: st };
      }
      if (now >= deadline) {
        return { stable: false, hash: lastHash, elapsed_ms: now - start, state: st };
      }
      const sleepFor = Math.min(pollMs, Math.max(10, deadline - now));
      await rpc('sleep_local', { duration_ms: sleepFor });
      st = await state();
      const curHash = st && st.hash ? String(st.hash) : '';
      if (curHash !== lastHash) {
        lastHash = curHash;
        stableSince = Date.now();
      }
    }
  };

  const scrollUntil = async (queryOrFn, opts = {}) => {
    const o = (opts && typeof opts === 'object') ? opts : {};
    const dx = Number(o.dx || 0);
    const dy = o.dy !== undefined ? Number(o.dy) : 300;
    const x = typeof o.x === 'number' ? o.x : undefined;
    const y = typeof o.y === 'number' ? o.y : undefined;
    const maxSteps = Math.max(1, Math.min(Number(o.max_steps) || 12, 40));
    const settleMs = Math.max(0, Math.min(o.settle_ms !== undefined ? Number(o.settle_ms) : 80, 2000));
    const isFn = typeof queryOrFn === 'function';

    const check = async () => (isFn ? await queryOrFn() : await find(String(queryOrFn)));
    const snapshotSig = async () => {
      const st = await state();
      const ctrls = await controls();
      const hash = st && st.hash ? String(st.hash) : '';
      const cSig = Array.isArray(ctrls)
        ? ctrls.map((c) => c.ref + ':' + c.label + ':' + c.x + ',' + c.y).join('|')
        : '';
      return hash + '::' + cSig;
    };

    const initial = await check();
    if (initial) return initial;

    let prevSig = await snapshotSig();
    let unchangedStreak = 0;

    for (let i = 0; i < maxSteps; i++) {
      await scroll(dx, dy, x, y);
      if (settleMs > 0) {
        await rpc('sleep_local', { duration_ms: settleMs });
      }
      const found = await check();
      if (found) return found;
      const curSig = await snapshotSig();
      if (curSig === prevSig) {
        unchangedStreak++;
        if (unchangedStreak >= 2) {
          return null;
        }
      } else {
        unchangedStreak = 0;
        prevSig = curSig;
      }
    }
    return null;
  };

  const log = (...args) => {
    if (_blockLogs.length >= 64) {
      _blockLogsTruncated = true;
      return;
    }
    const line = args.map((v) => {
      if (typeof v === 'string') return v;
      try { return JSON.stringify(v); } catch (_) { return String(v); }
    }).join(' ');
    // One line may hold a full runShell stdout; the block total stays at the
    // old worst case (64 lines x 2048 chars).
    const room = Math.min(8192, 131072 - _blockLogChars);
    if (line.length > room) {
      _blockLogsTruncated = true;
    }
    if (room <= 0) return;
    const kept = line.slice(0, room);
    _blockLogChars += kept.length;
    _blockLogs.push(kept);
  };

  const step = async (name, fn) => {
    const label = String(name || 'step');
    const t0 = Date.now();
    try {
      const res = await fn();
      const elapsed = Date.now() - t0;
      _blockSteps.push({ name: label, ok: true, elapsed_ms: elapsed, result: res === undefined ? null : res });
      await rpc('step_checkpoint', { name: label, ok: true, elapsed_ms: elapsed });
      return res;
    } catch (err) {
      const elapsed = Date.now() - t0;
      const msg = err && err.message ? String(err.message) : String(err);
      _blockSteps.push({ name: label, ok: false, elapsed_ms: elapsed, error: msg });
      await rpc('step_checkpoint', { name: label, ok: false, elapsed_ms: elapsed, error: msg });
      throw err;
    }
  };

  const retry = async (attempts, fn, delayMs = 100) => {
    const n = Math.max(1, Math.min(Number(attempts) || 1, 10));
    let lastErr;
    for (let i = 0; i < n; i++) {
      try {
        return await fn(i);
      } catch (err) {
        lastErr = err;
        if (i + 1 < n && delayMs > 0) {
          await rpc('sleep_local', { duration_ms: Math.min(Number(delayMs), 2000) });
        }
      }
    }
    throw lastErr;
  };

  const assert = (cond, msg) => {
    if (!cond) throw new Error(msg ? String(msg) : 'assertion failed');
  };

  const done = (summary) => {
    _blockDone = true;
    _blockSummary = summary === undefined ? '' : String(summary);
    return { done: true, summary: _blockSummary };
  };

  const vars = {};
  const canvas = {
    vars,
    results: {},
    last: null,
    blockId: '',
  };

  const screen = Object.freeze({
    click, doubleClick, tripleClick, rightClick, hover, move, drag, dragPath, scroll,
    type, press, hotkey, modHotkey, selectLine, replaceField, wait, openApp, openUrl, captureClip,
    runShell, viewFile, recallDoc, waitSeconds, browserInspect, browserAct,
    state, controls, find, waitForChange, waitUntil, waitStable, scrollUntil,
    say, ask, draw, annotate, infeasible, clearCanvas,
    classify, store, load, deleteStore,
    step, retry, assert, log, done,
  });

  const dslGlobals = {
    screen,
    canvas,
    vars,
    mem: vars,
    setTimeout,
    clearTimeout,
    click, doubleClick, tripleClick, rightClick, hover, move, drag, dragPath, scroll,
    type, press, hotkey, modHotkey, selectLine, replaceField, wait, openApp, openUrl, captureClip,
    runShell, viewFile, recallDoc, waitSeconds, browserInspect, browserAct,
    run_shell: runShell, view_file: viewFile, recall_doc: recallDoc,
    wait_seconds: waitSeconds, browser_inspect: browserInspect, browser_act: browserAct,
    state, controls, find, waitForChange, waitUntil, waitStable, scrollUntil,
    say, ask, draw, annotate, infeasible, clearCanvas,
    classify, store, load, deleteStore,
    step, retry, assert, log, done,
    console: Object.freeze({ log, warn: log, error: log, info: log }),
  };
  for (const [name, value] of Object.entries(dslGlobals)) {
    Object.defineProperty(globalThis, name, {
      value,
      writable: false,
      enumerable: true,
      configurable: false,
    });
  }

  const internalHooks = {
    __resetBlockTrace: _resetBlockTrace,
    __clearBlockTimers: _clearBlockTimers,
    __readBlockTrace: _readBlockTrace,
    __initStore: _initStore,
    __readStoreWrites: _readStoreWrites,
  };
  for (const [name, value] of Object.entries(internalHooks)) {
    Object.defineProperty(globalThis, name, {
      value,
      writable: false,
      enumerable: false,
      configurable: false,
    });
  }
})();
`;

  vm.runInContext(bootstrap, ctx, {
    filename: "jscanvas-bootstrap.js",
    timeout: 2000,
  });
  sessions.set(sessionId, { ctx });
}

function safeSerialize(val) {
  if (val === undefined) return "null";
  try {
    const s = JSON.stringify(val);
    return s === undefined ? "null" : s;
  } catch (_) {
    return JSON.stringify(String(val));
  }
}

const RESERVED_DSL_GLOBALS = new Set([
  "screen",
  "canvas",
  "vars",
  "mem",
  "console",
  "setTimeout",
  "clearTimeout",
  "click",
  "doubleClick",
  "tripleClick",
  "rightClick",
  "hover",
  "move",
  "drag",
  "dragPath",
  "scroll",
  "type",
  "press",
  "hotkey",
  "modHotkey",
  "selectLine",
  "replaceField",
  "wait",
  "openApp",
  "openUrl",
  "captureClip",
  "runShell",
  "viewFile",
  "recallDoc",
  "waitSeconds",
  "browserInspect",
  "browserAct",
  "run_shell",
  "view_file",
  "recall_doc",
  "wait_seconds",
  "browser_inspect",
  "browser_act",
  "state",
  "controls",
  "find",
  "waitForChange",
  "waitUntil",
  "waitStable",
  "scrollUntil",
  "say",
  "ask",
  "draw",
  "annotate",
  "infeasible",
  "clearCanvas",
  "classify",
  "store",
  "load",
  "deleteStore",
  "step",
  "retry",
  "assert",
  "log",
  "done",
  "__resetBlockTrace",
  "__clearBlockTimers",
  "__readBlockTrace",
  "__initStore",
  "__readStoreWrites",
]);

// hoistTopLevelBindings turns top-level `const/let/var x = ...` declarations
// into sandbox global assignments so subsequent streamed statements or canvas
// blocks can reference `x` naturally without manual `vars.` boilerplate.
// Reserved Screen-JS DSL names stay block-scoped so user code cannot clobber them.
function hoistTopLevelBindings(code) {
  return String(code).replace(
    /^(const|let|var)[ \t]+([A-Za-z_$][A-Za-z0-9_$]*)[ \t]*=/gm,
    (full, _kw, name) =>
      RESERVED_DSL_GLOBALS.has(name) ? full : `globalThis.${name} =`,
  );
}

function extractBlockErrorLine(err) {
  if (!err?.stack) return 0;
  const stack = String(err.stack);
  const m = stack.match(/(?:^|\b|\()block\.js:(\d+)/m);
  if (!m) return 0;
  const n = Number(m[1]);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

async function evalInSession(req) {
  const session = sessions.get(req.session_id);
  if (!session) {
    writeMsg({
      type: "eval_result",
      req_id: req.req_id,
      ok: false,
      error: "unknown session",
    });
    return;
  }
  const { ctx } = session;
  const blockId = String(req.block_id || "");
  const syncTimeout = Math.max(
    50,
    Math.min(Number(req.timeout_ms) || 15000, 30000),
  );
  const storeSnapJson = safeSerialize(
    req.store_snapshot && typeof req.store_snapshot === "object"
      ? req.store_snapshot
      : {},
  );
  const evalState = {
    reqId: req.req_id,
    sessionId: req.session_id,
    unhandledErr: null,
  };
  activeEvals.set(req.req_id, evalState);

  await evalReqStorage.run(req.req_id, async () => {
    try {
      vm.runInContext(
        `__resetBlockTrace(); __initStore(${JSON.stringify(storeSnapJson)}); canvas.blockId = ${JSON.stringify(blockId)};`,
        ctx,
        { timeout: 500 },
      );
      const body = req.persist_bindings
        ? hoistTopLevelBindings(req.code)
        : String(req.code);
      // Keep `(async () => {` on line 1 so stack trace lines in block.js match 1-indexed user code lines.
      const wrapped = `(async () => {${body}\n})()`;
      const script = new vm.Script(wrapped, { filename: "block.js" });
      const promise = script.runInContext(ctx, { timeout: syncTimeout });
      const value = await promise;
      // Yield one turn so any un-awaited promise rejected during this block fires unhandledRejection.
      await new Promise((resolve) => setImmediate(resolve));
      if (evalState.unhandledErr) {
        throw evalState.unhandledErr;
      }
      activeEvals.delete(req.req_id);
      try {
        vm.runInContext("__clearBlockTimers()", ctx, { timeout: 250 });
      } catch (_) {}
      abortReqPendingCalls(req.session_id, req.req_id, "block completed");
      const trace = vm.runInContext("JSON.stringify(__readBlockTrace())", ctx, {
        timeout: 500,
      });
      const parsedTrace = JSON.parse(trace);
      const rawWrites = vm.runInContext(
        "JSON.stringify(__readStoreWrites())",
        ctx,
        { timeout: 500 },
      );
      const storeWrites = JSON.parse(rawWrites);
      const serializedVal = safeSerialize(value);
      const parsedVal = JSON.parse(serializedVal);
      if (blockId) {
        vm.runInContext(
          `canvas.last = JSON.parse(${JSON.stringify(serializedVal)}); canvas.results[${JSON.stringify(blockId)}] = canvas.last;`,
          ctx,
          { timeout: 500 },
        );
      }
      const out = {
        type: "eval_result",
        req_id: req.req_id,
        ok: true,
        result: parsedVal,
        steps: parsedTrace.steps || [],
        logs: parsedTrace.logs || [],
        logs_truncated: Boolean(parsedTrace.logs_truncated),
        done: Boolean(parsedTrace.done),
        summary: parsedTrace.summary || "",
      };
      if (storeWrites) {
        out.store_writes = storeWrites;
      }
      writeMsg(out);
    } catch (err) {
      activeEvals.delete(req.req_id);
      let parsedTrace = {
        steps: [],
        logs: [],
        logs_truncated: false,
        done: false,
        summary: "",
      };
      let storeWrites = null;
      try {
        vm.runInContext("__clearBlockTimers()", ctx, { timeout: 250 });
        parsedTrace = JSON.parse(
          vm.runInContext("JSON.stringify(__readBlockTrace())", ctx, {
            timeout: 500,
          }),
        );
        const rawWrites = vm.runInContext(
          "JSON.stringify(__readStoreWrites())",
          ctx,
          { timeout: 500 },
        );
        storeWrites = JSON.parse(rawWrites);
      } catch (_) {}
      abortReqPendingCalls(req.session_id, req.req_id, "block failed");
      let msg = err?.message ? String(err.message) : String(err);
      const errorLine = extractBlockErrorLine(err);
      if (errorLine > 0 && !msg.includes("block.js:")) {
        msg = `${msg} (block.js:${errorLine})`;
      }
      const out = {
        type: "eval_result",
        req_id: req.req_id,
        ok: false,
        error: msg,
        steps: parsedTrace.steps || [],
        logs: parsedTrace.logs || [],
        logs_truncated: Boolean(parsedTrace.logs_truncated),
        done: Boolean(parsedTrace.done),
        summary: parsedTrace.summary || "",
      };
      if (storeWrites) {
        out.store_writes = storeWrites;
      }
      if (errorLine > 0) {
        out.error_line = errorLine;
      }
      writeMsg(out);
    }
  });
}

rl.on("line", (line) => {
  if (!line?.trim()) return;
  let msg;
  try {
    msg = JSON.parse(line);
  } catch (_err) {
    return;
  }
  if (msg.type === "reply") {
    const p = pendingCalls.get(msg.call_id);
    if (!p) return;
    pendingCalls.delete(msg.call_id);
    if (msg.ok) {
      p.resolve(msg.data);
    } else {
      const e = new Error(msg.error || "host call failed");
      e.retryable = Boolean(msg.retryable);
      if (msg.status) e.status = String(msg.status);
      p.reject(e);
    }
    return;
  }
  if (msg.type === "session_open") {
    try {
      createSession(msg.session_id);
      writeMsg({ type: "ack", req_id: msg.req_id, ok: true });
    } catch (err) {
      writeMsg({
        type: "ack",
        req_id: msg.req_id,
        ok: false,
        error: String(err?.message ? err.message : err),
      });
    }
    return;
  }
  if (msg.type === "session_close") {
    abortSessionPendingCalls(msg.session_id, "session closed");
    sessions.delete(msg.session_id);
    writeMsg({ type: "ack", req_id: msg.req_id, ok: true });
    return;
  }
  if (msg.type === "eval") {
    evalInSession(msg);
  }
});

writeMsg({ type: "ready" });
