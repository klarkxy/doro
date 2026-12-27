exports.median = function (ms) {
  if (!Array.isArray(ms) || !ms.length || !ms.every(Number.isFinite)) {
    throw new Error("expected non-empty numeric ms array");
  }
  const sorted = ms.slice().sort((a, b) => a - b);
  const mid = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
};
