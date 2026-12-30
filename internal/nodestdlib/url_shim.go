package nodestdlib

const urlJS = `"use strict";
const path = require("path");

const URL = globalThis.URL;
const URLSearchParams = globalThis.URLSearchParams;

function isWindowsMode(options) {
  if (options && typeof options === "object" && typeof options.windows === "boolean") {
    return options.windows;
  }
  return typeof globalThis.process === "object" && globalThis.process !== null && globalThis.process.platform === "win32";
}

function makeCodeError(Ctor, code, message) {
  const err = new Ctor(message);
  err.code = code;
  return err;
}

function fileURLToPath(urlOrString, options) {
  let u;
  if (typeof urlOrString === "string") {
    u = new URL(urlOrString);
  } else if (urlOrString instanceof URL) {
    u = urlOrString;
  } else {
    throw makeCodeError(TypeError, "ERR_INVALID_ARG_TYPE", 'The "path" argument must be of type string or an instance of URL');
  }
  if (u.protocol !== "file:") {
    throw makeCodeError(TypeError, "ERR_INVALID_URL_SCHEME", "The URL must be of scheme file");
  }

  const win = isWindowsMode(options);
  const rawPathname = u.pathname;
  const hostname = u.hostname;

  // Reject percent-encoded path separators.
  for (let i = 0; i < rawPathname.length; i++) {
    if (rawPathname[i] === "%") {
      const hex = rawPathname.slice(i + 1, i + 3).toLowerCase();
      if (hex === "2f") {
        throw makeCodeError(TypeError, "ERR_INVALID_FILE_URL_PATH", "File URL path must not include encoded / characters");
      }
      if (win && hex === "5c") {
        throw makeCodeError(TypeError, "ERR_INVALID_FILE_URL_PATH", "File URL path must not include encoded \\ characters");
      }
    }
  }

  const decoded = decodeURIComponent(rawPathname);

  if (win) {
    const winPath = decoded.replace(/\//g, "\\");
    if (hostname !== "") {
      return "\\\\" + hostname + winPath;
    }
    const letter = winPath.charCodeAt(1);
    const sep = winPath.charCodeAt(2);
    if (!((letter >= 65 && letter <= 90) || (letter >= 97 && letter <= 122)) || sep !== 58) {
      throw makeCodeError(TypeError, "ERR_INVALID_FILE_URL_PATH", "File URL path must be absolute");
    }
    return winPath.slice(1);
  }

  if (hostname !== "" && hostname !== "localhost") {
    throw makeCodeError(TypeError, "ERR_INVALID_FILE_URL_HOST", "File URL host must be \"localhost\" or empty on POSIX");
  }
  return decoded;
}

function encodeFilePathChars(str) {
  let out = "";
  for (let i = 0; i < str.length; i++) {
    const ch = str[i];
    const cp = str.codePointAt(i);
    if (cp > 0xffff) i++;
    if (ch === "%") out += "%25";
    else if (ch === "#") out += "%23";
    else if (ch === "?") out += "%3F";
    else if (ch === "\n") out += "%0A";
    else if (ch === "\r") out += "%0D";
    else if (ch === "\t") out += "%09";
    else if (ch === "\\") out += "%5C";
    else if (cp <= 0x20 || cp >= 0x7f) out += encodeURIComponent(String.fromCodePoint(cp));
    else out += String.fromCodePoint(cp);
  }
  return out;
}

function pathToFileURL(filepath, options) {
  if (typeof filepath !== "string") {
    throw makeCodeError(TypeError, "ERR_INVALID_ARG_TYPE", 'The "path" argument must be of type string');
  }
  const win = isWindowsMode(options);
  const pathImpl = win ? path.win32 : path.posix;
  let resolved = pathImpl.resolve(filepath);

  const hadTrailingSep = filepath.endsWith("/") || (win && filepath.endsWith("\\"));
  if (hadTrailingSep && !resolved.endsWith(pathImpl.sep)) {
    resolved += pathImpl.sep;
  }

  if (win) {
    if (resolved.startsWith("\\\\")) {
      const rest = resolved.slice(2);
      const slash = rest.indexOf("\\");
      if (slash === -1) {
        throw makeCodeError(TypeError, "ERR_INVALID_ARG_VALUE", "Invalid UNC path");
      }
      const host = rest.slice(0, slash);
      const pathPart = rest.slice(slash).replace(/\\/g, "/");
      return new URL("file://" + host + encodeFilePathChars(pathPart));
    }
    const posixified = resolved.replace(/\\/g, "/");
    return new URL("file:///" + encodeFilePathChars(posixified));
  }

  return new URL("file://" + encodeFilePathChars(resolved));
}

function urlToHttpOptions(u) {
  const options = {
    protocol: u.protocol,
    hostname: typeof u.hostname === "string" && u.hostname.startsWith("[")
      ? u.hostname.slice(1, -1)
      : u.hostname,
    hash: u.hash,
    search: u.search,
    pathname: u.pathname,
    path: (u.pathname || "") + (u.search || ""),
    href: u.href,
  };
  if (u.port !== "") {
    options.port = Number(u.port);
  }
  if (u.username || u.password) {
    options.auth = decodeURIComponent(u.username) + ":" + decodeURIComponent(u.password);
  }
  return options;
}

function format(urlObject, options) {
  if (typeof urlObject === "string") {
    return new URL(urlObject).href;
  }
  if (urlObject instanceof URL) {
    const opts = options || {};
    let out = urlObject.protocol;
    if (urlObject.host || urlObject.protocol === "file:") {
      out += "//";
      if (opts.auth !== false && (urlObject.username || urlObject.password)) {
        out += urlObject.username;
        if (urlObject.password) out += ":" + urlObject.password;
        out += "@";
      }
      out += urlObject.host;
    }
    out += urlObject.pathname;
    if (opts.search !== false) out += urlObject.search;
    if (opts.fragment !== false) out += urlObject.hash;
    return out;
  }
  if (urlObject && typeof urlObject === "object") {
    let proto = urlObject.protocol || "";
    if (proto && !proto.endsWith(":")) proto += ":";
    const slashes = urlObject.slashes || proto === "http:" || proto === "https:" || proto === "file:" || proto === "ftp:" || proto === "ws:" || proto === "wss:";
    let auth = urlObject.auth ? urlObject.auth + "@" : "";
    let host = urlObject.host || "";
    if (!host && urlObject.hostname) {
      host = urlObject.hostname + (urlObject.port ? ":" + urlObject.port : "");
    }
    let pathname = urlObject.pathname || "";
    let search = urlObject.search || "";
    if (!search && urlObject.query) {
      if (typeof urlObject.query === "string") {
        search = "?" + urlObject.query;
      } else {
        const qs = new URLSearchParams(urlObject.query).toString();
        if (qs) search = "?" + qs;
      }
    }
    let hash = urlObject.hash || "";
    if (hash && !hash.startsWith("#")) hash = "#" + hash;
    return proto + (slashes ? "//" : "") + auth + host + pathname + search + hash;
  }
  throw makeCodeError(TypeError, "ERR_INVALID_ARG_TYPE", 'The "urlObject" argument must be of type string or Object');
}

function parse(urlString, parseQueryString) {
  if (typeof urlString !== "string") {
    throw makeCodeError(TypeError, "ERR_INVALID_ARG_TYPE", 'The "url" argument must be of type string');
  }
  const hasScheme = /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(urlString);
  const u = hasScheme ? new URL(urlString) : new URL(urlString, "http://doro.invalid");
  const rawQuery = u.search ? u.search.slice(1) : null;
  let query = rawQuery;
  if (parseQueryString) {
    query = Object.create(null);
    for (const [k, v] of u.searchParams.entries()) {
      if (Object.prototype.hasOwnProperty.call(query, k)) {
        if (Array.isArray(query[k])) query[k].push(v);
        else query[k] = [query[k], v];
      } else {
        query[k] = v;
      }
    }
  }
  return {
    protocol: hasScheme ? u.protocol : null,
    slashes: hasScheme ? urlString.includes("://") : null,
    auth: hasScheme && (u.username || u.password) ? u.username + (u.password ? ":" + u.password : "") : null,
    host: hasScheme ? (u.host || null) : null,
    port: hasScheme ? (u.port || null) : null,
    hostname: hasScheme ? (u.hostname || null) : null,
    hash: u.hash || null,
    search: u.search || null,
    query: query,
    pathname: u.pathname,
    path: u.pathname + u.search,
    href: hasScheme ? u.href : urlString,
  };
}

function resolve(from, to) {
  return new URL(String(to), String(from)).href;
}

module.exports = {
  URL,
  URLSearchParams,
  fileURLToPath,
  pathToFileURL,
  urlToHttpOptions,
  format,
  parse,
  resolve,
};
`
