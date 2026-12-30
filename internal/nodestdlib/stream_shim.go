package nodestdlib

const streamIndexJS = `"use strict";
const EventEmitter = require("events");
const { StringDecoder } = require("string_decoder");

function Stream(opts) {
  if (!(this instanceof Stream)) return new Stream(opts);
  EventEmitter.call(this, opts);
}
Object.setPrototypeOf(Stream.prototype, EventEmitter.prototype);
Object.setPrototypeOf(Stream, EventEmitter);

function isBytes(x) {
  return x instanceof Uint8Array || ArrayBuffer.isView(x);
}

function toUint8Array(x, enc) {
  if (x instanceof Uint8Array) return x;
  if (ArrayBuffer.isView(x)) return new Uint8Array(x.buffer, x.byteOffset, x.byteLength);
  if (typeof x === "string") {
    if (typeof globalThis.Buffer === "function" && typeof globalThis.Buffer.from === "function") {
      return globalThis.Buffer.from(x, enc || "utf8");
    }
    return new TextEncoder().encode(x);
  }
  return x;
}

function concatUint8(chunks, totalLen) {
  const out = typeof globalThis.Buffer === "function" && typeof globalThis.Buffer.allocUnsafe === "function"
    ? globalThis.Buffer.allocUnsafe(totalLen)
    : new Uint8Array(totalLen);
  let off = 0;
  for (let i = 0; i < chunks.length; i++) {
    out.set(chunks[i], off);
    off += chunks[i].byteLength;
  }
  return out;
}

function chunkSize(chunk, objectMode) {
  if (objectMode) return 1;
  if (typeof chunk === "string") return chunk.length;
  if (chunk && typeof chunk.byteLength === "number") return chunk.byteLength;
  return 1;
}

Stream.prototype.pipe = function pipe(dest, options) {
  const src = this;
  const endOpt = !options || options.end !== false;

  function ondata(chunk) {
    if (dest.writable !== false && typeof dest.write === "function") {
      const ok = dest.write(chunk);
      if (ok === false && typeof src.pause === "function") {
        src.pause();
      }
    }
  }
  function ondrain() {
    if (typeof src.resume === "function") {
      src.resume();
    }
  }
  function onend() {
    cleanup();
    if (endOpt && typeof dest.end === "function") {
      dest.end();
    }
  }
  function onclose() {
    cleanup();
  }
  function cleanup() {
    src.removeListener("data", ondata);
    src.removeListener("end", onend);
    src.removeListener("close", onclose);
    dest.removeListener("drain", ondrain);
    dest.removeListener("close", onclose);
  }

  src.on("data", ondata);
  dest.on("drain", ondrain);
  src.once("end", onend);
  src.once("close", onclose);
  dest.once("close", onclose);

  if (!src._pipes) src._pipes = [];
  src._pipes.push({ dest, cleanup });

  dest.emit("pipe", src);
  return dest;
};

// ---------------- Readable ----------------
function Readable(options) {
  if (!(this instanceof Readable)) return new Readable(options);
  Stream.call(this, options);
  initReadable(this, options);
}
Object.setPrototypeOf(Readable.prototype, Stream.prototype);
Object.setPrototypeOf(Readable, Stream);

function initReadable(self, options) {
  const opts = options || {};
  const objectMode = Boolean(opts.objectMode || opts.readableObjectMode);
  const hwm = typeof opts.highWaterMark === "number"
    ? opts.highWaterMark
    : (typeof opts.readableHighWaterMark === "number" ? opts.readableHighWaterMark : (objectMode ? 16 : 16384));

  self._readableState = {
    objectMode,
    highWaterMark: hwm,
    buffer: [],
    length: 0,
    ended: false,
    endEmitted: false,
    reading: false,
    flowing: null,
    needReadable: false,
    emittedReadable: false,
    decoder: opts.encoding ? new StringDecoder(opts.encoding) : null,
    encoding: opts.encoding || null,
    destroyed: false,
    closed: false,
    errored: null,
    autoDestroy: opts.autoDestroy !== false,
    sync: false,
  };
  self.readable = true;
  if (typeof opts.read === "function") self._read = opts.read;
  if (typeof opts.destroy === "function") self._destroy = opts.destroy;
}

Object.defineProperties(Readable.prototype, {
  readableObjectMode: { get() { return this._readableState.objectMode; }, configurable: true },
  readableHighWaterMark: { get() { return this._readableState.highWaterMark; }, configurable: true },
  readableLength: { get() { return this._readableState.length; }, configurable: true },
  readableEnded: { get() { return this._readableState.endEmitted; }, configurable: true },
  readableFlowing: { get() { return this._readableState.flowing; }, configurable: true },
  destroyed: {
    get() {
      const r = this._readableState;
      const w = this._writableState;
      return Boolean((r && r.destroyed) || (w && w.destroyed));
    },
    set(v) {
      if (this._readableState) this._readableState.destroyed = Boolean(v);
      if (this._writableState) this._writableState.destroyed = Boolean(v);
    },
    configurable: true,
  },
  closed: {
    get() {
      const r = this._readableState;
      const w = this._writableState;
      if (r && w) return Boolean(r.closed && w.closed);
      return Boolean((r && r.closed) || (w && w.closed));
    },
    configurable: true,
  },
  errored: {
    get() {
      return (this._readableState && this._readableState.errored) || (this._writableState && this._writableState.errored) || null;
    },
    configurable: true,
  },
});

Readable.prototype._read = function _read() {};

Readable.prototype._destroy = function _destroy(err, cb) {
  if (typeof cb === "function") cb(err);
};

Readable.prototype.setEncoding = function setEncoding(enc) {
  const st = this._readableState;
  const decoder = new StringDecoder(enc);
  st.decoder = decoder;
  st.encoding = decoder.encoding;
  if (!st.objectMode && st.buffer.length > 0) {
    const oldBuf = st.buffer;
    st.buffer = [];
    st.length = 0;
    for (let i = 0; i < oldBuf.length; i++) {
      const decoded = decoder.write(oldBuf[i]);
      if (decoded.length > 0) {
        st.buffer.push(decoded);
        st.length += decoded.length;
      }
    }
    if (st.ended) {
      const tail = decoder.end();
      if (tail.length > 0) {
        st.buffer.push(tail);
        st.length += tail.length;
      }
    }
  }
  return this;
};

function maybeEmitEnd(stream) {
  const st = stream._readableState;
  if (st.ended && st.length === 0 && !st.endEmitted && !st.destroyed) {
    st.endEmitted = true;
    stream.readable = false;
    queueMicrotask(function () {
      if (st.destroyed) return;
      stream.emit("end");
      if (st.autoDestroy && !stream._writableState) {
        stream.destroy();
      }
    });
  }
}

function flowReadable(stream) {
  const st = stream._readableState;
  if (st.flowing !== true || st.destroyed) return;
  while (st.flowing === true && !st.destroyed) {
    const chunk = stream.read();
    if (chunk === null) break;
  }
}

Readable.prototype.push = function push(chunk, encoding) {
  const st = this._readableState;
  if (st.destroyed) return false;
  if (chunk === null) {
    st.reading = false;
    if (!st.ended) {
      if (st.decoder) {
        const trailing = st.decoder.end();
        if (trailing) {
          st.buffer.push(trailing);
          st.length += chunkSize(trailing, st.objectMode);
        }
      }
      st.ended = true;
      if (st.length === 0) {
        maybeEmitEnd(this);
      } else if (st.flowing === true) {
        flowReadable(this);
      } else if (st.needReadable || this.listenerCount("readable") > 0) {
        emitReadable(this);
      }
    }
    return false;
  }

  let data = chunk;
  if (!st.objectMode) {
    if (typeof data === "string") {
      if (st.decoder) {
        data = st.decoder.write(toUint8Array(data, encoding || "utf8"));
      } else if (!st.encoding) {
        data = toUint8Array(data, encoding || "utf8");
      }
    } else if (isBytes(data)) {
      if (st.decoder) {
        data = st.decoder.write(data);
      }
    }
    if (data === "" || (data && data.byteLength === 0)) {
      st.reading = false;
      if (!st.ended && !st.destroyed && (st.flowing === true || st.needReadable || this.listenerCount("readable") > 0)) {
        const self = this;
        queueMicrotask(function () {
          if (!st.destroyed && !st.ended && !st.reading && st.length < st.highWaterMark) {
            self.read(0);
          }
        });
      }
      return st.length < st.highWaterMark;
    }
  }

  st.reading = false;
  if (st.flowing === true && st.length === 0 && !st.sync) {
    this.emit("data", data);
    if (st.flowing === true) {
      this.read(0);
    }
  } else {
    st.buffer.push(data);
    st.length += chunkSize(data, st.objectMode);
    if (st.flowing === true) {
      queueMicrotask(() => flowReadable(this));
    } else if (st.needReadable || this.listenerCount("readable") > 0) {
      emitReadable(this);
    }
  }

  return st.length < st.highWaterMark;
};

Readable.prototype.unshift = function unshift(chunk) {
  const st = this._readableState;
  if (chunk === null || st.destroyed) return false;
  st.buffer.unshift(chunk);
  st.length += chunkSize(chunk, st.objectMode);
  return st.length < st.highWaterMark;
};

function emitReadable(stream) {
  const st = stream._readableState;
  st.needReadable = false;
  if (!st.emittedReadable) {
    st.emittedReadable = true;
    queueMicrotask(function () {
      st.emittedReadable = false;
      if (st.destroyed) return;
      if (st.length > 0 || st.ended) {
        stream.emit("readable");
        if (st.flowing === true) {
          flowReadable(stream);
        }
      }
    });
  }
}

function pullFromBuffer(st, n) {
  if (st.buffer.length === 0) return null;
  if (st.objectMode) {
    const item = st.buffer.shift();
    st.length -= 1;
    return item;
  }
  if (n === undefined || n === null || n >= st.length) {
    if (st.buffer.length === 1) {
      const only = st.buffer.shift();
      st.length = 0;
      return only;
    }
    const allStrings = st.buffer.every(function (c) { return typeof c === "string"; });
    if (allStrings) {
      const joined = st.buffer.join("");
      st.buffer.length = 0;
      st.length = 0;
      return joined;
    }
    const byteChunks = st.buffer.map(function (c) { return toUint8Array(c); });
    const total = byteChunks.reduce(function (acc, c) { return acc + c.byteLength; }, 0);
    st.buffer.length = 0;
    st.length = 0;
    return concatUint8(byteChunks, total);
  }
  // Partial read of size n
  const first = st.buffer[0];
  if (typeof first === "string") {
    let out = "";
    let rem = n;
    while (rem > 0 && st.buffer.length > 0) {
      const cur = String(st.buffer[0]);
      if (cur.length <= rem) {
        out += cur;
        rem -= cur.length;
        st.buffer.shift();
      } else {
        out += cur.slice(0, rem);
        st.buffer[0] = cur.slice(rem);
        rem = 0;
      }
    }
    st.length -= out.length;
    return out;
  }
  const parts = [];
  let rem = n;
  let collected = 0;
  while (rem > 0 && st.buffer.length > 0) {
    const cur = toUint8Array(st.buffer[0]);
    if (cur.byteLength <= rem) {
      parts.push(cur);
      collected += cur.byteLength;
      rem -= cur.byteLength;
      st.buffer.shift();
    } else {
      parts.push(cur.subarray(0, rem));
      st.buffer[0] = cur.subarray(rem);
      collected += rem;
      rem = 0;
    }
  }
  st.length -= collected;
  return parts.length === 1 ? parts[0] : concatUint8(parts, collected);
}

Readable.prototype.read = function read(n) {
  const st = this._readableState;
  if (st.destroyed) return null;

  if (n === 0) {
    if (!st.ended && !st.reading && st.length < st.highWaterMark) {
      st.reading = true;
      st.sync = true;
      try { this._read(st.highWaterMark); } finally { st.sync = false; }
    }
    return null;
  }

  if (st.length === 0 && !st.ended && !st.reading) {
    st.reading = true;
    st.sync = true;
    try { this._read(st.highWaterMark); } finally { st.sync = false; }
  }

  if (st.length === 0) {
    if (st.ended) {
      maybeEmitEnd(this);
    } else {
      st.needReadable = true;
    }
    return null;
  }

  if (typeof n === "number" && n > st.length && !st.ended) {
    st.needReadable = true;
    if (!st.reading) {
      st.reading = true;
      st.sync = true;
      try { this._read(st.highWaterMark); } finally { st.sync = false; }
    }
    if (n > st.length && !st.ended) return null;
  }

  const ret = pullFromBuffer(st, n);
  if (ret !== null) {
    if (st.flowing === true) {
      this.emit("data", ret);
    }
  }
  if (st.length === 0) {
    if (st.ended) {
      maybeEmitEnd(this);
    } else {
      st.needReadable = true;
      if (!st.reading) {
        st.reading = true;
        st.sync = true;
        try { this._read(st.highWaterMark); } finally { st.sync = false; }
      }
    }
  } else if (!st.ended && st.length < st.highWaterMark && !st.reading) {
    st.reading = true;
    st.sync = true;
    try { this._read(st.highWaterMark); } finally { st.sync = false; }
  }
  return ret;
};

Readable.prototype.resume = function resume() {
  const st = this._readableState;
  if (st.flowing !== true) {
    st.flowing = true;
    queueMicrotask(() => {
      flowReadable(this);
      if (!st.ended && !st.reading && st.length === 0) {
        this.read(0);
      }
      if (st.ended && st.length === 0) {
        maybeEmitEnd(this);
      }
    });
  }
  return this;
};

Readable.prototype.pause = function pause() {
  const st = this._readableState;
  if (st.flowing !== false) {
    st.flowing = false;
    this.emit("pause");
  }
  return this;
};

Readable.prototype.isPaused = function isPaused() {
  return this._readableState.flowing === false;
};

Readable.prototype.unpipe = function unpipe(dest) {
  if (!this._pipes) return this;
  for (let i = this._pipes.length - 1; i >= 0; i--) {
    if (!dest || this._pipes[i].dest === dest) {
      const entry = this._pipes.splice(i, 1)[0];
      entry.cleanup();
      entry.dest.emit("unpipe", this);
    }
  }
  return this;
};

const _origOn = EventEmitter.prototype.on;
Readable.prototype.on = function on(ev, fn) {
  const res = _origOn.call(this, ev, fn);
  if (ev === "data") {
    if (this._readableState.flowing !== false) {
      this.resume();
    }
  } else if (ev === "readable") {
    const st = this._readableState;
    st.flowing = false;
    if (st.length > 0 || st.ended) {
      emitReadable(this);
    } else {
      st.needReadable = true;
      queueMicrotask(() => {
        if (!st.destroyed && !st.reading && !st.ended) {
          this.read(0);
        }
      });
    }
  }
  return res;
};
Readable.prototype.addListener = Readable.prototype.on;

Readable.prototype.destroy = function destroy(err, cb) {
  const st = this._readableState;
  if (st.destroyed) {
    if (typeof cb === "function") cb(err);
    return this;
  }
  st.destroyed = true;
  this.readable = false;
  if (err) st.errored = err;
  if (this._writableState) {
    this._writableState.destroyed = true;
    this.writable = false;
    if (err) this._writableState.errored = err;
  }
  const self = this;
  this._destroy(err || null, function (destroyErr) {
    const finalErr = destroyErr || err || null;
    if (self._writableState) {
      drainWritableOnDestroy(self, finalErr);
    }
    if (typeof cb === "function") cb(finalErr);
    queueMicrotask(function () {
      if (finalErr) self.emit("error", finalErr);
      if (!st.closed) {
        st.closed = true;
        if (self._writableState) self._writableState.closed = true;
        self.emit("close");
      }
    });
  });
  return this;
};

Readable.prototype[Symbol.asyncIterator] = function asyncIterator() {
  const stream = this;
  const st = stream._readableState;
  const queue = [];
  const waiters = [];
  let done = false;
  let error = null;
  let hasError = false;

  function onData(chunk) {
    if (done) return;
    if (waiters.length > 0) {
      waiters.shift().resolve({ value: chunk, done: false });
    } else {
      queue.push(chunk);
      stream.pause();
    }
  }
  function onEnd() {
    if (done) return;
    done = true;
    cleanup();
    while (waiters.length > 0) {
      waiters.shift().resolve({ value: undefined, done: true });
    }
  }
  function onError(err) {
    if (done) return;
    done = true;
    cleanup();
    if (waiters.length > 0) {
      while (waiters.length > 0) waiters.shift().reject(err);
    } else {
      error = err;
      hasError = true;
    }
  }
  function onClose() {
    if (st.endEmitted) {
      onEnd();
    } else if (st.errored) {
      onError(st.errored);
    } else {
      const err = new Error("Premature close");
      err.code = "ERR_STREAM_PREMATURE_CLOSE";
      onError(err);
    }
  }
  function cleanup() {
    stream.removeListener("data", onData);
    stream.removeListener("end", onEnd);
    stream.removeListener("error", onError);
    stream.removeListener("close", onClose);
  }

  if (st.endEmitted) {
    done = true;
  } else if (st.closed || st.destroyed) {
    done = true;
    hasError = true;
    if (st.errored) {
      error = st.errored;
    } else {
      error = new Error("Premature close");
      error.code = "ERR_STREAM_PREMATURE_CLOSE";
    }
  } else {
    stream.on("data", onData);
    stream.once("end", onEnd);
    stream.once("error", onError);
    stream.once("close", onClose);
  }

  return {
    next() {
      if (queue.length > 0) {
        const val = queue.shift();
        if (queue.length === 0 && !done) stream.resume();
        return Promise.resolve({ value: val, done: false });
      }
      if (hasError) {
        const e = error;
        error = null;
        hasError = false;
        return Promise.reject(e);
      }
      if (done) {
        return Promise.resolve({ value: undefined, done: true });
      }
      stream.resume();
      return new Promise(function (resolve, reject) {
        waiters.push({ resolve, reject });
      });
    },
    return() {
      done = true;
      cleanup();
      if (!st.destroyed) stream.destroy();
      while (waiters.length > 0) {
        waiters.shift().resolve({ value: undefined, done: true });
      }
      return Promise.resolve({ value: undefined, done: true });
    },
    throw(err) {
      done = true;
      cleanup();
      if (!st.destroyed) stream.destroy(err);
      return Promise.reject(err);
    },
    [Symbol.asyncIterator]() {
      return this;
    },
  };
};

// Functional helpers (Node 18/22+)
Readable.from = function from(iterable, opts) {
  const options = Object.assign({ objectMode: true }, opts || {});
  const isAsync = iterable != null && typeof iterable[Symbol.asyncIterator] === "function";
  const isSync = !isAsync && iterable != null && typeof iterable[Symbol.iterator] === "function";
  if (!isAsync && !isSync) {
    throw new TypeError("Readable.from requires an iterable or async iterable");
  }
  const iter = isAsync ? iterable[Symbol.asyncIterator]() : iterable[Symbol.iterator]();
  let pulling = false;
  let iterDone = false;
  const r = new Readable(Object.assign({}, options, {
    read() {
      if (pulling || iterDone || r.destroyed) return;
      pulling = true;
      const step = () => {
        Promise.resolve().then(() => iter.next()).then((res) => {
          if (r.destroyed) {
            pulling = false;
            return;
          }
          if (res.done) {
            iterDone = true;
            pulling = false;
            r.push(null);
            return;
          }
          // Keep pulling=true across r.push so reentrant read(0) calls cannot
          // start a concurrent iter.next() while this step still owns the loop.
          const wantMore = r.push(res.value);
          if (r.destroyed) {
            pulling = false;
            return;
          }
          if (wantMore) {
            step();
          } else {
            pulling = false;
          }
        }, (err) => {
          iterDone = true;
          pulling = false;
          r.destroy(err);
        });
      };
      step();
    },
  }));
  return r;
};

Readable.prototype.map = function map(fn) {
  const src = this;
  async function* gen() {
    for await (const chunk of src) {
      yield await fn(chunk);
    }
  }
  return Readable.from(gen(), { objectMode: true });
};

Readable.prototype.filter = function filter(fn) {
  const src = this;
  async function* gen() {
    for await (const chunk of src) {
      if (await fn(chunk)) yield chunk;
    }
  }
  return Readable.from(gen(), { objectMode: true });
};

Readable.prototype.take = function take(limit) {
  const src = this;
  async function* gen() {
    let n = 0;
    if (limit <= 0) return;
    for await (const chunk of src) {
      yield chunk;
      if (++n >= limit) break;
    }
  }
  return Readable.from(gen(), { objectMode: true });
};

Readable.prototype.drop = function drop(limit) {
  const src = this;
  async function* gen() {
    let n = 0;
    for await (const chunk of src) {
      if (n < limit) { n++; continue; }
      yield chunk;
    }
  }
  return Readable.from(gen(), { objectMode: true });
};

Readable.prototype.forEach = async function forEach(fn) {
  for await (const chunk of this) {
    await fn(chunk);
  }
};

Readable.prototype.toArray = async function toArray() {
  const out = [];
  for await (const chunk of this) {
    out.push(chunk);
  }
  return out;
};

Readable.prototype.reduce = async function reduce(fn, initial) {
  let hasAcc = arguments.length >= 2;
  let acc = initial;
  for await (const chunk of this) {
    if (!hasAcc) {
      acc = chunk;
      hasAcc = true;
    } else {
      acc = await fn(acc, chunk);
    }
  }
  if (!hasAcc) {
    throw new TypeError("Reduce of empty stream with no initial value");
  }
  return acc;
};

// ---------------- Writable ----------------
function Writable(options) {
  if (!(this instanceof Writable)) return new Writable(options);
  Stream.call(this, options);
  initWritable(this, options);
}
Object.setPrototypeOf(Writable.prototype, Stream.prototype);
Object.setPrototypeOf(Writable, Stream);

function initWritable(self, options) {
  const opts = options || {};
  const objectMode = Boolean(opts.objectMode || opts.writableObjectMode);
  const hwm = typeof opts.highWaterMark === "number"
    ? opts.highWaterMark
    : (typeof opts.writableHighWaterMark === "number" ? opts.writableHighWaterMark : (objectMode ? 16 : 16384));

  self._writableState = {
    objectMode,
    decodeStrings: opts.decodeStrings !== false,
    defaultEncoding: opts.defaultEncoding || "utf8",
    highWaterMark: hwm,
    queue: [],
    length: 0,
    writing: false,
    corked: 0,
    needDrain: false,
    ending: false,
    ended: false,
    finished: false,
    finalCalled: false,
    destroyed: false,
    closed: false,
    errored: null,
    autoDestroy: opts.autoDestroy !== false,
    finishCallbacks: [],
  };
  self.writable = true;
  if (typeof opts.write === "function") self._write = opts.write;
  if (typeof opts.final === "function") self._final = opts.final;
  if (typeof opts.destroy === "function") self._destroy = opts.destroy;
}

Object.defineProperties(Writable.prototype, {
  writableObjectMode: { get() { return this._writableState.objectMode; }, configurable: true },
  writableHighWaterMark: { get() { return this._writableState.highWaterMark; }, configurable: true },
  writableLength: { get() { return this._writableState.length; }, configurable: true },
  writableEnded: { get() { return this._writableState.ended; }, configurable: true },
  writableFinished: { get() { return this._writableState.finished; }, configurable: true },
  writableNeedDrain: { get() { return this._writableState.needDrain; }, configurable: true },
  destroyed: {
    get() {
      return Boolean(this._writableState && this._writableState.destroyed);
    },
    configurable: true,
  },
  closed: {
    get() {
      return Boolean(this._writableState && this._writableState.closed);
    },
    configurable: true,
  },
  errored: {
    get() {
      return (this._writableState && this._writableState.errored) || null;
    },
    configurable: true,
  },
});

Writable.prototype._write = function _write(chunk, encoding, cb) {
  if (typeof cb === "function") cb();
};

Writable.prototype._final = function _final(cb) {
  if (typeof cb === "function") cb();
};

Writable.prototype._destroy = function _destroy(err, cb) {
  if (typeof cb === "function") cb(err);
};

function pumpWritable(stream) {
  const st = stream._writableState;
  if (st.writing || st.corked > 0 || st.destroyed) return;
  if (st.queue.length === 0) {
    if (st.needDrain && !st.ending) {
      st.needDrain = false;
      queueMicrotask(function () {
        if (!st.destroyed) stream.emit("drain");
      });
    }
    if (st.ending && !st.finalCalled) {
      st.finalCalled = true;
      stream._final(function (err) {
        if (err) {
          stream.destroy(err);
          return;
        }
        st.finished = true;
        stream.writable = false;
        const cbs = st.finishCallbacks.splice(0);
        for (let i = 0; i < cbs.length; i++) cbs[i]();
        stream.emit("finish");
        if (st.autoDestroy && !stream._readableState) {
          stream.destroy();
        }
      });
    }
    return;
  }

  const req = st.queue.shift();
  st.writing = true;
  let called = false;
  function onWriteDone(err) {
    if (called) return;
    called = true;
    st.writing = false;
    st.length -= req.size;
    if (st.length < 0) st.length = 0;
    if (typeof req.cb === "function") {
      req.cb(err || null);
    }
    if (err) {
      stream.destroy(err);
      return;
    }
    pumpWritable(stream);
  }
  try {
    stream._write(req.chunk, req.encoding, onWriteDone);
  } catch (err) {
    onWriteDone(err);
  }
}

Writable.prototype.write = function write(chunk, encoding, cb) {
  const st = this._writableState;
  if (typeof encoding === "function") {
    cb = encoding;
    encoding = st.defaultEncoding || "utf8";
  }
  if (encoding === undefined) encoding = st.defaultEncoding || "utf8";

  if (st.ended || st.destroyed) {
    const err = new Error("write after end");
    err.code = "ERR_STREAM_WRITE_AFTER_END";
    if (typeof cb === "function") queueMicrotask(() => cb(err));
    this.emit("error", err);
    return false;
  }

  if (!st.objectMode && st.decodeStrings && typeof chunk === "string") {
    chunk = (typeof Buffer !== "undefined" && typeof Buffer.from === "function")
      ? Buffer.from(chunk, encoding)
      : toUint8Array(chunk, encoding);
    encoding = "buffer";
  }

  const size = chunkSize(chunk, st.objectMode);
  st.length += size;
  st.queue.push({ chunk, encoding, cb, size });
  pumpWritable(this);

  const ok = st.length < st.highWaterMark;
  if (!ok) st.needDrain = true;
  return ok;
};

Writable.prototype.end = function end(chunk, encoding, cb) {
  const st = this._writableState;
  if (typeof chunk === "function") {
    cb = chunk;
    chunk = undefined;
    encoding = undefined;
  } else if (typeof encoding === "function") {
    cb = encoding;
    encoding = undefined;
  }
  if (chunk !== undefined && chunk !== null) {
    this.write(chunk, encoding);
  }
  if (typeof cb === "function") {
    if (st.finished) {
      queueMicrotask(cb);
    } else {
      st.finishCallbacks.push(cb);
    }
  }
  st.ending = true;
  st.ended = true;
  st.corked = 0;
  pumpWritable(this);
  return this;
};

Writable.prototype.cork = function cork() {
  this._writableState.corked++;
};

Writable.prototype.uncork = function uncork() {
  const st = this._writableState;
  if (st.corked > 0) {
    st.corked--;
    if (st.corked === 0) pumpWritable(this);
  }
};

function drainWritableOnDestroy(stream, err) {
  const st = stream._writableState;
  if (!st || st.drainedOnDestroy) return;
  st.drainedOnDestroy = true;
  const settleErr = err || Object.assign(new Error("Stream was destroyed"), { code: "ERR_STREAM_DESTROYED" });
  const pendingTransform = st.pendingTransformCb;
  st.pendingTransformCb = null;
  const queued = st.queue.splice(0);
  st.length = 0;
  const finishCbs = st.finishCallbacks.splice(0);
  if (typeof pendingTransform === "function") {
    try { pendingTransform(settleErr); } catch (_) {}
  }
  for (let i = 0; i < queued.length; i++) {
    if (typeof queued[i].cb === "function") {
      try { queued[i].cb(settleErr); } catch (_) {}
    }
  }
  for (let i = 0; i < finishCbs.length; i++) {
    try { finishCbs[i](settleErr); } catch (_) {}
  }
}

Writable.prototype.destroy = function destroy(err, cb) {
  const st = this._writableState;
  if (st.destroyed) {
    if (typeof cb === "function") cb(err);
    return this;
  }
  st.destroyed = true;
  this.writable = false;
  if (err) st.errored = err;
  const self = this;
  this._destroy(err || null, function (destroyErr) {
    const finalErr = destroyErr || err || null;
    drainWritableOnDestroy(self, finalErr);
    if (typeof cb === "function") cb(finalErr);
    queueMicrotask(function () {
      if (finalErr) self.emit("error", finalErr);
      if (!st.closed) {
        st.closed = true;
        self.emit("close");
      }
    });
  });
  return this;
};

// ---------------- Duplex ----------------
function Duplex(options) {
  if (!(this instanceof Duplex)) return new Duplex(options);
  Stream.call(this, options);
  initReadable(this, options);
  initWritable(this, options);
}
Object.setPrototypeOf(Duplex.prototype, Readable.prototype);
Object.setPrototypeOf(Duplex, Readable);

// Copy Writable methods & accessors onto Duplex.prototype without clobbering Readable.
for (const key of Object.getOwnPropertyNames(Writable.prototype)) {
  if (key === "constructor" || key === "destroy" || key === "_destroy") continue;
  if (!Object.prototype.hasOwnProperty.call(Duplex.prototype, key) && !Object.prototype.hasOwnProperty.call(Readable.prototype, key)) {
    Object.defineProperty(Duplex.prototype, key, Object.getOwnPropertyDescriptor(Writable.prototype, key));
  }
}

// ---------------- Transform ----------------
function Transform(options) {
  if (!(this instanceof Transform)) return new Transform(options);
  Duplex.call(this, options);
  const opts = options || {};
  if (typeof opts.transform === "function") this._transform = opts.transform;
  if (typeof opts.flush === "function") this._flush = opts.flush;
}
Object.setPrototypeOf(Transform.prototype, Duplex.prototype);
Object.setPrototypeOf(Transform, Duplex);

Transform.prototype._transform = function _transform(chunk, encoding, cb) {
  cb(null, chunk);
};

Transform.prototype._flush = function _flush(cb) {
  cb();
};

Transform.prototype._read = function _read() {
  const ws = this._writableState;
  if (ws && typeof ws.pendingTransformCb === "function") {
    const cb = ws.pendingTransformCb;
    ws.pendingTransformCb = null;
    cb();
  }
};

Transform.prototype._write = function _write(chunk, encoding, cb) {
  const self = this;
  this._transform(chunk, encoding, function (err, data) {
    if (err) {
      cb(err);
      return;
    }
    let hasRoom = true;
    if (data !== undefined && data !== null) {
      hasRoom = self.push(data);
    } else if (self._readableState) {
      hasRoom = self._readableState.length < self._readableState.highWaterMark;
    }
    const rs = self._readableState;
    if (!hasRoom && rs && !rs.destroyed && !rs.ended && rs.flowing !== true) {
      self._writableState.pendingTransformCb = cb;
      return;
    }
    cb();
  });
};

Transform.prototype._final = function _final(cb) {
  const self = this;
  this._flush(function (err, data) {
    if (err) {
      cb(err);
      return;
    }
    if (data !== undefined && data !== null) {
      self.push(data);
    }
    self.push(null);
    cb();
  });
};

// ---------------- PassThrough (callable with OR without new!) ----------------
function PassThrough(options) {
  if (!(this instanceof PassThrough)) return new PassThrough(options);
  Transform.call(this, options);
}
Object.setPrototypeOf(PassThrough.prototype, Transform.prototype);
Object.setPrototypeOf(PassThrough, Transform);

PassThrough.prototype._transform = function _transform(chunk, encoding, cb) {
  cb(null, chunk);
};

// ---------------- finished & pipeline ----------------
function finished(stream, opts, cb) {
  if (typeof opts === "function") {
    cb = opts;
    opts = {};
  }
  opts = opts || {};
  const signal = opts.signal;
  let done = false;

  const isReadable = opts.readable !== undefined ? opts.readable : Boolean(stream._readableState || stream.readable);
  const isWritable = opts.writable !== undefined ? opts.writable : Boolean(stream._writableState || stream.writable);

  let rEnded = !isReadable || Boolean(stream._readableState && stream._readableState.endEmitted);
  let wFinished = !isWritable || Boolean(stream._writableState && stream._writableState.finished);

  function cleanup() {
    stream.removeListener("end", onEnd);
    stream.removeListener("finish", onFinish);
    stream.removeListener("error", onError);
    stream.removeListener("close", onClose);
    if (signal && typeof signal.removeEventListener === "function") {
      signal.removeEventListener("abort", onAbort);
    }
  }

  function settle(err) {
    if (done) return;
    done = true;
    cleanup();
    if (typeof cb === "function") cb(err || undefined);
  }

  function onEnd() {
    rEnded = true;
    if (wFinished) settle(null);
  }
  function onFinish() {
    wFinished = true;
    if (rEnded) settle(null);
  }
  function onError(err) {
    settle(err);
  }
  function onClose() {
    if (rEnded && wFinished) {
      settle(null);
    } else if (stream.errored) {
      settle(stream.errored);
    } else {
      const err = new Error("Premature close");
      err.code = "ERR_STREAM_PREMATURE_CLOSE";
      settle(err);
    }
  }
  function onAbort() {
    const err = signal.reason !== undefined ? signal.reason : Object.assign(new Error("The operation was aborted"), { name: "AbortError", code: "ABORT_ERR" });
    settle(err);
  }

  if (signal && signal.aborted) {
    queueMicrotask(onAbort);
    return cleanup;
  }
  if (rEnded && wFinished) {
    queueMicrotask(() => settle(null));
    return cleanup;
  }
  const rs = stream._readableState;
  const ws = stream._writableState;
  const alreadyClosed = Boolean(
    stream.closed ||
    (isReadable && rs && rs.closed) ||
    (isWritable && ws && ws.closed)
  );
  const alreadyErrored = (opts.error !== false) ? (stream.errored || (rs && rs.errored) || (ws && ws.errored)) : null;
  if (alreadyErrored) {
    queueMicrotask(() => settle(alreadyErrored));
    return cleanup;
  }
  if (alreadyClosed) {
    queueMicrotask(onClose);
    return cleanup;
  }

  if (isReadable) stream.once("end", onEnd);
  if (isWritable) stream.once("finish", onFinish);
  if (opts.error !== false) stream.once("error", onError);
  stream.once("close", onClose);
  if (signal) signal.addEventListener("abort", onAbort, { once: true });

  return cleanup;
}

function pipeline() {
  const args = Array.prototype.slice.call(arguments);
  const cb = typeof args[args.length - 1] === "function" ? args.pop() : null;
  const streams = Array.isArray(args[0]) ? args[0].slice() : args;
  if (streams.length < 2) {
    const err = new TypeError("pipeline requires at least 2 streams");
    if (cb) { queueMicrotask(() => cb(err)); return; }
    throw err;
  }

  let settled = false;
  let remaining = streams.length;
  const cleanups = [];

  function done(err) {
    if (settled) return;
    settled = true;
    for (let i = 0; i < cleanups.length; i++) {
      try { cleanups[i](); } catch (_) {}
    }
    if (err) {
      for (let i = 0; i < streams.length; i++) {
        if (streams[i] && typeof streams[i].destroy === "function" && !streams[i].destroyed) {
          streams[i].destroy();
        }
      }
    }
    if (cb) cb(err || undefined);
  }

  for (let i = 0; i < streams.length; i++) {
    const s = streams[i];
    const isFirst = i === 0;
    const isLast = i === streams.length - 1;
    const stageOpts = {
      readable: !isLast,
      writable: !isFirst,
      error: true,
    };
    const cleanup = finished(s, stageOpts, function (err) {
      if (err) {
        done(err);
        return;
      }
      remaining--;
      if (remaining === 0) {
        done(null);
      }
    });
    cleanups.push(cleanup);
  }
  for (let i = 0; i < streams.length - 1; i++) {
    streams[i].pipe(streams[i + 1]);
  }
  return streams[streams.length - 1];
}

Stream.Stream = Stream;
Stream.Readable = Readable;
Stream.Writable = Writable;
Stream.Duplex = Duplex;
Stream.Transform = Transform;
Stream.PassThrough = PassThrough;
Stream.finished = finished;
Stream.pipeline = pipeline;

module.exports = Stream;
`

