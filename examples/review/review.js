const review = require("review");
const paths = [...new Set(await review.search())];
const pages = paths.flatMap(path => [1, 2].map(n => ({path, n})));
const reads = await Promise.allSettled(pages.map(({path, n}) => review.read(path, n)));

const matches = [];
const gaps = [];
for (const [i, read] of reads.entries()) {
    const {path, n} = pages[i];
    const id = path + ":" + n;
    const state = read.status === "rejected" ? "failed" : read.value.state;
    if (state !== "ok") gaps.push(id + " " + state);
    else if (read.value.text.startsWith("// TODO:")) matches.push(id);
}
({matches, gaps})
