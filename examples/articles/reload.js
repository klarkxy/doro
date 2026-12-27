const fresh = require.reload("adjacent");
const reranked = fresh.rank(saved.paragraphs, saved.words);
({
    replaced: fresh !== analyzer && fresh === require("adjacent"),
    oldCalls: analyzer.calls,
    newCalls: fresh.calls,
    ranking: reranked
})
