// A word contributes at most once per adjacent pair, even if repeated in a paragraph.
function makeAnalyzer() {
    let calls = 0;
    function rank(paragraphs, words) {
        calls++;
        const rows = paragraphs.map(text => new Set(text.split(/\s+/)));
        const ranking = [];
        for (const word of new Set(words)) {
            let pairs = 0;
            for (let i = 1; i < rows.length; i++) {
                if (rows[i - 1].has(word) && rows[i].has(word)) pairs++;
            }
            if (pairs) ranking.push([word, pairs]);
        }
        return ranking.sort(([a, x], [b, y]) => y - x || (a < b ? -1 : a > b ? 1 : 0));
    }
    return {rank, get calls() { return calls; }};
}
