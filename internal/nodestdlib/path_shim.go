package nodestdlib

const pathIndexJS = `"use strict";
const posix = require("path/posix");
const win32 = require("path/win32");

posix.posix = posix;
posix.win32 = win32;
win32.posix = posix;
win32.win32 = win32;

const isWin = typeof globalThis.process === "object" && globalThis.process !== null && globalThis.process.platform === "win32";
module.exports = isWin ? win32 : posix;
`

const pathPosixJS = `"use strict";

function assertString(val, name) {
  if (typeof val !== "string") {
    const err = new TypeError('The "' + name + '" argument must be of type string. Received ' + (val === null ? "null" : typeof val));
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
}

function getCwd() {
  if (typeof globalThis.process === "object" && globalThis.process !== null && typeof globalThis.process.cwd === "function") {
    const raw = String(globalThis.process.cwd());
    if (globalThis.process.platform === "win32") {
      const slashed = raw.replace(/\\/g, "/");
      const idx = slashed.indexOf("/");
      return idx >= 0 ? slashed.slice(idx) : "/" + slashed;
    }
    return raw;
  }
  return "/";
}

function normalizeStringPosix(p, allowAboveRoot) {
  let res = "";
  let lastSegmentLength = 0;
  let lastSlash = -1;
  let dots = 0;
  let code = 0;
  for (let i = 0; i <= p.length; ++i) {
    if (i < p.length) {
      code = p.charCodeAt(i);
    } else if (code === 47) {
      break;
    } else {
      code = 47;
    }

    if (code === 47) {
      if (lastSlash === i - 1 || dots === 1) {
        // NOOP
      } else if (dots === 2) {
        if (res.length < 2 || lastSegmentLength !== 2 ||
            res.charCodeAt(res.length - 1) !== 46 ||
            res.charCodeAt(res.length - 2) !== 46) {
          if (res.length > 2) {
            const lastSlashIndex = res.lastIndexOf("/");
            if (lastSlashIndex === -1) {
              res = "";
              lastSegmentLength = 0;
            } else {
              res = res.slice(0, lastSlashIndex);
              lastSegmentLength = res.length - 1 - res.lastIndexOf("/");
            }
            lastSlash = i;
            dots = 0;
            continue;
          } else if (res.length !== 0) {
            res = "";
            lastSegmentLength = 0;
            lastSlash = i;
            dots = 0;
            continue;
          }
        }
        if (allowAboveRoot) {
          res += res.length > 0 ? "/.." : "..";
          lastSegmentLength = 2;
        }
      } else {
        if (res.length > 0) {
          res += "/" + p.slice(lastSlash + 1, i);
        } else {
          res = p.slice(lastSlash + 1, i);
        }
        lastSegmentLength = i - lastSlash - 1;
      }
      lastSlash = i;
      dots = 0;
    } else if (code === 46 && dots !== -1) {
      ++dots;
    } else {
      dots = -1;
    }
  }
  return res;
}

const posix = {
  resolve() {
    let resolvedPath = "";
    let resolvedAbsolute = false;
    for (let i = arguments.length - 1; i >= -1 && !resolvedAbsolute; i--) {
      const p = i >= 0 ? arguments[i] : getCwd();
      assertString(p, "path");
      if (p.length === 0) continue;
      resolvedPath = p + "/" + resolvedPath;
      resolvedAbsolute = p.charCodeAt(0) === 47;
    }
    resolvedPath = normalizeStringPosix(resolvedPath, !resolvedAbsolute);
    if (resolvedAbsolute) {
      return "/" + resolvedPath;
    }
    return resolvedPath.length > 0 ? resolvedPath : ".";
  },

  normalize(p) {
    assertString(p, "path");
    if (p.length === 0) return ".";
    const isAbsolute = p.charCodeAt(0) === 47;
    const trailingSeparator = p.charCodeAt(p.length - 1) === 47;
    p = normalizeStringPosix(p, !isAbsolute);
    if (p.length === 0) {
      if (isAbsolute) return "/";
      return trailingSeparator ? "./" : ".";
    }
    if (trailingSeparator) p += "/";
    return isAbsolute ? "/" + p : p;
  },

  isAbsolute(p) {
    assertString(p, "path");
    return p.length > 0 && p.charCodeAt(0) === 47;
  },

  join() {
    if (arguments.length === 0) return ".";
    let joined;
    for (let i = 0; i < arguments.length; ++i) {
      const arg = arguments[i];
      assertString(arg, "path");
      if (arg.length > 0) {
        if (joined === undefined) joined = arg;
        else joined += "/" + arg;
      }
    }
    if (joined === undefined) return ".";
    return posix.normalize(joined);
  },

  relative(from, to) {
    assertString(from, "from");
    assertString(to, "to");
    if (from === to) return "";
    from = posix.resolve(from);
    to = posix.resolve(to);
    if (from === to) return "";

    const fromStart = 1;
    const fromEnd = from.length;
    const fromLen = fromEnd - fromStart;
    const toStart = 1;
    const toLen = to.length - toStart;
    const length = fromLen < toLen ? fromLen : toLen;
    let lastCommonSep = -1;
    let i = 0;
    for (; i < length; i++) {
      const fromCode = from.charCodeAt(fromStart + i);
      if (fromCode !== to.charCodeAt(toStart + i)) break;
      else if (fromCode === 47) lastCommonSep = i;
    }
    if (i === length) {
      if (toLen > length) {
        if (to.charCodeAt(toStart + i) === 47) {
          return to.slice(toStart + i + 1);
        }
        if (i === 0) return to.slice(toStart + i);
      } else if (fromLen > length) {
        if (from.charCodeAt(fromStart + i) === 47) {
          lastCommonSep = i;
        } else if (i === 0) {
          lastCommonSep = 0;
        }
      }
    }

    let out = "";
    for (i = fromStart + lastCommonSep + 1; i <= fromEnd; ++i) {
      if (i === fromEnd || from.charCodeAt(i) === 47) {
        out += out.length === 0 ? ".." : "/..";
      }
    }
    return out + to.slice(toStart + lastCommonSep);
  },

  toNamespacedPath(p) {
    return p;
  },

  dirname(p) {
    assertString(p, "path");
    if (p.length === 0) return ".";
    const hasRoot = p.charCodeAt(0) === 47;
    let end = -1;
    let matchedSlash = true;
    for (let i = p.length - 1; i >= 1; --i) {
      if (p.charCodeAt(i) === 47) {
        if (!matchedSlash) {
          end = i;
          break;
        }
      } else {
        matchedSlash = false;
      }
    }
    if (end === -1) return hasRoot ? "/" : ".";
    if (hasRoot && end === 1) return "//";
    return p.slice(0, end);
  },

  basename(p, suffix) {
    if (suffix !== undefined) assertString(suffix, "suffix");
    assertString(p, "path");
    let start = 0;
    let end = -1;
    let matchedSlash = true;
    if (suffix !== undefined && suffix.length > 0 && suffix.length <= p.length) {
      if (suffix === p) return "";
      let extIdx = suffix.length - 1;
      let firstNonSlashEnd = -1;
      for (let i = p.length - 1; i >= 0; --i) {
        const code = p.charCodeAt(i);
        if (code === 47) {
          if (!matchedSlash) {
            start = i + 1;
            break;
          }
        } else {
          if (firstNonSlashEnd === -1) {
            matchedSlash = false;
            firstNonSlashEnd = i + 1;
          }
          if (extIdx >= 0) {
            if (code === suffix.charCodeAt(extIdx)) {
              if (--extIdx === -1) {
                end = i;
              }
            } else {
              extIdx = -1;
              end = firstNonSlashEnd;
            }
          }
        }
      }
      if (start === end) end = firstNonSlashEnd;
      else if (end === -1) end = p.length;
      return p.slice(start, end);
    }
    for (let i = p.length - 1; i >= 0; --i) {
      if (p.charCodeAt(i) === 47) {
        if (!matchedSlash) {
          start = i + 1;
          break;
        }
      } else if (end === -1) {
        matchedSlash = false;
        end = i + 1;
      }
    }
    if (end === -1) return "";
    return p.slice(start, end);
  },

  extname(p) {
    assertString(p, "path");
    let startDot = -1;
    let startPart = 0;
    let end = -1;
    let matchedSlash = true;
    let preDotState = 0;
    for (let i = p.length - 1; i >= 0; --i) {
      const code = p.charCodeAt(i);
      if (code === 47) {
        if (!matchedSlash) {
          startPart = i + 1;
          break;
        }
        continue;
      }
      if (end === -1) {
        matchedSlash = false;
        end = i + 1;
      }
      if (code === 46) {
        if (startDot === -1) startDot = i;
        else if (preDotState !== 1) preDotState = 1;
      } else if (startDot !== -1) {
        preDotState = -1;
      }
    }
    if (startDot === -1 || end === -1 || preDotState === 0 ||
        (preDotState === 1 && startDot === end - 1 && startDot === startPart + 1)) {
      return "";
    }
    return p.slice(startDot, end);
  },

  format(pathObject) {
    if (pathObject === null || typeof pathObject !== "object") {
      const err = new TypeError('The "pathObject" argument must be of type Object.');
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    const dir = pathObject.dir || pathObject.root;
    const base = pathObject.base || ((pathObject.name || "") + (pathObject.ext ? (pathObject.ext.startsWith(".") ? pathObject.ext : "." + pathObject.ext) : ""));
    if (!dir) return base;
    return dir === pathObject.root ? dir + base : dir + "/" + base;
  },

  parse(p) {
    assertString(p, "path");
    const ret = { root: "", dir: "", base: "", ext: "", name: "" };
    if (p.length === 0) return ret;
    const isAbsolute = p.charCodeAt(0) === 47;
    let start;
    if (isAbsolute) {
      ret.root = "/";
      start = 1;
    } else {
      start = 0;
    }
    let startDot = -1;
    let startPart = 0;
    let end = -1;
    let matchedSlash = true;
    let i = p.length - 1;
    let preDotState = 0;
    for (; i >= start; --i) {
      const code = p.charCodeAt(i);
      if (code === 47) {
        if (!matchedSlash) {
          startPart = i + 1;
          break;
        }
        continue;
      }
      if (end === -1) {
        matchedSlash = false;
        end = i + 1;
      }
      if (code === 46) {
        if (startDot === -1) startDot = i;
        else if (preDotState !== 1) preDotState = 1;
      } else if (startDot !== -1) {
        preDotState = -1;
      }
    }
    if (end !== -1) {
      const partStart = startPart === 0 && isAbsolute ? 1 : startPart;
      if (startDot === -1 || preDotState === 0 ||
          (preDotState === 1 && startDot === end - 1 && startDot === startPart + 1)) {
        ret.base = ret.name = p.slice(partStart, end);
      } else {
        ret.name = p.slice(partStart, startDot);
        ret.base = p.slice(partStart, end);
        ret.ext = p.slice(startDot, end);
      }
    }
    if (startPart > 0) ret.dir = p.slice(0, startPart - 1);
    else if (isAbsolute) ret.dir = "/";
    return ret;
  },

  sep: "/",
  delimiter: ":",
};

posix.posix = posix;
Object.defineProperty(posix, "win32", {
  enumerable: true,
  configurable: true,
  get() { return require("path/win32"); },
  set(v) { Object.defineProperty(posix, "win32", { value: v, writable: true, enumerable: true, configurable: true }); },
});
module.exports = posix;
`

