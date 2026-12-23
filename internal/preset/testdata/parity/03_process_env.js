"use strict";
const exe = inputs.helperExe;

// 1. Doro API keys are stripped from process.env and child processes
const hasDoroKeyInEnv = "DORO_API_KEY" in process.env || process.env.DORO_API_KEY !== undefined;
const hasOpenAIKeyInEnv = "OPENAI_API_KEY" in process.env || process.env.OPENAI_API_KEY !== undefined;
const childDoroKey = (await $`${exe} env DORO_API_KEY`.text()).trim();

// 2. Setting, checking, enumerating, and propagating process.env to child $
process.env.PARITY_CUSTOM_VAR = "hello-parity-123";
const inOperator = "PARITY_CUSTOM_VAR" in process.env;
const inKeys = Object.keys(process.env).indexOf("PARITY_CUSTOM_VAR") >= 0;
const childSawSet = (await $`${exe} env PARITY_CUSTOM_VAR`.text()).trim();

// 3. Deleting removes from both process.env and subsequent child processes
delete process.env.PARITY_CUSTOM_VAR;
const afterDeleteVal = process.env.PARITY_CUSTOM_VAR === undefined;
const childSawDelete = (await $`${exe} env PARITY_CUSTOM_VAR`.text()).trim();

// 4. Documented OS-specific difference: Windows env keys are case-insensitive; Unix keys are case-sensitive.
process.env.PARITY_CASE_KEY = "upper";
const lowerLookup = process.env.parity_case_key;
const caseBehaviorMatchesOS = process.platform === "windows"
  ? lowerLookup === "upper"
  : lowerLookup === undefined;

({
  hasDoroKeyInEnv,
  hasOpenAIKeyInEnv,
  childDoroKey,
  inOperator,
  inKeys,
  childSawSet,
  afterDeleteVal,
  childSawDelete,
  caseBehaviorMatchesOS
});
