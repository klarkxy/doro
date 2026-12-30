package nodestdlib

import (
	"fmt"
	"strconv"
)

func buildGlobalsBootstrapJS(opts Options, preserveProcess bool) string {
	header := fmt.Sprintf(
		"\"use strict\";\n(function () {\n  const g = globalThis;\n  const _clock = require(%s);\n  const _nodePlatform = %s;\n  const _nodeArch = %s;\n  const _nodeVersion = %s;\n  const _preserveProcess = %t;\n",
		strconv.Quote(internalClockMod),
		strconv.Quote(opts.Platform),
		strconv.Quote(opts.Arch),
		strconv.Quote(opts.NodeVersion),
		preserveProcess,
	)
	return header + globalsBootstrapJSBody
}

const globalsBootstrapJSBody = `

  // 1. global === globalThis (NEVER define window or self!)
  if (typeof g.global === "undefined") {
    Object.defineProperty(g, "global", {
      value: g,
      writable: true,
      enumerable: false,
      configurable: true,
    });
  }

  // 2. Error.captureStackTrace
  if (typeof Error.captureStackTrace !== "function") {
    Error.captureStackTrace = function captureStackTrace(target, constructorOpt) {
      if (target === null || (typeof target !== "object" && typeof target !== "function")) {
        throw new TypeError("The \"targetObject\" argument must be an object");
      }
      const err = new Error();
      let stack = typeof err.stack === "string" ? err.stack : "";
      if (stack) {
        const lines = stack.split("\n");
        let start = 1;
        // Drop captureStackTrace frame itself.
        if (lines.length > 1 && lines[1].indexOf("captureStackTrace") !== -1) {
          start = 2;
        }
        if (typeof constructorOpt === "function" && constructorOpt.name) {
          for (let i = start; i < lines.length; i++) {
            if (lines[i].indexOf(constructorOpt.name) !== -1) {
              start = i + 1;
              break;
            }
          }
        }
        const header = (target.name ? String(target.name) : "Error") +
          (target.message ? ": " + String(target.message) : "");
        stack = [header].concat(lines.slice(start)).join("\n");
      }
      Object.defineProperty(target, "stack", {
        value: stack,
        writable: true,
        enumerable: false,
        configurable: true,
      });
    };
  }

  // 3. DOMException
  if (typeof g.DOMException === "undefined") {
    const DOM_ERROR_CODES = {
      IndexSizeError: 1,
      HierarchyRequestError: 3,
      WrongDocumentError: 4,
      InvalidCharacterError: 5,
      NoModificationAllowedError: 7,
      NotFoundError: 8,
      NotSupportedError: 9,
      InUseAttributeError: 10,
      InvalidStateError: 11,
      SyntaxError: 12,
      InvalidModificationError: 13,
      NamespaceError: 14,
      InvalidAccessError: 15,
      TypeMismatchError: 17,
      SecurityError: 18,
      NetworkError: 19,
      AbortError: 20,
      URLMismatchError: 21,
      QuotaExceededError: 22,
      TimeoutError: 23,
      InvalidNodeTypeError: 24,
      DataCloneError: 25,
    };
    class DOMException extends Error {
      constructor(message, name) {
        super(message === undefined ? "" : String(message));
        this.name = name === undefined ? "Error" : String(name);
        this.code = DOM_ERROR_CODES[this.name] || 0;
      }
    }
    g.DOMException = DOMException;
  }

  // 4. Event & EventTarget
  if (typeof g.Event === "undefined") {
    class Event {
      constructor(type, init) {
        if (arguments.length < 1) {
          throw new TypeError("Failed to construct 'Event': 1 argument required");
        }
        const opts = init || {};
        this.type = String(type);
        this.bubbles = Boolean(opts.bubbles);
        this.cancelable = Boolean(opts.cancelable);
        this.composed = Boolean(opts.composed);
        this.defaultPrevented = false;
        this.target = null;
        this.currentTarget = null;
        this.srcElement = null;
        this.eventPhase = 0;
        this.isTrusted = false;
        this.timeStamp = _clock.nowMs();
        this._stopPropagation = false;
        this._stopImmediate = false;
      }
      preventDefault() {
        if (this.cancelable) this.defaultPrevented = true;
      }
      stopPropagation() {
        this._stopPropagation = true;
      }
      stopImmediatePropagation() {
        this._stopPropagation = true;
        this._stopImmediate = true;
      }
      composedPath() {
        return this.currentTarget ? [this.currentTarget] : [];
      }
    }
    Event.NONE = 0;
    Event.CAPTURING_PHASE = 1;
    Event.AT_TARGET = 2;
    Event.BUBBLING_PHASE = 3;
    g.Event = Event;
  }

  if (typeof g.EventTarget === "undefined") {
    const kListeners = Symbol("doro.eventTarget.listeners");
    class EventTarget {
      constructor() {
        this[kListeners] = Object.create(null);
      }
      addEventListener(type, listener, options) {
        if (listener == null) return;
        const fn = typeof listener === "function" ? listener : (typeof listener.handleEvent === "function" ? listener : null);
        if (!fn) return;
        const key = String(type);
        const opts = typeof options === "boolean" ? { capture: options } : (options || {});
        const capture = Boolean(opts.capture);
        const once = Boolean(opts.once);
        const signal = opts.signal;
        if (signal && signal.aborted) return;

        let list = this[kListeners][key];
        if (!list) {
          list = [];
          this[kListeners][key] = list;
        }
        for (let i = 0; i < list.length; i++) {
          if (list[i].listener === listener && list[i].capture === capture) {
            return;
          }
        }
        const entry = { listener, capture, once, removed: false, cleanupSignal: null };
        list.push(entry);
        if (signal && typeof signal.addEventListener === "function") {
          const self = this;
          const onSigAbort = function onSigAbort() {
            if (entry.removed) return;
            entry.removed = true;
            entry.cleanupSignal = null;
            const cur = self[kListeners][key];
            if (cur) {
              const idx = cur.indexOf(entry);
              if (idx >= 0) cur.splice(idx, 1);
            }
          };
          entry.cleanupSignal = function () {
            signal.removeEventListener("abort", onSigAbort);
          };
          signal.addEventListener("abort", onSigAbort, { once: true });
        }
      }
      removeEventListener(type, listener, options) {
        const key = String(type);
        const list = this[kListeners][key];
        if (!list) return;
        const capture = typeof options === "boolean" ? options : Boolean(options && options.capture);
        for (let i = 0; i < list.length; i++) {
          if (list[i].listener === listener && list[i].capture === capture) {
            const entry = list[i];
            entry.removed = true;
            if (entry.cleanupSignal) {
              const fn = entry.cleanupSignal;
              entry.cleanupSignal = null;
              fn();
            }
            list.splice(i, 1);
            return;
          }
        }
      }
      dispatchEvent(event) {
        if (!event || typeof event.type !== "string") {
          throw new TypeError("Failed to execute 'dispatchEvent': parameter 1 is not of type 'Event'");
        }
        event.target = this;
        event.currentTarget = this;
        event.srcElement = this;
        event.eventPhase = 2;
        const list = this[kListeners][event.type];
        if (list && list.length > 0) {
          const snapshot = list.slice();
          for (let i = 0; i < snapshot.length; i++) {
            if (event._stopImmediate) break;
            const entry = snapshot[i];
            if (entry.removed) continue;
            if (entry.once) {
              entry.removed = true;
              if (entry.cleanupSignal) {
                const fn = entry.cleanupSignal;
                entry.cleanupSignal = null;
                fn();
              }
              const cur = this[kListeners][event.type];
              if (cur) {
                const idx = cur.indexOf(entry);
                if (idx >= 0) cur.splice(idx, 1);
              }
            }
            if (typeof entry.listener === "function") {
              entry.listener.call(this, event);
            } else if (typeof entry.listener.handleEvent === "function") {
              entry.listener.handleEvent(event);
            }
          }
        }
        event.currentTarget = null;
        event.eventPhase = 0;
        return !event.defaultPrevented;
      }
    }
    EventTarget._kListeners = kListeners;
    g.EventTarget = EventTarget;
  }

  // 5. AbortSignal & AbortController
  if (typeof g.AbortSignal === "undefined") {
    const kAbort = Symbol("doro.abortSignal.abort");
    class AbortSignal extends g.EventTarget {
      constructor() {
        super();
        this.aborted = false;
        this.reason = undefined;
        this.onabort = null;
      }
      [kAbort](reason) {
        if (this.aborted) return;
        this.aborted = true;
        this.reason = reason === undefined
          ? new g.DOMException("This operation was aborted", "AbortError")
          : reason;
        const ev = new g.Event("abort");
        if (typeof this.onabort === "function") {
          try {
            this.onabort.call(this, ev);
          } catch (_) {
            // Match DOM behavior: continue dispatching listeners.
          }
        }
        this.dispatchEvent(ev);
      }
      throwIfAborted() {
        if (this.aborted) {
          throw this.reason;
        }
      }
      static abort(reason) {
        const sig = new AbortSignal();
        sig[kAbort](reason);
        return sig;
      }
      static timeout(ms) {
        const delay = Number(ms);
        if (!Number.isFinite(delay) || delay < 0) {
          throw new TypeError("The \"milliseconds\" argument must be a non-negative finite number");
        }
        const sig = new AbortSignal();
        const t = setTimeout(function () {
          sig[kAbort](new g.DOMException("The operation was aborted due to timeout", "TimeoutError"));
        }, delay);
        if (t && typeof t.unref === "function") t.unref();
        return sig;
      }
      static any(signals) {
        const sig = new AbortSignal();
        const list = Array.from(signals || []);
        for (let i = 0; i < list.length; i++) {
          const s = list[i];
          if (!(s instanceof AbortSignal)) {
            throw new TypeError("AbortSignal.any requires AbortSignal instances");
          }
          if (s.aborted) {
            sig[kAbort](s.reason);
            return sig;
          }
        }
        const cleanups = [];
        function detachAll() {
          for (let j = 0; j < cleanups.length; j++) {
            const pair = cleanups[j];
            pair[0].removeEventListener("abort", pair[1]);
          }
          cleanups.length = 0;
        }
        for (let i = 0; i < list.length; i++) {
          const s = list[i];
          const onSourceAbort = function () {
            detachAll();
            sig[kAbort](s.reason);
          };
          cleanups.push([s, onSourceAbort]);
          s.addEventListener("abort", onSourceAbort, { once: true });
        }
        return sig;
      }
    }

    class AbortController {
      constructor() {
        this.signal = new AbortSignal();
      }
      abort(reason) {
        this.signal[kAbort](reason);
      }
    }

    g.AbortSignal = AbortSignal;
    g.AbortController = AbortController;
  }

  // 6. setImmediate & clearImmediate
  if (typeof g.setImmediate !== "function") {
    const _immediates = new Map();
    let _nextImmId = 1;
    g.setImmediate = function setImmediate(callback) {
      if (typeof callback !== "function") {
        throw new TypeError("The \"callback\" argument must be of type function");
      }
      const args = Array.prototype.slice.call(arguments, 1);
      const id = _nextImmId++;
      let active = true;
      let refed = true;
      const timerId = setTimeout(function () {
        if (!_immediates.has(id)) return;
        _immediates.delete(id);
        active = false;
        callback.apply(undefined, args);
      }, 0);
      const handle = {
        _id: id,
        _timer: timerId,
        ref() { refed = true; return this; },
        unref() { refed = false; return this; },
        hasRef() { return refed && active; },
        [Symbol.toPrimitive]() { return id; },
      };
      _immediates.set(id, handle);
      return handle;
    };
    g.clearImmediate = function clearImmediate(handle) {
      if (handle == null) return;
      const id = typeof handle === "object" ? handle._id : handle;
      const entry = _immediates.get(id);
      if (!entry) return;
      _immediates.delete(id);
      clearTimeout(entry._timer);
    };
  }

  // 7. performance
  if (typeof g.performance === "undefined") {
    g.performance = {
      timeOrigin: _clock.timeOrigin,
      now() {
        return _clock.nowMs();
      },
      toJSON() {
        return { timeOrigin: this.timeOrigin };
      },
    };
  }

  // 8. WHATWG URLSearchParams & URL (shared with node:url so instanceof always matches!)
  if (typeof g.URLSearchParams === "undefined") {
    function decodeQueryComponent(str) {
      const s = String(str).replace(/\+/g, " ");
      try {
        return decodeURIComponent(s);
      } catch (_) {
        return s;
      }
    }
    function encodeQueryComponent(str) {
      return encodeURIComponent(String(str))
        .replace(/!/g, "%21")
        .replace(/'/g, "%27")
        .replace(/\(/g, "%28")
        .replace(/\)/g, "%29")
        .replace(/~/g, "%7E")
        .replace(/%20/g, "+");
    }

    const kParams = Symbol("doro.urlSearchParams.entries");
    const kOnChange = Symbol("doro.urlSearchParams.onChange");

    class URLSearchParams {
      constructor(init) {
        this[kParams] = [];
        this[kOnChange] = null;
        if (init === undefined || init === null) {
          return;
        }
        if (typeof init === "string") {
          this._parseString(init);
        } else if (init instanceof URLSearchParams) {
          const list = init[kParams];
          for (let i = 0; i < list.length; i++) {
            this[kParams].push([list[i][0], list[i][1]]);
          }
        } else if (typeof init[Symbol.iterator] === "function") {
          for (const pair of init) {
            const arr = Array.from(pair);
            if (arr.length !== 2) {
              throw new TypeError("URLSearchParams tuple must contain exactly 2 elements");
            }
            this[kParams].push([String(arr[0]), String(arr[1])]);
          }
        } else if (typeof init === "object") {
          const keys = Object.keys(init);
          for (let i = 0; i < keys.length; i++) {
            this[kParams].push([String(keys[i]), String(init[keys[i]])]);
          }
        } else {
          this._parseString(String(init));
        }
      }
      _parseString(str) {
        this[kParams].length = 0;
        let s = String(str);
        if (s.startsWith("?")) s = s.slice(1);
        if (!s) return;
        const parts = s.split("&");
        for (let i = 0; i < parts.length; i++) {
          const part = parts[i];
          if (part === "") continue;
          const eq = part.indexOf("=");
          if (eq === -1) {
            this[kParams].push([decodeQueryComponent(part), ""]);
          } else {
            this[kParams].push([
              decodeQueryComponent(part.slice(0, eq)),
              decodeQueryComponent(part.slice(eq + 1)),
            ]);
          }
        }
      }
      _notify() {
        if (typeof this[kOnChange] === "function") {
          this[kOnChange]();
        }
      }
      get size() {
        return this[kParams].length;
      }
      append(name, value) {
        this[kParams].push([String(name), String(value)]);
        this._notify();
      }
      delete(name, value) {
        const k = String(name);
        const hasVal = arguments.length >= 2 && value !== undefined;
        const v = hasVal ? String(value) : "";
        const list = this[kParams];
        for (let i = list.length - 1; i >= 0; i--) {
          if (list[i][0] === k && (!hasVal || list[i][1] === v)) {
            list.splice(i, 1);
          }
        }
        this._notify();
      }
      get(name) {
        const k = String(name);
        const list = this[kParams];
        for (let i = 0; i < list.length; i++) {
          if (list[i][0] === k) return list[i][1];
        }
        return null;
      }
      getAll(name) {
        const k = String(name);
        const list = this[kParams];
        const out = [];
        for (let i = 0; i < list.length; i++) {
          if (list[i][0] === k) out.push(list[i][1]);
        }
        return out;
      }
      has(name, value) {
        const k = String(name);
        const hasVal = arguments.length >= 2 && value !== undefined;
        const v = hasVal ? String(value) : "";
        const list = this[kParams];
        for (let i = 0; i < list.length; i++) {
          if (list[i][0] === k && (!hasVal || list[i][1] === v)) return true;
        }
        return false;
      }
      set(name, value) {
        const k = String(name);
        const v = String(value);
        const list = this[kParams];
        let found = false;
        for (let i = 0; i < list.length; i++) {
          if (list[i][0] === k) {
            if (!found) {
              list[i][1] = v;
              found = true;
            } else {
              list.splice(i, 1);
              i--;
            }
          }
        }
        if (!found) list.push([k, v]);
        this._notify();
      }
      sort() {
        this[kParams].sort(function (a, b) {
          return a[0] < b[0] ? -1 : (a[0] > b[0] ? 1 : 0);
        });
        this._notify();
      }
      forEach(callback, thisArg) {
        const list = this[kParams].slice();
        for (let i = 0; i < list.length; i++) {
          callback.call(thisArg, list[i][1], list[i][0], this);
        }
      }
      *entries() {
        for (let i = 0; i < this[kParams].length; i++) {
          yield [this[kParams][i][0], this[kParams][i][1]];
        }
      }
      *keys() {
        for (let i = 0; i < this[kParams].length; i++) {
          yield this[kParams][i][0];
        }
      }
      *values() {
        for (let i = 0; i < this[kParams].length; i++) {
          yield this[kParams][i][1];
        }
      }
      [Symbol.iterator]() {
        return this.entries();
      }
      toString() {
        const list = this[kParams];
        const parts = new Array(list.length);
        for (let i = 0; i < list.length; i++) {
          parts[i] = encodeQueryComponent(list[i][0]) + "=" + encodeQueryComponent(list[i][1]);
        }
        return parts.join("&");
      }
    }
    URLSearchParams._kOnChange = kOnChange;
    g.URLSearchParams = URLSearchParams;
  }

  if (typeof g.URL === "undefined") {
    const SPECIAL_PORTS = {
      http: "80",
      https: "443",
      ws: "80",
      wss: "443",
      ftp: "21",
      file: "",
    };

    function isSpecialScheme(scheme) {
      return Object.prototype.hasOwnProperty.call(SPECIAL_PORTS, scheme);
    }

    function invalidURLError(input) {
      const err = new TypeError("Invalid URL: " + String(input));
      err.code = "ERR_INVALID_URL";
      err.input = String(input);
      return err;
    }

    function normalizePathSegments(rawPath, isFile) {
      if (!rawPath || rawPath === "/") return "/";
      const endsWithDot = rawPath.endsWith("/.") || rawPath.endsWith("/..");
      const parts = rawPath.split("/");
      const start = parts[0] === "" ? 1 : 0;
      const out = [];
      for (let i = start; i < parts.length; i++) {
        const seg = parts[i];
        if (seg === ".") {
          continue;
        }
        if (seg === "..") {
          if (out.length > 0) {
            if (isFile && out.length === 1 && /^[a-zA-Z]:$/.test(out[0])) {
              continue;
            }
            out.pop();
          }
          continue;
        }
        out.push(seg);
      }
      if (endsWithDot && (out.length === 0 || out[out.length - 1] !== "")) {
        out.push("");
      }
      return "/" + out.join("/");
    }

    function isValidIPv6(addr) {
      if (!addr) return false;
      const doubleParts = addr.split("::");
      if (doubleParts.length > 2) return false;
      const left = doubleParts[0] === "" ? [] : doubleParts[0].split(":");
      const right = doubleParts.length === 2 ? (doubleParts[1] === "" ? [] : doubleParts[1].split(":")) : [];
      let totalGroups = 0;
      const checkGroup = function (g, allowIPv4) {
        if (allowIPv4 && g.includes(".")) {
          const octets = g.split(".");
          if (octets.length !== 4) return -1;
          for (let k = 0; k < 4; k++) {
            if (!/^(?:0|[1-9]\d{0,2})$/.test(octets[k])) return -1;
            const n = Number(octets[k]);
            if (n < 0 || n > 255) return -1;
          }
          return 2;
        }
        if (!/^[0-9a-fA-F]{1,4}$/.test(g)) return -1;
        return 1;
      };
      for (let i = 0; i < left.length; i++) {
        const isLast = doubleParts.length === 1 && i === left.length - 1;
        const c = checkGroup(left[i], isLast);
        if (c < 0) return false;
        totalGroups += c;
      }
      for (let i = 0; i < right.length; i++) {
        const isLast = i === right.length - 1;
        const c = checkGroup(right[i], isLast);
        if (c < 0) return false;
        totalGroups += c;
      }
      if (doubleParts.length === 1) return totalGroups === 8;
      return totalGroups < 8;
    }

    function encodeQueryPart(str, special) {
      let out = "";
      for (let i = 0; i < str.length; i++) {
        const ch = str[i];
        const cp = str.codePointAt(i);
        if (cp > 0xffff) i++;
        if (cp < 0x20 || cp > 0x7e || ch === " " || ch === "\"" || ch === "#" || ch === "<" || ch === ">" || (special && ch === "'")) {
          out += encodeURIComponent(String.fromCodePoint(cp));
        } else {
          out += String.fromCodePoint(cp);
        }
      }
      return out;
    }

    function encodePathPart(pathStr) {
      // Percent-encode characters disallowed in WHATWG path while preserving existing %XX.
      let out = "";
      for (let i = 0; i < pathStr.length; i++) {
        const ch = pathStr[i];
        const cp = pathStr.codePointAt(i);
        if (cp > 0xffff) i++;
        if (ch === "%" && i + 2 < pathStr.length && /^[0-9a-fA-F]{2}$/.test(pathStr.slice(i + 1, i + 3))) {
          out += ch;
          continue;
        }
        if (cp <= 0x20 || cp >= 0x7f || ch === "#" || ch === "?" || ch === "\"" || ch === "<" || ch === ">" || cp === 0x60 || ch === "{" || ch === "}") {
          out += encodeURIComponent(String.fromCodePoint(cp));
        } else {
          out += String.fromCodePoint(cp);
        }
      }
      return out;
    }

    function parseAuthority(authority, scheme) {
      let username = "";
      let password = "";
      let hostPort = authority;
      const atIdx = authority.lastIndexOf("@");
      if (atIdx !== -1) {
        const userinfo = authority.slice(0, atIdx);
        hostPort = authority.slice(atIdx + 1);
        const colonIdx = userinfo.indexOf(":");
        if (colonIdx === -1) {
          username = userinfo;
        } else {
          username = userinfo.slice(0, colonIdx);
          password = userinfo.slice(colonIdx + 1);
        }
      }
      let hostname = "";
      let port = "";
      if (hostPort.startsWith("[")) {
        const closeIdx = hostPort.indexOf("]");
        if (closeIdx === -1) {
          throw invalidURLError(authority);
        }
        const ipv6Inner = hostPort.slice(1, closeIdx);
        if (!isValidIPv6(ipv6Inner)) {
          throw invalidURLError(authority);
        }
        hostname = hostPort.slice(0, closeIdx + 1).toLowerCase();
        const rest = hostPort.slice(closeIdx + 1);
        if (rest) {
          if (!rest.startsWith(":")) throw invalidURLError(authority);
          port = rest.slice(1);
        }
      } else {
        const colonIdx = hostPort.lastIndexOf(":");
        if (colonIdx !== -1) {
          hostname = hostPort.slice(0, colonIdx).toLowerCase();
          port = hostPort.slice(colonIdx + 1);
        } else {
          hostname = hostPort.toLowerCase();
        }
        if (isSpecialScheme(scheme)) {
          if (hostname === "" && scheme !== "file") {
            throw invalidURLError(authority);
          }
          if (/[\x00-\x20#/:<>?@[\\\]^|\x7f]/.test(hostname)) {
            throw invalidURLError(authority);
          }
        }
      }
      if (port !== "") {
        if (!/^\d+$/.test(port)) throw invalidURLError(authority);
        const portNum = Number(port);
        if (portNum > 65535) throw invalidURLError(authority);
        port = String(portNum);
        if (SPECIAL_PORTS[scheme] === port) {
          port = "";
        }
      }
      if (scheme === "file" && hostname === "localhost") {
        hostname = "";
      }
      return { username, password, hostname, port };
    }

    function parseURLInternal(inputStr, baseObj) {
      const raw = String(inputStr).trim();
      const schemeMatch = /^([a-zA-Z][a-zA-Z0-9+.-]*):(.*)$/s.exec(raw);
      let scheme = "";
      let rest = "";
      if (schemeMatch) {
        scheme = schemeMatch[1].toLowerCase();
        rest = schemeMatch[2];
      } else if (baseObj) {
        scheme = baseObj._scheme;
        rest = raw;
      } else {
        throw invalidURLError(inputStr);
      }

      // Extract hash
      let hash = "";
      const hashIdx = rest.indexOf("#");
      if (hashIdx !== -1) {
        hash = rest.slice(hashIdx);
        rest = rest.slice(0, hashIdx);
      }

      // Extract query
      let search = "";
      const queryIdx = rest.indexOf("?");
      if (queryIdx !== -1) {
        search = rest.slice(queryIdx);
        rest = rest.slice(0, queryIdx);
      }

      const special = isSpecialScheme(scheme);
      let hasAuthority = false;
      let username = "";
      let password = "";
      let hostname = "";
      let port = "";
      let pathname = "";

      if (schemeMatch) {
        if (special) {
          rest = rest.replace(/\\/g, "/");
        }
        if (rest.startsWith("//")) {
          hasAuthority = true;
          const afterSlashes = rest.slice(2);
          const slashIdx = afterSlashes.indexOf("/");
          const authStr = slashIdx === -1 ? afterSlashes : afterSlashes.slice(0, slashIdx);
          const pathStr = slashIdx === -1 ? "" : afterSlashes.slice(slashIdx);
          const parsedAuth = parseAuthority(authStr, scheme);
          username = parsedAuth.username;
          password = parsedAuth.password;
          hostname = parsedAuth.hostname;
          port = parsedAuth.port;
          if (special && scheme !== "file" && hostname === "") {
            throw invalidURLError(inputStr);
          }
          pathname = encodePathPart(normalizePathSegments(pathStr || "/", scheme === "file"));
        } else if (scheme === "file") {
          hasAuthority = true;
          pathname = encodePathPart(normalizePathSegments(rest || "/", true));
        } else if (special) {
          throw invalidURLError(inputStr);
        } else {
          pathname = rest;
        }
      } else {
        // Relative URL resolved against baseObj
        hasAuthority = baseObj._hasAuthority;
        if (special) {
          rest = rest.replace(/\\/g, "/");
        }
        if (rest.startsWith("//")) {
          hasAuthority = true;
          const afterSlashes = rest.slice(2);
          const slashIdx = afterSlashes.indexOf("/");
          const authStr = slashIdx === -1 ? afterSlashes : afterSlashes.slice(0, slashIdx);
          const pathStr = slashIdx === -1 ? "" : afterSlashes.slice(slashIdx);
          const parsedAuth = parseAuthority(authStr, scheme);
          username = parsedAuth.username;
          password = parsedAuth.password;
          hostname = parsedAuth.hostname;
          port = parsedAuth.port;
          pathname = encodePathPart(normalizePathSegments(pathStr || "/", scheme === "file"));
        } else {
          username = baseObj._username;
          password = baseObj._password;
          hostname = baseObj._hostname;
          port = baseObj._port;
          if (rest === "") {
            pathname = baseObj._pathname;
            if (!search) {
              search = baseObj._search;
            }
          } else if (rest.startsWith("/")) {
            pathname = encodePathPart(normalizePathSegments(rest, scheme === "file"));
          } else {
            const basePath = baseObj._pathname || "/";
            const lastSlash = basePath.lastIndexOf("/");
            const dir = lastSlash === -1 ? "/" : basePath.slice(0, lastSlash + 1);
            pathname = encodePathPart(normalizePathSegments(dir + rest, scheme === "file"));
          }
        }
      }

      if (search === "?") search = "";
      if (hash === "#") hash = "";

      return {
        _scheme: scheme,
        _hasAuthority: hasAuthority,
        _username: username,
        _password: password,
        _hostname: hostname,
        _port: port,
        _pathname: pathname,
        _search: search,
        _hash: hash,
      };
    }

    class URL {
      constructor(input, base) {
        if (arguments.length < 1) {
          throw new TypeError("Failed to construct 'URL': 1 argument required");
        }
        let baseObj = null;
        if (base !== undefined) {
          baseObj = base instanceof URL ? base : new URL(String(base));
        }
        const parsed = parseURLInternal(String(input), baseObj);
        this._scheme = parsed._scheme;
        this._hasAuthority = parsed._hasAuthority;
        this._username = parsed._username;
        this._password = parsed._password;
        this._hostname = parsed._hostname;
        this._port = parsed._port;
        this._pathname = parsed._pathname;
        this._search = parsed._search;
        this._hash = parsed._hash;
        this._searchParams = new g.URLSearchParams(this._search);
        const self = this;
        this._searchParams[g.URLSearchParams._kOnChange] = function () {
          const s = self._searchParams.toString();
          self._search = s ? "?" + s : "";
        };
      }
      get protocol() {
        return this._scheme + ":";
      }
      set protocol(v) {
        const s = String(v).replace(/:$/, "").toLowerCase();
        if (/^[a-z][a-z0-9+.-]*$/.test(s)) {
          this._scheme = s;
        }
      }
      get username() {
        return this._username;
      }
      set username(v) {
        this._username = encodeURIComponent(String(v));
      }
      get password() {
        return this._password;
      }
      set password(v) {
        this._password = encodeURIComponent(String(v));
      }
      get hostname() {
        return this._hostname;
      }
      set hostname(v) {
        this._hostname = String(v).toLowerCase();
      }
      get port() {
        return this._port;
      }
      set port(v) {
        const s = String(v);
        if (s === "") {
          this._port = "";
          return;
        }
        if (/^\d+$/.test(s) && Number(s) <= 65535) {
          const norm = String(Number(s));
          this._port = SPECIAL_PORTS[this._scheme] === norm ? "" : norm;
        }
      }
      get host() {
        return this._port ? this._hostname + ":" + this._port : this._hostname;
      }
      set host(v) {
        const parsed = parseAuthority(String(v), this._scheme);
        this._hostname = parsed.hostname;
        this._port = parsed.port;
      }
      get origin() {
        if (this._scheme === "http" || this._scheme === "https" || this._scheme === "ws" || this._scheme === "wss" || this._scheme === "ftp") {
          return this._scheme + "://" + this.host;
        }
        return "null";
      }
      get pathname() {
        return this._pathname;
      }
      set pathname(v) {
        const s = String(v);
        if (this._hasAuthority) {
          this._pathname = encodePathPart(normalizePathSegments(s.startsWith("/") ? s : "/" + s, this._scheme === "file"));
        } else {
          this._pathname = s;
        }
      }
      get search() {
        return this._search;
      }
      set search(v) {
        const s = String(v);
        if (!s || s === "?") {
          this._search = "";
        } else {
          const rawQuery = s.startsWith("?") ? s.slice(1) : s;
          this._search = "?" + encodeQueryPart(rawQuery, isSpecialScheme(this._scheme));
        }
        this._searchParams._parseString(this._search);
      }
      get searchParams() {
        return this._searchParams;
      }
      get hash() {
        return this._hash;
      }
      set hash(v) {
        const s = String(v);
        if (!s || s === "#") {
          this._hash = "";
        } else {
          this._hash = s.startsWith("#") ? s : "#" + s;
        }
      }
      get href() {
        let out = this._scheme + ":";
        if (this._hasAuthority) {
          out += "//";
          if (this._username || this._password) {
            out += this._username;
            if (this._password) out += ":" + this._password;
            out += "@";
          }
          out += this.host;
        }
        out += this._pathname + this._search + this._hash;
        return out;
      }
      set href(v) {
        const parsed = parseURLInternal(String(v), null);
        this._scheme = parsed._scheme;
        this._hasAuthority = parsed._hasAuthority;
        this._username = parsed._username;
        this._password = parsed._password;
        this._hostname = parsed._hostname;
        this._port = parsed._port;
        this._pathname = parsed._pathname;
        this._search = parsed._search;
        this._hash = parsed._hash;
        this._searchParams._parseString(this._search);
      }
      toString() {
        return this.href;
      }
      toJSON() {
        return this.href;
      }
      static canParse(input, base) {
        try {
          new URL(input, base);
          return true;
        } catch (_) {
          return false;
        }
      }
      static parse(input, base) {
        try {
          return new URL(input, base);
        } catch (_) {
          return null;
        }
      }
    }
    g.URL = URL;
  }

  // 9. Global process (always present; enriches existing hostcap process if preserved)
  const proc = require("process");
  if (_preserveProcess && proc && typeof proc === "object") {
    const _procHost = require("doro/internal/nodestdlib/process");
    if (!proc.versions) {
      proc.versions = { node: _nodeVersion, v8: "0.0.0", modules: "127", doro: "0.1" };
    }
    if (!proc.version) {
      proc.version = "v" + _nodeVersion;
    }
    if (!proc.arch) {
      proc.arch = _nodeArch;
    }
    if (proc.platform === "windows") {
      try { proc.platform = _nodePlatform; } catch (_) {}
    }
    if (typeof proc.chdir !== "function") {
      proc.chdir = function chdir(directory) {
        if (!_procHost.allowChdir || typeof _procHost.chdir !== "function") {
          const err = new Error("process.chdir requires workspace/fs capability");
          err.code = "ERR_DORO_CAPABILITY_DENIED";
          throw err;
        }
        _procHost.chdir(directory);
      };
    }
    if (typeof proc.nextTick !== "function") {
      proc.nextTick = function nextTick(fn) {
        if (typeof fn !== "function") {
          throw new TypeError("Callback must be a function");
        }
        const args = Array.prototype.slice.call(arguments, 1);
        queueMicrotask(function () { fn.apply(undefined, args); });
      };
    }
    if (typeof proc.hrtime !== "function") {
      const hrtime = function hrtime(prev) {
        const ns = BigInt(_clock.hrtimeNs());
        let sec = Number(ns / 1000000000n);
        let rem = Number(ns % 1000000000n);
        if (Array.isArray(prev) && prev.length >= 2) {
          sec -= prev[0];
          rem -= prev[1];
          if (rem < 0) {
            sec -= 1;
            rem += 1e9;
          }
        }
        return [sec, rem];
      };
      hrtime.bigint = function bigint() {
        return BigInt(_clock.hrtimeNs());
      };
      proc.hrtime = hrtime;
    }
    if (typeof proc.emitWarning !== "function") {
      proc.emitWarning = function emitWarning(warning) {
        if (typeof proc.emit === "function" && typeof proc.listenerCount === "function" && proc.listenerCount("warning") > 0) {
          proc.emit("warning", warning instanceof Error ? warning : new Error(String(warning)));
        }
      };
    }
    if (proc.env === undefined) {
      proc.env = {};
    }
    function _makePreservedStdStream(fd, streamName) {
      const { EventEmitter } = require("events");
      const s = new EventEmitter();
      s.fd = fd;
      s.isTTY = false;
      s.columns = undefined;
      s.rows = undefined;
      s.write = function write(chunk, enc, cb) {
        let fn = cb;
        if (typeof enc === "function") {
          fn = enc;
          enc = undefined;
        }
        let text;
        if (typeof chunk === "string") text = chunk;
        else if (chunk instanceof Uint8Array) text = new TextDecoder("utf-8").decode(chunk);
        else if (ArrayBuffer.isView(chunk)) text = new TextDecoder("utf-8").decode(new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength));
        else text = String(chunk);
        const res = typeof _procHost.writeStd === "function"
          ? _procHost.writeStd(streamName, text)
          : { text: text, handled: false, truncated: false };
        if (!res.handled && res.text) {
          const out = res.text.endsWith("\r\n")
            ? res.text.slice(0, -2)
            : (res.text.endsWith("\n") ? res.text.slice(0, -1) : res.text);
          if (streamName === "stderr") {
            if (typeof console !== "undefined" && typeof console.error === "function") console.error(out);
          } else {
            if (typeof console !== "undefined" && typeof console.log === "function") console.log(out);
          }
        }
        if (typeof fn === "function") queueMicrotask(fn);
        return !res.truncated;
      };
      s.end = function end(chunk, enc, cb) {
        let fn = cb;
        let data = chunk;
        if (typeof chunk === "function") {
          fn = chunk;
          data = undefined;
          enc = undefined;
        } else if (typeof enc === "function") {
          fn = enc;
          enc = undefined;
        }
        if (data !== undefined && data !== null) {
          s.write(data, enc);
        }
        if (typeof fn === "function") queueMicrotask(fn);
        return this;
      };
      return s;
    }
    if (!proc.stdout) {
      proc.stdout = _makePreservedStdStream(1, "stdout");
    }
    if (!proc.stderr) {
      proc.stderr = _makePreservedStdStream(2, "stderr");
    }
    if (!proc.stdin) {
      proc.stdin = { isTTY: false, fd: 0, on() { return this; }, once() { return this; }, off() { return this; }, removeListener() { return this; }, resume() { return this; }, pause() { return this; } };
    }
    if (typeof proc.on !== "function") {
      const { EventEmitter } = require("events");
      const em = new EventEmitter();
      ["on", "addListener", "once", "off", "removeListener", "removeAllListeners", "emit", "listeners", "listenerCount", "eventNames"].forEach(function (m) {
        proc[m] = em[m].bind(em);
      });
    }
  }
  if (typeof g.process === "undefined") {
    Object.defineProperty(g, "process", {
      value: proc,
      writable: true,
      enumerable: true,
      configurable: true,
    });
  }
})();
`