const streamPromisesJS = `"use strict";
const stream = require("stream");

function finished(s, options) {
  return new Promise(function (resolve, reject) {
    stream.finished(s, options || {}, function (err) {
      if (err) reject(err);
      else resolve();
    });
  });
}

function pipeline() {
  const args = Array.prototype.slice.call(arguments);
  let opts = {};
  if (args.length > 0) {
    const last = args[args.length - 1];
    if (last && typeof last === "object" && !Array.isArray(last) && typeof last.pipe !== "function" && typeof last.write !== "function" && typeof last[Symbol.asyncIterator] !== "function") {
      opts = args.pop();
    }
  }
  const streams = Array.isArray(args[0]) ? args[0].slice() : args;
  const signal = opts && opts.signal;

  return new Promise(function (resolve, reject) {
    if (signal && signal.aborted) {
      reject(signal.reason !== undefined ? signal.reason : Object.assign(new Error("The operation was aborted"), { name: "AbortError", code: "ABORT_ERR" }));
      return;
    }
    let settled = false;
    function onAbort() {
      if (settled) return;
      settled = true;
      for (let i = 0; i < streams.length; i++) {
        if (streams[i] && typeof streams[i].destroy === "function" && !streams[i].destroyed) {
          streams[i].destroy();
        }
      }
      reject(signal.reason !== undefined ? signal.reason : Object.assign(new Error("The operation was aborted"), { name: "AbortError", code: "ABORT_ERR" }));
    }
    if (signal) signal.addEventListener("abort", onAbort, { once: true });

    stream.pipeline(streams, function (err) {
      if (signal && typeof signal.removeEventListener === "function") {
        signal.removeEventListener("abort", onAbort);
      }
      if (settled) return;
      settled = true;
      if (err) reject(err);
      else resolve();
    });
  });
}

module.exports = { finished, pipeline };
`

