const { ms, limit } = inputs;
if (!Array.isArray(ms) || !ms.every(Number.isFinite) || !Number.isFinite(limit)) {
  throw new Error("expected numeric ms array and limit");
}
ms.filter(value => value >= limit);
