package nodestdlib

const ttyJS = `"use strict";

function isatty() {
  return false;
}

function ReadStream() {
  const err = new Error("tty.ReadStream is not supported in doro");
  err.code = "ERR_DORO_UNSUPPORTED";
  throw err;
}

function WriteStream() {
  const err = new Error("tty.WriteStream is not supported in doro");
  err.code = "ERR_DORO_UNSUPPORTED";
  throw err;
}

module.exports = {
  isatty,
  ReadStream,
  WriteStream,
};
`
