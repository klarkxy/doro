const library = require("library");

function collect({id, count}) {
    const paragraphs = [];
    const missing = [];
    for (let n = 1; n <= count; n++) {
        const page = library.read(id, n);
        if (page.reason) {
            const stop = page.reason !== "unreadable";
            missing.push({from: n, to: stop ? count : n, reason: page.reason});
            if (stop) break;
        } else {
            paragraphs.push(page.text);
        }
    }
    return {paragraphs, missing};
}

function summarize({paragraphs, missing}, words) {
    // Never join paragraphs across a gap or promote a partial count.
    const ranking = missing.length ? null : analyzer.rank(paragraphs, words);
    return {ranking, missing};
}

const first = collect(inputs);
summarize(first, inputs.words)
