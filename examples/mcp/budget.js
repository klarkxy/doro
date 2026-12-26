// Only the budget changes. No need to repeat the two lookups.
const units = Math.min(quote.available, Math.floor(inputs.budgetCents / quote.cents));
({ sku: quote.sku, units, totalCents: units * quote.cents });
