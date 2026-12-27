const overview = help();
const packages = require.available();
for (const name of ["library", "adjacent"]) {
    if (!overview.includes(name) || !packages.includes(name)) {
        throw new Error("missing package: " + name);
    }
}
const match = help.search("article").matches.find(item => item.source === "module");
if (!match || match.module !== "library" || !help(match.id).includes("library")) {
    throw new Error("missing article reader");
}
const declaration = help(match.module);
if (!declaration.includes("read")) throw new Error("missing library.read");
declaration
