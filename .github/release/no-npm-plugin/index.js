// semantic-release depends on @semantic-release/npm even when no configuration uses it, and that
// brings in a second copy of npm with everything bundled in it. ../package.json overrides it with
// this. To publish to npm, remove the override.
throw new Error("@semantic-release/npm is stubbed out in .github/release (see no-npm-plugin/index.js)");