const pathWin32JS = `"use strict";

function assertString(val, name) {
  if (typeof val !== "string") {
    const err = new TypeError('The "' + name + '" argument must be of type string. Received ' + (val === null ? "null" : typeof val));
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
}

function isPathSep(code) {
  return code === 47 || code === 92;
}

function isWindowsDeviceRoot(code) {
  return (code >= 65 && code <= 90) || (code >= 97 && code <= 122);
}

function getWinCwd() {
  if (typeof globalThis.process === "object" && globalThis.process !== null && typeof globalThis.process.cwd === "function") {
    return String(globalThis.process.cwd()).replace(/\//g, "\\");
  }
  return "C:\\";
}

function normalizeStringWin32(p, allowAboveRoot) {
  let res = "";
  let lastSegmentLength = 0;
  let lastSlash = -1;
  let dots = 0;
  let code = 0;
  for (let i = 0; i <= p.length; ++i) {
    if (i < p.length) {
      code = p.charCodeAt(i);
    } else if (isPathSep(code)) {
      break;
    } else {
      code = 47;
    }
    if (isPathSep(code)) {
      if (lastSlash === i - 1 || dots === 1) {
        // NOOP
      } else if (dots === 2) {
        if (res.length < 2 || lastSegmentLength !== 2 ||
            res.charCodeAt(res.length - 1) !== 46 ||
            res.charCodeAt(res.length - 2) !== 46) {
          if (res.length > 2) {
            const lastSlashIndex = res.lastIndexOf("\\");
            if (lastSlashIndex === -1) {
              res = "";
              lastSegmentLength = 0;
            } else {
              res = res.slice(0, lastSlashIndex);
              lastSegmentLength = res.length - 1 - res.lastIndexOf("\\");
            }
            lastSlash = i;
            dots = 0;
            continue;
          } else if (res.length !== 0) {
            res = "";
            lastSegmentLength = 0;
            lastSlash = i;
            dots = 0;
            continue;
          }
        }
        if (allowAboveRoot) {
          res += res.length > 0 ? "\\.." : "..";
          lastSegmentLength = 2;
        }
      } else {
        if (res.length > 0) {
          res += "\\" + p.slice(lastSlash + 1, i);
        } else {
          res = p.slice(lastSlash + 1, i);
        }
        lastSegmentLength = i - lastSlash - 1;
      }
      lastSlash = i;
      dots = 0;
    } else if (code === 46 && dots !== -1) {
      ++dots;
    } else {
      dots = -1;
    }
  }
  return res;
}

const win32 = {
  resolve() {
    let resolvedDevice = "";
    let resolvedTail = "";
    let resolvedAbsolute = false;

    for (let i = arguments.length - 1; i >= -1; i--) {
      let p;
      if (i >= 0) {
        p = arguments[i];
        assertString(p, "path");
        if (p.length === 0) continue;
      } else if (resolvedDevice.length === 0) {
        p = getWinCwd();
      } else {
        p = getWinCwd();
        if (p === undefined || (p.slice(0, 2).toLowerCase() !== resolvedDevice.toLowerCase() && p.charCodeAt(2) === 92)) {
          p = resolvedDevice + "\\";
        }
      }

      const len = p.length;
      let rootEnd = 0;
      let device = "";
      let isAbsolute = false;
      const code = p.charCodeAt(0);

      if (len === 1) {
        if (isPathSep(code)) {
          rootEnd = 1;
          isAbsolute = true;
        }
      } else if (isPathSep(code)) {
        isAbsolute = true;
        if (isPathSep(p.charCodeAt(1))) {
          let j = 2;
          let last = j;
          while (j < len && !isPathSep(p.charCodeAt(j))) j++;
          if (j < len && j !== last) {
            const firstPart = p.slice(last, j);
            last = j;
            while (j < len && isPathSep(p.charCodeAt(j))) j++;
            if (j < len && j !== last) {
              last = j;
              while (j < len && !isPathSep(p.charCodeAt(j))) j++;
              if (j === len || j !== last) {
                device = "\\\\" + firstPart + "\\" + p.slice(last, j);
                rootEnd = j;
              }
            }
          }
        } else {
          rootEnd = 1;
        }
      } else if (isWindowsDeviceRoot(code) && p.charCodeAt(1) === 58) {
        device = p.slice(0, 2);
        rootEnd = 2;
        if (len > 2 && isPathSep(p.charCodeAt(2))) {
          isAbsolute = true;
          rootEnd = 3;
        }
      }

      if (device.length > 0) {
        if (resolvedDevice.length > 0) {
          if (device.toLowerCase() !== resolvedDevice.toLowerCase()) continue;
        } else {
          resolvedDevice = device;
        }
      }

      if (resolvedAbsolute) {
        if (resolvedDevice.length > 0) break;
      } else {
        resolvedTail = p.slice(rootEnd) + "\\" + resolvedTail;
        resolvedAbsolute = isAbsolute;
        if (isAbsolute && resolvedDevice.length > 0) break;
      }
    }

    resolvedTail = normalizeStringWin32(resolvedTail, !resolvedAbsolute);
    return resolvedAbsolute ? resolvedDevice + "\\" + resolvedTail : (resolvedDevice + resolvedTail || ".");
  },

  normalize(p) {
    assertString(p, "path");
    const len = p.length;
    if (len === 0) return ".";
    let rootEnd = 0;
    let device;
    let isAbsolute = false;
    const code = p.charCodeAt(0);

    if (len === 1) {
      return code === 47 ? "\\" : p;
    }
    if (isPathSep(code)) {
      isAbsolute = true;
      if (isPathSep(p.charCodeAt(1))) {
        let j = 2;
        let last = j;
        while (j < len && !isPathSep(p.charCodeAt(j))) j++;
        if (j < len && j !== last) {
          const firstPart = p.slice(last, j);
          last = j;
          while (j < len && isPathSep(p.charCodeAt(j))) j++;
          if (j < len && j !== last) {
            last = j;
            while (j < len && !isPathSep(p.charCodeAt(j))) j++;
            if (j === len) {
              return "\\\\" + firstPart + "\\" + p.slice(last) + "\\";
            }
            if (j !== last) {
              device = "\\\\" + firstPart + "\\" + p.slice(last, j);
              rootEnd = j;
            }
          }
        }
      } else {
        rootEnd = 1;
      }
    } else if (isWindowsDeviceRoot(code) && p.charCodeAt(1) === 58) {
      device = p.slice(0, 2);
      rootEnd = 2;
      if (len > 2 && isPathSep(p.charCodeAt(2))) {
        isAbsolute = true;
        rootEnd = 3;
      }
    }

    let tail = rootEnd < len ? normalizeStringWin32(p.slice(rootEnd), !isAbsolute) : "";
    if (tail.length === 0 && !isAbsolute) tail = ".";
    if (tail.length > 0 && isPathSep(p.charCodeAt(len - 1))) tail += "\\";
    if (device === undefined) {
      if (isAbsolute) return "\\" + tail;
      if (tail.length >= 2 && isWindowsDeviceRoot(tail.charCodeAt(0)) && tail.charCodeAt(1) === 58) {
        return ".\\" + tail;
      }
      return tail;
    }
    return isAbsolute ? device + "\\" + tail : device + tail;
  },

  isAbsolute(p) {
    assertString(p, "path");
    const len = p.length;
    if (len === 0) return false;
    const code = p.charCodeAt(0);
    return isPathSep(code) || (len > 2 && isWindowsDeviceRoot(code) && p.charCodeAt(1) === 58 && isPathSep(p.charCodeAt(2)));
  },

  join() {
    if (arguments.length === 0) return ".";
    let joined;
    let firstPart;
    for (let i = 0; i < arguments.length; ++i) {
      const arg = arguments[i];
      assertString(arg, "path");
      if (arg.length > 0) {
        if (joined === undefined) joined = firstPart = arg;
        else joined += "\\" + arg;
      }
    }
    if (joined === undefined) return ".";
    let needsReplace = true;
    let slashCount = 0;
    if (isPathSep(firstPart.charCodeAt(0))) {
      ++slashCount;
      const firstLen = firstPart.length;
      if (firstLen > 1 && isPathSep(firstPart.charCodeAt(1))) {
        ++slashCount;
        if (firstLen > 2) {
          if (isPathSep(firstPart.charCodeAt(2))) ++slashCount;
          else needsReplace = false;
        }
      }
    }
    if (needsReplace) {
      while (slashCount < joined.length && isPathSep(joined.charCodeAt(slashCount))) slashCount++;
      if (slashCount >= 2) joined = "\\" + joined.slice(slashCount);
    }
    return win32.normalize(joined);
  },

  relative(from, to) {
    assertString(from, "from");
    assertString(to, "to");
    if (from === to) return "";
    const fromOrig = win32.resolve(from);
    const toOrig = win32.resolve(to);
    if (fromOrig === toOrig) return "";
    from = fromOrig.toLowerCase();
    to = toOrig.toLowerCase();
    if (from === to) return "";

    let fromStart = 0;
    while (fromStart < from.length && from.charCodeAt(fromStart) === 92) fromStart++;
    let fromEnd = from.length;
    while (fromEnd - 1 > fromStart && from.charCodeAt(fromEnd - 1) === 92) fromEnd--;
    const fromLen = fromEnd - fromStart;

    let toStart = 0;
    while (toStart < to.length && to.charCodeAt(toStart) === 92) toStart++;
    let toEnd = to.length;
    while (toEnd - 1 > toStart && to.charCodeAt(toEnd - 1) === 92) toEnd--;
    const toLen = toEnd - toStart;

    const length = fromLen < toLen ? fromLen : toLen;
    let lastCommonSep = -1;
    let i = 0;
    for (; i < length; i++) {
      const fromCode = from.charCodeAt(fromStart + i);
      if (fromCode !== to.charCodeAt(toStart + i)) break;
      else if (fromCode === 92) lastCommonSep = i;
    }
    if (i !== length) {
      if (lastCommonSep === -1) return toOrig;
    } else {
      if (toLen > length) {
        if (to.charCodeAt(toStart + i) === 92) {
          return toOrig.slice(toStart + i + 1);
        }
        if (i === 2) {
          return toOrig.slice(toStart + i);
        }
      }
      if (fromLen > length) {
        if (from.charCodeAt(fromStart + i) === 92) {
          lastCommonSep = i;
        } else if (i === 2) {
          lastCommonSep = 3;
        }
      }
      if (lastCommonSep === -1) lastCommonSep = 0;
    }

    let out = "";
    for (i = fromStart + lastCommonSep + 1; i <= fromEnd; ++i) {
      if (i === fromEnd || from.charCodeAt(i) === 92) {
        out += out.length === 0 ? ".." : "\\..";
      }
    }
    toStart += lastCommonSep;
    if (out.length > 0) return out + toOrig.slice(toStart, toEnd);
    if (toOrig.charCodeAt(toStart) === 92) ++toStart;
    return toOrig.slice(toStart, toEnd);
  },

  toNamespacedPath(p) {
    if (typeof p !== "string" || p.length === 0) return p;
    const resolvedPath = win32.resolve(p);
    if (resolvedPath.length <= 2) return p;
    if (resolvedPath.charCodeAt(0) === 92) {
      if (resolvedPath.charCodeAt(1) === 92) {
        const code = resolvedPath.charCodeAt(2);
        if (code !== 63 && code !== 46) {
          return "\\\\?\\UNC\\" + resolvedPath.slice(2);
        }
      }
    } else if (isWindowsDeviceRoot(resolvedPath.charCodeAt(0)) &&
               resolvedPath.charCodeAt(1) === 58 &&
               resolvedPath.charCodeAt(2) === 92) {
      return "\\\\?\\" + resolvedPath;
    }
    return p;
  },

  dirname(p) {
    assertString(p, "path");
    const len = p.length;
    if (len === 0) return ".";
    let rootEnd = -1;
    let offset = 0;
    const code = p.charCodeAt(0);
    if (len === 1) return isPathSep(code) ? p : ".";
    if (isPathSep(code)) {
      rootEnd = offset = 1;
      if (isPathSep(p.charCodeAt(1))) {
        let j = 2;
        let last = j;
        while (j < len && !isPathSep(p.charCodeAt(j))) j++;
        if (j < len && j !== last) {
          last = j;
          while (j < len && isPathSep(p.charCodeAt(j))) j++;
          if (j < len && j !== last) {
            last = j;
            while (j < len && !isPathSep(p.charCodeAt(j))) j++;
            if (j === len) return p;
            if (j !== last) rootEnd = offset = j + 1;
          }
        }
      }
    } else if (isWindowsDeviceRoot(code) && p.charCodeAt(1) === 58) {
      rootEnd = len > 2 && isPathSep(p.charCodeAt(2)) ? 3 : 2;
      offset = rootEnd;
    }
    let end = -1;
    let matchedSlash = true;
    for (let i = len - 1; i >= offset; --i) {
      if (isPathSep(p.charCodeAt(i))) {
        if (!matchedSlash) {
          end = i;
          break;
        }
      } else {
        matchedSlash = false;
      }
    }
    if (end === -1) {
      if (rootEnd === -1) return ".";
      end = rootEnd;
    }
    return p.slice(0, end);
  },

  basename(p, suffix) {
    if (suffix !== undefined) assertString(suffix, "suffix");
    assertString(p, "path");
    let start = 0;
    let end = -1;
    let matchedSlash = true;
    if (p.length >= 2 && isWindowsDeviceRoot(p.charCodeAt(0)) && p.charCodeAt(1) === 58) {
      start = 2;
    }
    if (suffix !== undefined && suffix.length > 0 && suffix.length <= p.length) {
      if (suffix === p) return "";
      let extIdx = suffix.length - 1;
      let firstNonSlashEnd = -1;
      for (let i = p.length - 1; i >= start; --i) {
        const code = p.charCodeAt(i);
        if (isPathSep(code)) {
          if (!matchedSlash) {
            start = i + 1;
            break;
          }
        } else {
          if (firstNonSlashEnd === -1) {
            matchedSlash = false;
            firstNonSlashEnd = i + 1;
          }
          if (extIdx >= 0) {
            if (code === suffix.charCodeAt(extIdx)) {
              if (--extIdx === -1) end = i;
            } else {
              extIdx = -1;
              end = firstNonSlashEnd;
            }
          }
        }
      }
      if (start === end) end = firstNonSlashEnd;
      else if (end === -1) end = p.length;
      return p.slice(start, end);
    }
    for (let i = p.length - 1; i >= start; --i) {
      if (isPathSep(p.charCodeAt(i))) {
        if (!matchedSlash) {
          start = i + 1;
          break;
        }
      } else if (end === -1) {
        matchedSlash = false;
        end = i + 1;
      }
    }
    if (end === -1) return "";
    return p.slice(start, end);
  },

  extname(p) {
    assertString(p, "path");
    let start = 0;
    let startDot = -1;
    let startPart = 0;
    let end = -1;
    let matchedSlash = true;
    let preDotState = 0;
    if (p.length >= 2 && p.charCodeAt(1) === 58 && isWindowsDeviceRoot(p.charCodeAt(0))) {
      start = startPart = 2;
    }
    for (let i = p.length - 1; i >= start; --i) {
      const code = p.charCodeAt(i);
      if (isPathSep(code)) {
        if (!matchedSlash) {
          startPart = i + 1;
          break;
        }
        continue;
      }
      if (end === -1) {
        matchedSlash = false;
        end = i + 1;
      }
      if (code === 46) {
        if (startDot === -1) startDot = i;
        else if (preDotState !== 1) preDotState = 1;
      } else if (startDot !== -1) {
        preDotState = -1;
      }
    }
    if (startDot === -1 || end === -1 || preDotState === 0 ||
        (preDotState === 1 && startDot === end - 1 && startDot === startPart + 1)) {
      return "";
    }
    return p.slice(startDot, end);
  },

  format(pathObject) {
    if (pathObject === null || typeof pathObject !== "object") {
      const err = new TypeError('The "pathObject" argument must be of type Object.');
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    const dir = pathObject.dir || pathObject.root;
    const base = pathObject.base || ((pathObject.name || "") + (pathObject.ext ? (pathObject.ext.startsWith(".") ? pathObject.ext : "." + pathObject.ext) : ""));
    if (!dir) return base;
    return dir === pathObject.root ? dir + base : dir + "\\" + base;
  },

  parse(p) {
    assertString(p, "path");
    const ret = { root: "", dir: "", base: "", ext: "", name: "" };
    if (p.length === 0) return ret;
    const len = p.length;
    let rootEnd = 0;
    let code = p.charCodeAt(0);
    if (len === 1) {
      if (isPathSep(code)) {
        ret.root = ret.dir = p;
        return ret;
      }
      ret.base = ret.name = p;
      return ret;
    }
    if (isPathSep(code)) {
      rootEnd = 1;
      if (isPathSep(p.charCodeAt(1))) {
        let j = 2;
        let last = j;
        while (j < len && !isPathSep(p.charCodeAt(j))) j++;
        if (j < len && j !== last) {
          last = j;
          while (j < len && isPathSep(p.charCodeAt(j))) j++;
          if (j < len && j !== last) {
            last = j;
            while (j < len && !isPathSep(p.charCodeAt(j))) j++;
            if (j === len) rootEnd = j;
            else if (j !== last) rootEnd = j + 1;
          }
        }
      }
    } else if (isWindowsDeviceRoot(code) && p.charCodeAt(1) === 58) {
      if (len <= 2) {
        ret.root = ret.dir = p;
        return ret;
      }
      rootEnd = 2;
      if (isPathSep(p.charCodeAt(2))) {
        if (len === 3) {
          ret.root = ret.dir = p;
          return ret;
        }
        rootEnd = 3;
      }
    }
    if (rootEnd > 0) ret.root = p.slice(0, rootEnd);

    let startDot = -1;
    let startPart = rootEnd;
    let end = -1;
    let matchedSlash = true;
    let i = p.length - 1;
    let preDotState = 0;
    for (; i >= rootEnd; --i) {
      code = p.charCodeAt(i);
      if (isPathSep(code)) {
        if (!matchedSlash) {
          startPart = i + 1;
          break;
        }
        continue;
      }
      if (end === -1) {
        matchedSlash = false;
        end = i + 1;
      }
      if (code === 46) {
        if (startDot === -1) startDot = i;
        else if (preDotState !== 1) preDotState = 1;
      } else if (startDot !== -1) {
        preDotState = -1;
      }
    }
    if (end !== -1) {
      if (startDot === -1 || preDotState === 0 ||
          (preDotState === 1 && startDot === end - 1 && startDot === startPart + 1)) {
        ret.base = ret.name = p.slice(startPart, end);
      } else {
        ret.name = p.slice(startPart, startDot);
        ret.base = p.slice(startPart, end);
        ret.ext = p.slice(startDot, end);
      }
    }
    if (startPart > 0 && startPart !== rootEnd) {
      ret.dir = p.slice(0, startPart - 1);
    } else {
      ret.dir = ret.root;
    }
    return ret;
  },

  sep: "\\",
  delimiter: ";",
};

win32.win32 = win32;
Object.defineProperty(win32, "posix", {
  enumerable: true,
  configurable: true,
  get() { return require("path/posix"); },
  set(v) { Object.defineProperty(win32, "posix", { value: v, writable: true, enumerable: true, configurable: true }); },
});
module.exports = win32;
`
