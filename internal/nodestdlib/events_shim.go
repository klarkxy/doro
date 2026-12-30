package nodestdlib

const eventsJS = `"use strict";

const errorMonitor = Symbol.for("nodejs.events.errorMonitor");
const captureRejectionSymbol = Symbol.for("nodejs.rejection");

function EventEmitter(opts) {
  if (!(this instanceof EventEmitter)) {
    return new EventEmitter(opts);
  }
  this._events = Object.create(null);
  this._eventsCount = 0;
  this._maxListeners = undefined;
  if (opts && opts.captureRejections !== undefined) {
    this._captureRejections = Boolean(opts.captureRejections);
  }
}

EventEmitter.defaultMaxListeners = 10;
EventEmitter.errorMonitor = errorMonitor;
EventEmitter.captureRejectionSymbol = captureRejectionSymbol;
EventEmitter.captureRejections = false;
EventEmitter.EventEmitter = EventEmitter;

function ensureEvents(em) {
  if (!em._events) {
    em._events = Object.create(null);
    em._eventsCount = 0;
  }
  return em._events;
}

function checkListener(listener) {
  if (typeof listener !== "function") {
    const err = new TypeError('The "listener" argument must be of type Function.');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
}

EventEmitter.prototype.setMaxListeners = function setMaxListeners(n) {
  if (typeof n !== "number" || n < 0 || Number.isNaN(n)) {
    throw new RangeError('The value of "n" is out of range. It must be a non-negative number.');
  }
  this._maxListeners = n;
  return this;
};

EventEmitter.prototype.getMaxListeners = function getMaxListeners() {
  if (this._maxListeners === undefined) {
    return EventEmitter.defaultMaxListeners;
  }
  return this._maxListeners;
};

function addListenerInternal(em, type, listener, prepend) {
  checkListener(listener);
  const events = ensureEvents(em);
  if (events.newListener !== undefined) {
    em.emit("newListener", type, listener.listener ? listener.listener : listener);
  }
  const existing = events[type];
  if (existing === undefined) {
    events[type] = listener;
    em._eventsCount++;
  } else if (typeof existing === "function") {
    events[type] = prepend ? [listener, existing] : [existing, listener];
  } else if (prepend) {
    existing.unshift(listener);
  } else {
    existing.push(listener);
  }
  return em;
}

EventEmitter.prototype.addListener = function addListener(type, listener) {
  return addListenerInternal(this, type, listener, false);
};

EventEmitter.prototype.on = EventEmitter.prototype.addListener;

EventEmitter.prototype.prependListener = function prependListener(type, listener) {
  return addListenerInternal(this, type, listener, true);
};

function wrapOnce(em, type, listener) {
  checkListener(listener);
  let fired = false;
  function onceWrapper() {
    if (!fired) {
      fired = true;
      em.removeListener(type, onceWrapper);
      return listener.apply(em, arguments);
    }
  }
  onceWrapper.listener = listener;
  return onceWrapper;
}

EventEmitter.prototype.once = function once(type, listener) {
  return addListenerInternal(this, type, wrapOnce(this, type, listener), false);
};

EventEmitter.prototype.prependOnceListener = function prependOnceListener(type, listener) {
  return addListenerInternal(this, type, wrapOnce(this, type, listener), true);
};

EventEmitter.prototype.removeListener = function removeListener(type, listener) {
  checkListener(listener);
  const events = this._events;
  if (!events) return this;
  const list = events[type];
  if (list === undefined) return this;

  if (list === listener || list.listener === listener) {
    delete events[type];
    this._eventsCount--;
    if (events.removeListener !== undefined) {
      this.emit("removeListener", type, list.listener || listener);
    }
  } else if (Array.isArray(list)) {
    let pos = -1;
    let orig = listener;
    for (let i = list.length - 1; i >= 0; i--) {
      if (list[i] === listener || list[i].listener === listener) {
        orig = list[i].listener || list[i];
        pos = i;
        break;
      }
    }
    if (pos < 0) return this;
    list.splice(pos, 1);
    if (list.length === 1) {
      events[type] = list[0];
    } else if (list.length === 0) {
      delete events[type];
      this._eventsCount--;
    }
    if (events.removeListener !== undefined) {
      this.emit("removeListener", type, orig);
    }
  }
  return this;
};

EventEmitter.prototype.off = EventEmitter.prototype.removeListener;

EventEmitter.prototype.removeAllListeners = function removeAllListeners(type) {
  const events = this._events;
  if (!events) return this;
  if (arguments.length === 0) {
    const keys = Reflect.ownKeys(events);
    for (let i = 0; i < keys.length; i++) {
      const key = keys[i];
      if (key === "removeListener") continue;
      this.removeAllListeners(key);
    }
    this.removeAllListeners("removeListener");
    this._events = Object.create(null);
    this._eventsCount = 0;
    return this;
  }
  const listeners = events[type];
  if (listeners !== undefined) {
    delete events[type];
    this._eventsCount--;
    if (events.removeListener !== undefined) {
      if (typeof listeners === "function") {
        this.emit("removeListener", type, listeners.listener || listeners);
      } else if (Array.isArray(listeners)) {
        for (let i = listeners.length - 1; i >= 0; i--) {
          this.emit("removeListener", type, listeners[i].listener || listeners[i]);
        }
      }
    }
  }
  return this;
};

EventEmitter.prototype.emit = function emit(type) {
  const doError = type === "error";
  const events = this._events;
  if (events !== undefined) {
    if (doError && events[errorMonitor] !== undefined) {
      const args = Array.prototype.slice.call(arguments, 1);
      const mon = events[errorMonitor];
      if (typeof mon === "function") {
        mon.apply(this, args);
      } else if (Array.isArray(mon)) {
        const copy = mon.slice();
        for (let i = 0; i < copy.length; i++) {
          copy[i].apply(this, args);
        }
      }
    }
  } else if (!doError) {
    return false;
  }

  const handler = events ? events[type] : undefined;
  if (handler === undefined) {
    if (doError) {
      const er = arguments.length > 1 ? arguments[1] : undefined;
      if (er instanceof Error) throw er;
      const err = new Error("Unhandled error." + (er !== undefined ? " (" + String(er) + ")" : ""));
      err.context = er;
      throw err;
    }
    return false;
  }

  const args = Array.prototype.slice.call(arguments, 1);
  const capture = this._captureRejections !== undefined ? this._captureRejections : Boolean(EventEmitter.captureRejections);
  const self = this;
  const invokeListener = function (fn) {
    const res = fn.apply(self, args);
    if (capture && res !== null && (typeof res === "object" || typeof res === "function") && typeof res.then === "function") {
      if (type === "error") {
        // Prevent recursive rejection loops from async error listeners.
        res.then(undefined, function (err) {
          queueMicrotask(function () { throw err; });
        });
      } else {
        res.then(undefined, function (err) {
          const custom = self[captureRejectionSymbol];
          if (typeof custom === "function") {
            custom.apply(self, [err, type].concat(args));
          } else {
            const prevCapture = self._captureRejections;
            self._captureRejections = false;
            try {
              self.emit("error", err);
            } finally {
              self._captureRejections = prevCapture;
            }
          }
        });
      }
    }
  };
  if (typeof handler === "function") {
    invokeListener(handler);
  } else {
    const copy = handler.slice();
    for (let i = 0; i < copy.length; i++) {
      invokeListener(copy[i]);
    }
  }
  return true;
};

EventEmitter.prototype.rawListeners = function rawListeners(type) {
  const events = this._events;
  if (!events) return [];
  const list = events[type];
  if (list === undefined) return [];
  if (typeof list === "function") return [list];
  return list.slice();
};

EventEmitter.prototype.listeners = function listeners(type) {
  return this.rawListeners(type).map(function (fn) {
    return fn.listener ? fn.listener : fn;
  });
};

EventEmitter.prototype.listenerCount = function listenerCount(type, listener) {
  const events = this._events;
  if (!events) return 0;
  const list = events[type];
  if (list === undefined) return 0;
  if (typeof list === "function") {
    if (listener === undefined) return 1;
    return list === listener || list.listener === listener ? 1 : 0;
  }
  if (listener === undefined) return list.length;
  let count = 0;
  for (let i = 0; i < list.length; i++) {
    if (list[i] === listener || list[i].listener === listener) count++;
  }
  return count;
};

EventEmitter.prototype.eventNames = function eventNames() {
  if (!this._events || this._eventsCount === 0) return [];
  return Reflect.ownKeys(this._events);
};

function makeAbortError(signal) {
  if (signal && signal.reason !== undefined) {
    return signal.reason;
  }
  const err = new Error("The operation was aborted");
  err.name = "AbortError";
  err.code = "ABORT_ERR";
  return err;
}

function isEventTarget(emitter) {
  return emitter != null && typeof emitter.addEventListener === "function" && typeof emitter.on !== "function";
}

EventEmitter.once = function onceStatic(emitter, name, options) {
  const signal = options && options.signal;
  if (signal && signal.aborted) {
    return Promise.reject(makeAbortError(signal));
  }
  return new Promise(function (resolve, reject) {
    const targetMode = isEventTarget(emitter);
    let settled = false;

    function cleanup() {
      if (targetMode) {
        emitter.removeEventListener(name, onEvent);
      } else {
        if (typeof emitter.removeListener === "function") {
          emitter.removeListener(name, onEvent);
          if (name !== "error") {
            emitter.removeListener("error", onError);
          }
        }
      }
      if (signal && typeof signal.removeEventListener === "function") {
        signal.removeEventListener("abort", onAbort);
      }
    }

    function onEvent() {
      if (settled) return;
      settled = true;
      cleanup();
      resolve(Array.prototype.slice.call(arguments));
    }

    function onError(err) {
      if (settled) return;
      settled = true;
      cleanup();
      reject(err);
    }

    function onAbort() {
      if (settled) return;
      settled = true;
      cleanup();
      reject(makeAbortError(signal));
    }

    if (signal) {
      signal.addEventListener("abort", onAbort, { once: true });
    }
    if (settled) {
      cleanup();
      return;
    }
    if (targetMode) {
      emitter.addEventListener(name, onEvent, { once: true });
      if (settled) cleanup();
    } else {
      emitter.once(name, onEvent);
      if (settled) {
        cleanup();
        return;
      }
      if (name !== "error") {
        emitter.once("error", onError);
        if (settled) {
          cleanup();
        }
      }
    }
  });
};

EventEmitter.on = function onStatic(emitter, event, options) {
  const signal = options && options.signal;
  const closeEvents = options && Array.isArray(options.close) ? options.close : [];
  const targetMode = isEventTarget(emitter);

  const unconsumedEvents = [];
  const unconsumedPromises = [];
  let error = null;
  let hasError = false;
  let finished = false;

  function cleanup() {
    if (targetMode) {
      emitter.removeEventListener(event, eventHandler);
      for (let i = 0; i < closeEvents.length; i++) {
        emitter.removeEventListener(closeEvents[i], closeHandler);
      }
    } else if (typeof emitter.removeListener === "function") {
      emitter.removeListener(event, eventHandler);
      if (event !== "error") {
        emitter.removeListener("error", errorHandler);
      }
      for (let i = 0; i < closeEvents.length; i++) {
        emitter.removeListener(closeEvents[i], closeHandler);
      }
    }
    if (signal && typeof signal.removeEventListener === "function") {
      signal.removeEventListener("abort", abortHandler);
    }
  }

  function eventHandler() {
    if (finished) return;
    const args = Array.prototype.slice.call(arguments);
    if (unconsumedPromises.length > 0) {
      const p = unconsumedPromises.shift();
      p.resolve({ value: args, done: false });
    } else {
      unconsumedEvents.push(args);
    }
  }

  function errorHandler(err) {
    if (finished) return;
    finished = true;
    cleanup();
    if (unconsumedPromises.length > 0) {
      while (unconsumedPromises.length > 0) {
        unconsumedPromises.shift().reject(err);
      }
    } else {
      error = err;
      hasError = true;
    }
  }

  function closeHandler() {
    if (finished) return;
    finished = true;
    cleanup();
    while (unconsumedPromises.length > 0) {
      unconsumedPromises.shift().resolve({ value: undefined, done: true });
    }
  }

  function abortHandler() {
    errorHandler(makeAbortError(signal));
  }

  if (signal && signal.aborted) {
    finished = true;
    error = makeAbortError(signal);
    hasError = true;
  } else {
    if (signal) {
      signal.addEventListener("abort", abortHandler, { once: true });
    }
    if (!finished) {
      if (targetMode) {
        emitter.addEventListener(event, eventHandler);
        if (finished) {
          cleanup();
        } else {
          for (let i = 0; i < closeEvents.length; i++) {
            if (finished) break;
            emitter.addEventListener(closeEvents[i], closeHandler);
          }
          if (finished) cleanup();
        }
      } else {
        emitter.on(event, eventHandler);
        if (finished) {
          cleanup();
        } else {
          if (event !== "error") {
            emitter.on("error", errorHandler);
          }
          if (finished) {
            cleanup();
          } else {
            for (let i = 0; i < closeEvents.length; i++) {
              if (finished) break;
              emitter.on(closeEvents[i], closeHandler);
            }
            if (finished) cleanup();
          }
        }
      }
    }
  }

  const iterator = {
    next() {
      if (unconsumedEvents.length > 0) {
        return Promise.resolve({ value: unconsumedEvents.shift(), done: false });
      }
      if (hasError) {
        const err = error;
        error = null;
        hasError = false;
        return Promise.reject(err);
      }
      if (finished) {
        return Promise.resolve({ value: undefined, done: true });
      }
      return new Promise(function (resolve, reject) {
        unconsumedPromises.push({ resolve, reject });
      });
    },
    return() {
      finished = true;
      cleanup();
      while (unconsumedPromises.length > 0) {
        unconsumedPromises.shift().resolve({ value: undefined, done: true });
      }
      return Promise.resolve({ value: undefined, done: true });
    },
    throw(err) {
      finished = true;
      cleanup();
      while (unconsumedPromises.length > 0) {
        unconsumedPromises.shift().reject(err);
      }
      error = null;
      hasError = false;
      return Promise.reject(err);
    },
    [Symbol.asyncIterator]() {
      return this;
    },
  };
  return iterator;
};

EventEmitter.getEventListeners = function getEventListeners(emitterOrTarget, name) {
  if (emitterOrTarget && typeof emitterOrTarget.listeners === "function") {
    return emitterOrTarget.listeners(name);
  }
  const k = globalThis.EventTarget && globalThis.EventTarget._kListeners;
  if (k && emitterOrTarget && emitterOrTarget[k]) {
    const list = emitterOrTarget[k][String(name)];
    return list ? list.map(function (e) { return e.listener; }) : [];
  }
  return [];
};

EventEmitter.setMaxListeners = function setMaxListeners(n) {
  if (typeof n !== "number" || n < 0 || Number.isNaN(n)) {
    throw new RangeError('The value of "n" is out of range.');
  }
  if (arguments.length === 1) {
    EventEmitter.defaultMaxListeners = n;
    return;
  }
  for (let i = 1; i < arguments.length; i++) {
    const t = arguments[i];
    if (t && typeof t.setMaxListeners === "function") {
      t.setMaxListeners(n);
    }
  }
};

EventEmitter.listenerCount = function listenerCount(emitter, type) {
  if (emitter && typeof emitter.listenerCount === "function") {
    return emitter.listenerCount(type);
  }
  return 0;
};

module.exports = EventEmitter;
`
