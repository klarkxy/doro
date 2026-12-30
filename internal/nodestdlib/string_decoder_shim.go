package nodestdlib

const stringDecoderJS = `"use strict";

function normalizeEncoding(enc) {
  if (enc === undefined || enc === null || enc === "") return "utf8";
  const lower = String(enc).toLowerCase();
  switch (lower) {
    case "utf8":
    case "utf-8":
      return "utf8";
    case "utf16le":
    case "utf-16le":
    case "ucs2":
    case "ucs-2":
      return "utf16le";
    case "latin1":
    case "binary":
      return "latin1";
    case "ascii":
      return "ascii";
    case "base64":
      return "base64";
    case "base64url":
      return "base64url";
    case "hex":
      return "hex";
    default:
      throw new TypeError("Unknown encoding: " + String(enc));
  }
}

function toBytes(input) {
  if (input instanceof Uint8Array) return input;
  if (ArrayBuffer.isView(input)) {
    return new Uint8Array(input.buffer, input.byteOffset, input.byteLength);
  }
  if (input instanceof ArrayBuffer) {
    return new Uint8Array(input);
  }
  if (typeof input === "string") {
    return new TextEncoder().encode(input);
  }
  throw new TypeError("The \"buf\" argument must be an instance of Uint8Array or ArrayBufferView");
}

function concatBytes(a, b) {
  if (!a || a.length === 0) return b;
  if (!b || b.length === 0) return a;
  const out = new Uint8Array(a.length + b.length);
  out.set(a, 0);
  out.set(b, a.length);
  return out;
}

function copyPendingBytes(bytes, start) {
  const len = bytes.length - start;
  if (len <= 0) return new Uint8Array(0);
  const copy = new Uint8Array(len);
  copy.set(bytes.subarray(start), 0);
  return copy;
}

const B64_CHARS = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
function encodeBase64(bytes, urlSafe) {
  let out = "";
  let i = 0;
  for (; i + 2 < bytes.length; i += 3) {
    const n = (bytes[i] << 16) | (bytes[i + 1] << 8) | bytes[i + 2];
    out += B64_CHARS[(n >>> 18) & 63] + B64_CHARS[(n >>> 12) & 63] + B64_CHARS[(n >>> 6) & 63] + B64_CHARS[n & 63];
  }
  const rem = bytes.length - i;
  if (rem === 1) {
    const n = bytes[i] << 16;
    out += B64_CHARS[(n >>> 18) & 63] + B64_CHARS[(n >>> 12) & 63] + (urlSafe ? "" : "==");
  } else if (rem === 2) {
    const n = (bytes[i] << 16) | (bytes[i + 1] << 8);
    out += B64_CHARS[(n >>> 18) & 63] + B64_CHARS[(n >>> 12) & 63] + B64_CHARS[(n >>> 6) & 63] + (urlSafe ? "" : "=");
  }
  if (urlSafe) {
    out = out.replace(/\+/g, "-").replace(/\//g, "_");
  }
  return out;
}

function StringDecoder(encoding) {
  if (!(this instanceof StringDecoder)) {
    return new StringDecoder(encoding);
  }
  this.encoding = normalizeEncoding(encoding);
  this._pending = new Uint8Array(0);
  this._utf8Decoder = this.encoding === "utf8" ? new TextDecoder("utf-8", { fatal: false, ignoreBOM: true }) : null;
}

function utf8TrailingIncomplete(bytes) {
  const len = bytes.length;
  if (len === 0) return 0;
  // Walk back up to 3 bytes looking for a UTF-8 lead byte.
  for (let back = 1; back <= 3 && back <= len; back++) {
    const b = bytes[len - back];
    if ((b & 0xc0) === 0x80) {
      // Continuation byte; keep scanning back.
      continue;
    }
    let expected = 1;
    if ((b & 0xe0) === 0xc0) expected = 2;
    else if ((b & 0xf0) === 0xe0) expected = 3;
    else if ((b & 0xf8) === 0xf0) expected = 4;
    else return 0; // ASCII or invalid lead byte
    return back < expected ? back : 0;
  }
  return 0;
}

StringDecoder.prototype.write = function write(buf) {
  if (typeof buf === "string") return buf;
  const bytes = concatBytes(this._pending, toBytes(buf));
  this._pending = new Uint8Array(0);
  if (bytes.length === 0) return "";

  switch (this.encoding) {
    case "utf8": {
      const rem = utf8TrailingIncomplete(bytes);
      if (rem > 0) {
        this._pending = copyPendingBytes(bytes, bytes.length - rem);
        const ready = bytes.subarray(0, bytes.length - rem);
        return ready.length > 0 ? this._utf8Decoder.decode(ready) : "";
      }
      return this._utf8Decoder.decode(bytes);
    }
    case "utf16le": {
      let usable = bytes.length - (bytes.length % 2);
      if (usable >= 2) {
        const lastUnit = bytes[usable - 2] | (bytes[usable - 1] << 8);
        if (lastUnit >= 0xd800 && lastUnit <= 0xdbff) {
          usable -= 2;
        }
      }
      if (usable < bytes.length) {
        this._pending = copyPendingBytes(bytes, usable);
      }
      let out = "";
      for (let i = 0; i < usable; i += 2) {
        out += String.fromCharCode(bytes[i] | (bytes[i + 1] << 8));
      }
      return out;
    }
    case "base64":
    case "base64url": {
      const usable = bytes.length - (bytes.length % 3);
      if (usable < bytes.length) {
        this._pending = copyPendingBytes(bytes, usable);
      }
      return usable > 0 ? encodeBase64(bytes.subarray(0, usable), this.encoding === "base64url") : "";
    }
    case "latin1": {
      let out = "";
      for (let i = 0; i < bytes.length; i++) out += String.fromCharCode(bytes[i]);
      return out;
    }
    case "ascii": {
      let out = "";
      for (let i = 0; i < bytes.length; i++) out += String.fromCharCode(bytes[i] & 0x7f);
      return out;
    }
    case "hex": {
      let out = "";
      for (let i = 0; i < bytes.length; i++) {
        out += bytes[i].toString(16).padStart(2, "0");
      }
      return out;
    }
    default:
      return "";
  }
};

StringDecoder.prototype.end = function end(buf) {
  let out = "";
  if (buf !== undefined) {
    out += this.write(buf);
  }
  const rem = this._pending;
  this._pending = new Uint8Array(0);
  if (rem.length === 0) return out;
  switch (this.encoding) {
    case "utf8":
      return out + this._utf8Decoder.decode(rem);
    case "utf16le": {
      let s = "";
      for (let i = 0; i + 1 < rem.length; i += 2) {
        s += String.fromCharCode(rem[i] | (rem[i + 1] << 8));
      }
      return out + s;
    }
    case "base64":
    case "base64url":
      return out + encodeBase64(rem, this.encoding === "base64url");
    default:
      return out;
  }
};

module.exports = { StringDecoder };
`
