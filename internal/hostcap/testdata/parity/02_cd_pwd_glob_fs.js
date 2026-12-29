"use strict";
const exe = inputs.helperExe;
const rootPwd = pwd();

// All paths returned by pwd(), cd(), and glob() use forward slashes on every OS.
const hasBackslashInPwd = rootPwd.indexOf("\\") >= 0;

// glob() from root skips .env and .git/
const allEntries = await glob("**/*");
const envDirect = await glob(".env");
const gitDirect = await glob(".git/**/*");
const allTxt = await glob("**/*.txt");
const braced = await glob("src/*.{go,js}");

// cd() changes active cwd for fs.*, glob(), and $ simultaneously
const subPwd = cd("sub");
const noteFromSub = (await fs.read("note.txt")).content.trim();
const subGlob = await glob("*.txt");
const childPwd = (await $`${exe} pwd`.text()).trim();
await fs.write("written.txt", "ok-from-sub");
const writtenBack = (await fs.read("written.txt")).content;

// cd("..") and cd(rootPwd) roundtrip cleanly
cd("..");
const backPwd = pwd();
cd(subPwd);
cd(rootPwd);
const roundtripPwd = pwd();

({
  hasBackslashInPwd,
  skippedEnvAndGit: !allEntries.includes(".env") && !allEntries.includes(".git/HEAD") && envDirect.length === 0 && gitDirect.length === 0,
  allTxt,
  braced,
  subEndsWithSub: subPwd.endsWith("/sub"),
  noteFromSub,
  subGlob,
  childPwdMatchesSub: childPwd.replace(/\\/g, "/").toLowerCase().endsWith("/sub"),
  writtenBack,
  backMatchesRoot: backPwd === rootPwd,
  roundtripMatchesRoot: roundtripPwd === rootPwd
});
