# Third-Party Test Fixture Licenses (`verify/npmcompat/testdata/`)

This directory contains **unmodified** third-party npm packages packed as offline deterministic `.tar.gz` test fixtures solely for verifying `doro`'s JavaScript runtime and npm compatibility harness (`#429`).

- **Distribution Scope**: Test-only fixtures under `verify/npmcompat/testdata/`. These archives are **never** embedded in or distributed with `doro` production binaries.
- **Unmodified Source Policy**: Every package is preserved verbatim from the official npm registry without source patches. Individual package `LICENSE` files remain intact inside each fixture archive.
- **Total Unique Packages**: 73
- **License Summary**: BSD-3-Clause (1), ISC (5), MIT (67)

| Package | Version | License | Fixtures | Upstream Integrity (SRI) |
|---|---|---|---|---|
| `@nodelib/fs.scandir` | `2.1.5` | MIT | globby-14 | `sha512-vq24Bq3ym5HEQm2NKCr...` |
| `@nodelib/fs.stat` | `2.0.5` | MIT | globby-14 | `sha512-RkhPPp2zrqDAQA/2jNh...` |
| `@nodelib/fs.walk` | `1.2.8` | MIT | globby-14 | `sha512-oGB+UxlgWcgQkgwo8Gc...` |
| `@sindresorhus/merge-streams` | `2.3.0` | MIT | globby-14 | `sha512-LtoMMhxAlorcGhmFYI+...` |
| `@types/debug` | `4.1.13` | MIT | unified-remark | `sha512-KSVgmQmzMwPlmtljOom...` |
| `@types/mdast` | `4.0.4` | MIT | unified-remark | `sha512-kGaNbPh1k7AFzgpud/g...` |
| `@types/ms` | `2.1.0` | MIT | unified-remark | `sha512-GsCCIZDE/p3i96vtEqx...` |
| `@types/unist` | `3.0.3` | MIT | unified-remark | `sha512-ko/gIFJRv177XgZsZcB...` |
| `bail` | `2.0.2` | MIT | unified-remark | `sha512-0xO6mYd7JB2YesxDKpl...` |
| `braces` | `3.0.3` | MIT | globby-14 | `sha512-yQbXgO/OSZVD2IsiLlr...` |
| `character-entities` | `2.0.2` | MIT | unified-remark | `sha512-shx7oQ0Awen/BRIdkjk...` |
| `csv-parse` | `7.0.3` | MIT | csv-parse | `sha512-YFd3QM/yo17vH91L1IO...` |
| `debug` | `4.4.3` | MIT | unified-remark | `sha512-RGwwWnwQvkVfavKVt22...` |
| `decode-named-character-reference` | `1.3.0` | MIT | unified-remark | `sha512-GtpQYB283KrPp6nRw50...` |
| `dequal` | `2.0.3` | MIT | unified-remark | `sha512-0je+qPKHEMohvfRTCEo...` |
| `devlop` | `1.1.0` | MIT | unified-remark | `sha512-RWmIqhcFf1lRYBvNmr7...` |
| `diff` | `10.0.1` | BSD-3-Clause | data-dev | `sha512-fWUzbsVHDNoW/++dd0s...` |
| `extend` | `3.0.2` | MIT | unified-remark | `sha512-fjquC59cD7CyW6urNXK...` |
| `fast-glob` | `3.3.3` | MIT | globby-14 | `sha512-7MptL8U0cqcFdzIzwOT...` |
| `fastq` | `1.20.5` | ISC | globby-14 | `sha512-+dv5giXJKX0KDuv811P...` |
| `fill-range` | `7.1.1` | MIT | globby-14 | `sha512-YsGpe3WHLK8ZYi4tWDg...` |
| `glob-parent` | `5.1.2` | ISC | globby-14 | `sha512-AOIgSQCepiJYwP3ARnG...` |
| `globby` | `14.1.0` | MIT | globby-14 | `sha512-0Ia46fDOaT7k4og1PDW...` |
| `ignore` | `7.0.18` | MIT | globby-14 | `sha512-bI/oTzsM5+A0ZoAToYl...` |
| `is-extglob` | `2.1.1` | MIT | globby-14 | `sha512-SbKbANkN603Vi4jEZv4...` |
| `is-glob` | `4.0.3` | MIT | globby-14 | `sha512-xelSayHH36ZgE7ZWhli...` |
| `is-number` | `7.0.0` | MIT | globby-14 | `sha512-41Cifkg6e8TylSpdtTp...` |
| `is-plain-obj` | `4.1.0` | MIT | unified-remark | `sha512-+Pgi+vMuUNkJyExiMBt...` |
| `mdast-util-from-markdown` | `2.1.0` | MIT | unified-remark | `sha512-KRLgmPaP2H1ul2bpoJk...` |
| `mdast-util-to-string` | `4.0.0` | MIT | unified-remark | `sha512-0H44vDimn51F0YwvxSJ...` |
| `merge2` | `1.4.1` | MIT | globby-14 | `sha512-8q7VEgMJW4J8tcfVPy8...` |
| `micromark` | `4.0.3` | MIT | unified-remark | `sha512-oGYfQzHSG5dOMovQcJ3...` |
| `micromark-core-commonmark` | `2.0.4` | MIT | unified-remark | `sha512-wxEeE8v8XVvOrxn1TZj...` |
| `micromark-factory-destination` | `2.0.1` | MIT | unified-remark | `sha512-Xe6rDdJlkmbFRExpTOm...` |
| `micromark-factory-label` | `2.0.1` | MIT | unified-remark | `sha512-VFMekyQExqIW7xIChcX...` |
| `micromark-factory-space` | `2.1.0` | MIT | unified-remark | `sha512-fS8hnLIjnjvdQIj39Ge...` |
| `micromark-factory-title` | `2.0.1` | MIT | unified-remark | `sha512-5bZ+3CjhAd9eChYTHsj...` |
| `micromark-factory-whitespace` | `2.0.1` | MIT | unified-remark | `sha512-Ob0nuZ3PKt/n0hORHyv...` |
| `micromark-util-character` | `2.1.1` | MIT | unified-remark | `sha512-wv8tdUTJ3thSFFFJKtp...` |
| `micromark-util-chunked` | `2.0.1` | MIT | unified-remark | `sha512-QUNFEOPELfmvv+4xiNg...` |
| `micromark-util-classify-character` | `2.0.1` | MIT | unified-remark | `sha512-K0kHzM6afW/MbeWYWLj...` |
| `micromark-util-combine-extensions` | `2.0.1` | MIT | unified-remark | `sha512-OnAnH8Ujmy59JcyZw8J...` |
| `micromark-util-decode-numeric-character-reference` | `2.0.2` | MIT | unified-remark | `sha512-ccUbYk6CwVdkmCQMyr6...` |
| `micromark-util-decode-string` | `2.0.1` | MIT | unified-remark | `sha512-nDV/77Fj6eH1ynwscYT...` |
| `micromark-util-edit-map` | `1.0.0` | MIT | unified-remark | `sha512-Pa2ljlsEL6sVwFaYeyr...` |
| `micromark-util-encode` | `2.0.1` | MIT | unified-remark | `sha512-c3cVx2y4KqUnwopcO9b...` |
| `micromark-util-html-tag-name` | `2.0.1` | MIT | unified-remark | `sha512-2cNEiYDhCWKI+Gs9T0T...` |
| `micromark-util-normalize-identifier` | `2.0.1` | MIT | unified-remark | `sha512-sxPqmo70LyARJs0w2Uc...` |
| `micromark-util-resolve-all` | `2.0.1` | MIT | unified-remark | `sha512-VdQyxFWFT2/FGJgwQnJ...` |
| `micromark-util-sanitize-uri` | `2.0.1` | MIT | unified-remark | `sha512-9N9IomZ/YuGGZZmQec1...` |
| `micromark-util-subtokenize` | `2.1.0` | MIT | unified-remark | `sha512-XQLu552iSctvnEcgXw6...` |
| `micromark-util-symbol` | `2.0.1` | MIT | unified-remark | `sha512-vs5t8Apaud9N28kgCrR...` |
| `micromark-util-types` | `2.0.3` | MIT | unified-remark | `sha512-oxB2Ik03hI0gv+VNn9t...` |
| `micromatch` | `4.0.8` | MIT | globby-14 | `sha512-PXwfBhYu0hBCPw8Dn0E...` |
| `ms` | `2.1.3` | MIT | cjs-small, unified-remark | `sha512-6FlzubTLZG3J2a/NVCA...` |
| `path-type` | `6.0.0` | MIT | globby-14 | `sha512-Vj7sf++t5pBD637NSfk...` |
| `picocolors` | `1.1.1` | ISC | cjs-small | `sha512-xceH2snhtb5M9liqDsm...` |
| `picomatch` | `2.3.2` | MIT | globby-14 | `sha512-V7+vQEJ06Z+c5tSye8S...` |
| `queue-microtask` | `1.2.3` | MIT | globby-14 | `sha512-NuaNSa6flKT5JaSYQzJ...` |
| `remark-parse` | `11.0.0` | MIT | unified-remark | `sha512-FCxlKLNGknS5ba/1lmp...` |
| `reusify` | `1.1.0` | MIT | globby-14 | `sha512-g6QUff04oZpHs0eG5p8...` |
| `run-parallel` | `1.2.0` | MIT | globby-14 | `sha512-5l4VyZR86LZ/lDxZTR6...` |
| `semver` | `7.8.6` | ISC | cjs-small | `sha512-9lpSSU4Mly3mrtruwLs...` |
| `slash` | `5.1.0` | MIT | globby-14 | `sha512-ZA6oR3T/pEyuqwMgAKT...` |
| `to-regex-range` | `5.0.1` | MIT | globby-14 | `sha512-65P7iz6X5yEr1cwcgvQ...` |
| `trough` | `2.2.0` | MIT | unified-remark | `sha512-tmMpK00BjZiUyVyvrBK...` |
| `unicorn-magic` | `0.3.0` | MIT | globby-14 | `sha512-+QBBXBCvifc56fsbuxZ...` |
| `unified` | `11.0.5` | MIT | unified-remark | `sha512-xKvGhPWw3k84Qjh8bI3...` |
| `unist-util-stringify-position` | `4.0.0` | MIT | unified-remark | `sha512-0ASV06AAoKCDkS2+xw5...` |
| `vfile` | `6.0.3` | MIT | unified-remark | `sha512-KzIbH/9tXat2u30jf+s...` |
| `vfile-message` | `4.0.4` | MIT | unified-remark | `sha512-66ycRswIkNmHH9PHku7...` |
| `yaml` | `2.9.1` | ISC | data-dev | `sha512-3NxN8+78OdzbT7C/WjG...` |
| `zod` | `3.25.76` | MIT | zod-v3 | `sha512-gzUt/qt81nXsFGKIFcC...` |
