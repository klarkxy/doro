const ms = [12, 35, 12, 41];
const total = ms.reduce((sum, value) => sum + value, 0);
({ averageMs: total / ms.length, samples: ms.length });