const streamWebJS = `"use strict";

class CountQueuingStrategy {
  constructor(init) {
    if (!init || typeof init.highWaterMark !== "number") {
      throw new TypeError("CountQueuingStrategy requires { highWaterMark }");
    }
    this.highWaterMark = init.highWaterMark;
  }
  size() {
    return 1;
  }
}

class ByteLengthQueuingStrategy {
  constructor(init) {
    if (!init || typeof init.highWaterMark !== "number") {
      throw new TypeError("ByteLengthQueuingStrategy requires { highWaterMark }");
    }
    this.highWaterMark = init.highWaterMark;
  }
  size(chunk) {
    return chunk && typeof chunk.byteLength === "number" ? chunk.byteLength : 0;
  }
}

class ReadableStream {
  constructor(underlyingSource, strategy) {
    this._source = underlyingSource || {};
    this._strategy = strategy || { highWaterMark: 1, size: () => 1 };
    this._queue = [];
    this._waiters = [];
    this._closed = false;
    this._errored = false;
    this._error = null;
    this._locked = false;

    const self = this;
    this._controller = {
      get desiredSize() {
        if (self._errored) return null;
        if (self._closed) return 0;
        const hwm = typeof self._strategy.highWaterMark === "number" ? self._strategy.highWaterMark : 1;
        return hwm - self._queue.length;
      },
      enqueue(chunk) {
        if (self._closed || self._errored) {
          throw new TypeError("Cannot enqueue into a closed or errored ReadableStream");
        }
        if (self._waiters.length > 0) {
          self._waiters.shift().resolve({ value: chunk, done: false });
        } else {
          self._queue.push(chunk);
        }
      },
      close() {
        if (self._closed || self._errored) return;
        self._closed = true;
        while (self._waiters.length > 0) {
          self._waiters.shift().resolve({ value: undefined, done: true });
        }
      },
      error(e) {
        if (self._closed || self._errored) return;
        self._errored = true;
        self._error = e;
        self._queue.length = 0;
        while (self._waiters.length > 0) {
          self._waiters.shift().reject(e);
        }
      },
    };

    if (typeof this._source.start === "function") {
      try {
        const res = this._source.start(this._controller);
        if (res && typeof res.then === "function") {
          res.catch((e) => this._controller.error(e));
        }
      } catch (e) {
        this._controller.error(e);
      }
    }
  }

  get locked() {
    return this._locked;
  }

  getReader() {
    if (this._locked) {
      throw new TypeError("ReadableStream is already locked");
    }
    this._locked = true;
    const self = this;
    let released = false;
    const readerWaiters = [];
    return {
      read() {
        if (released) return Promise.reject(new TypeError("Reader has been released"));
        if (self._errored) {
          return Promise.reject(self._error);
        }
        if (self._queue.length > 0) {
          return Promise.resolve({ value: self._queue.shift(), done: false });
        }
        if (self._closed) {
          return Promise.resolve({ value: undefined, done: true });
        }
        if (typeof self._source.pull === "function") {
          Promise.resolve().then(() => self._source.pull(self._controller)).catch((e) => self._controller.error(e));
        }
        return new Promise(function (resolve, reject) {
          const entry = {
            resolve(val) {
              const i = readerWaiters.indexOf(entry);
              if (i >= 0) readerWaiters.splice(i, 1);
              resolve(val);
            },
            reject(err) {
              const i = readerWaiters.indexOf(entry);
              if (i >= 0) readerWaiters.splice(i, 1);
              reject(err);
            },
          };
          readerWaiters.push(entry);
          self._waiters.push(entry);
        });
      },
      cancel(reason) {
        if (released) return Promise.reject(new TypeError("Reader has been released"));
        self._closed = true;
        self._queue.length = 0;
        while (self._waiters.length > 0) {
          self._waiters.shift().resolve({ value: undefined, done: true });
        }
        if (typeof self._source.cancel === "function") {
          return Promise.resolve(self._source.cancel(reason));
        }
        return Promise.resolve();
      },
      releaseLock() {
        if (released) return;
        released = true;
        self._locked = false;
        const relErr = new TypeError("Reader lock was released");
        while (readerWaiters.length > 0) {
          const entry = readerWaiters.shift();
          const idx = self._waiters.indexOf(entry);
          if (idx >= 0) self._waiters.splice(idx, 1);
          entry.reject(relErr);
        }
      },
    };
  }

  pipeThrough(transform) {
    const reader = this.getReader();
    const writer = transform.writable.getWriter();
    (async () => {
      try {
        while (true) {
          const { value, done } = await reader.read();
          if (done) {
            await writer.close();
            break;
          }
          await writer.write(value);
        }
      } catch (err) {
        await writer.abort(err);
      } finally {
        reader.releaseLock();
        writer.releaseLock();
      }
    })();
    return transform.readable;
  }

  async pipeTo(dest) {
    const reader = this.getReader();
    const writer = dest.getWriter();
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) {
          await writer.close();
          break;
        }
        await writer.write(value);
      }
    } catch (err) {
      await writer.abort(err);
      throw err;
    } finally {
      reader.releaseLock();
      writer.releaseLock();
    }
  }

  async *[Symbol.asyncIterator]() {
    const reader = this.getReader();
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) return;
        yield value;
      }
    } finally {
      reader.releaseLock();
    }
  }
}

class WritableStream {
  constructor(underlyingSink, strategy) {
    this._sink = underlyingSink || {};
    this._strategy = strategy || { highWaterMark: 1, size: () => 1 };
    this._locked = false;
    this._closed = false;
    this._errored = false;
    this._error = null;
    this._controller = {
      error: (e) => {
        this._errored = true;
        this._error = e;
      },
    };
    if (typeof this._sink.start === "function") {
      this._chain = Promise.resolve().then(() => this._sink.start(this._controller));
    } else {
      this._chain = Promise.resolve();
    }
  }

  get locked() {
    return this._locked;
  }

  getWriter() {
    if (this._locked) {
      throw new TypeError("WritableStream is already locked");
    }
    this._locked = true;
    const self = this;
    let released = false;
    return {
      ready: Promise.resolve(),
      write(chunk) {
        if (released) return Promise.reject(new TypeError("Writer has been released"));
        if (self._errored) return Promise.reject(self._error);
        if (self._closed) return Promise.reject(new TypeError("WritableStream is closed"));
        const p = self._chain.then(function () {
          if (self._errored) throw self._error;
          if (typeof self._sink.write === "function") {
            return self._sink.write(chunk, self._controller);
          }
        });
        self._chain = p.catch(function (err) {
          self._errored = true;
          self._error = err;
        });
        return p;
      },
      close() {
        if (released) return Promise.reject(new TypeError("Writer has been released"));
        if (self._errored) return Promise.reject(self._error);
        self._closed = true;
        const p = self._chain.then(function () {
          if (self._errored) throw self._error;
          if (typeof self._sink.close === "function") {
            return self._sink.close();
          }
        });
        self._chain = p.catch(function (err) {
          self._errored = true;
          self._error = err;
        });
        return p;
      },
      abort(reason) {
        if (released) return Promise.reject(new TypeError("Writer has been released"));
        self._errored = true;
        self._error = reason;
        if (typeof self._sink.abort === "function") {
          return Promise.resolve(self._sink.abort(reason));
        }
        return Promise.resolve();
      },
      releaseLock() {
        released = true;
        self._locked = false;
      },
    };
  }
}

class TransformStream {
  constructor(transformer, writableStrategy, readableStrategy) {
    const t = transformer || {};
    let readCtrl = null;

    this.readable = new ReadableStream({
      start(controller) {
        readCtrl = controller;
      },
    }, readableStrategy);

    const transformController = {
      get desiredSize() {
        return readCtrl ? readCtrl.desiredSize : 0;
      },
      enqueue(chunk) {
        readCtrl.enqueue(chunk);
      },
      error(reason) {
        readCtrl.error(reason);
      },
      terminate() {
        readCtrl.close();
      },
    };

    let writableRef = null;
    function failTransform(reason) {
      if (readCtrl) readCtrl.error(reason);
      if (writableRef && writableRef._controller) {
        writableRef._controller.error(reason);
      }
    }

    this.writable = new WritableStream({
      start() {
        if (typeof t.start === "function") {
          return Promise.resolve().then(() => t.start(transformController)).catch((err) => {
            failTransform(err);
            throw err;
          });
        }
      },
      write(chunk) {
        if (typeof t.transform === "function") {
          return Promise.resolve().then(() => t.transform(chunk, transformController)).catch((err) => {
            failTransform(err);
            throw err;
          });
        }
        try {
          transformController.enqueue(chunk);
        } catch (err) {
          failTransform(err);
          throw err;
        }
      },
      close() {
        const finish = () => readCtrl.close();
        if (typeof t.flush === "function") {
          return Promise.resolve().then(() => t.flush(transformController)).then(finish, (err) => {
            failTransform(err);
            throw err;
          });
        }
        finish();
      },
      abort(reason) {
        failTransform(reason);
      },
    }, writableStrategy);
    writableRef = this.writable;
  }
}

module.exports = {
  ReadableStream,
  WritableStream,
  TransformStream,
  CountQueuingStrategy,
  ByteLengthQueuingStrategy,
};
`
