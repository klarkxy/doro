const sku = inputs.sku;
const [inventory, pricing] = await Promise.all([stock, price].map(route =>
  require(route.module).call(route.name, { sku })
));
const quote = { sku, available: inventory.available, cents: pricing.cents };
quote;
