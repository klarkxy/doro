const saved = {paragraphs: inputs.paragraphs, words: inputs.words};
const ranking = analyzer.rank(saved.paragraphs, saved.words);
({calls: analyzer.calls, ranking})
