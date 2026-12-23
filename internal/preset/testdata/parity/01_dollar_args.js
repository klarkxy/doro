"use strict";
const exe = inputs.helperExe;

// 1. Quotes, spaces, and literal backslashes (strings.raw)
const r1 = await $`${exe} echo-args "hello world" 'single arg' C:\Users\demo\file.txt`.json();

// 2. Shell metacharacters are passed verbatim with zero shell expansion
const meta = "a&b|c;d<e>f^g%PATH%$HOME$(whoami)*.js~";
const r2 = await $`${exe} echo-args ${meta}`.json();

// 3. Array interpolation expands to N separate arguments; empty array expands to 0
const flags = ["--one", "two words"];
const empty = [];
const r3 = await $`${exe} echo-args ${empty} ${flags} --tail=${"v 1"} ${""}`.json();

// 4. .lines() handles CRLF and LF identically across OSes
const lines = await $`${exe} print-crlf`.lines();

// 5. .text() and .bytes() UTF-8 encoding (including CJK)
const utf8Text = await $`${exe} print-utf8`.text();
const utf8Bytes = Array.from(await $`${exe} print-utf8`.bytes());

// 6. Non-zero exit throws ProcessError by default; .nothrow() resolves with exitCode
let caughtCode = null;
let caughtName = null;
try {
  await $`${exe} fail 7`;
} catch (err) {
  caughtName = err.name;
  caughtCode = err.exitCode;
}
const nothrowRes = await $`${exe} fail 7`.nothrow();

// 7. .timeout(undefined) is treated as unset (executes normally)
({
  r1,
  r2,
  r3,
  lines,
  utf8Text,
  utf8Bytes,
  caughtName,
  caughtCode,
  nothrowExit: nothrowRes.exitCode,
  nothrowStderr: nothrowRes.stderr.trim(),
  timeoutUnset: (await $`${exe} echo-args final`.timeout(undefined).json())[0]
});
