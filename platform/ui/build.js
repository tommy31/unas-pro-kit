#!/usr/bin/env node
// Assembles the files of the Drive interface override (core/, pages/, drive/) into the one script that nginx appends to the main
// script of Drive, and refuses whatever is not a valid script: appended to the script of Drive, a
// syntax error would keep Drive itself from loading.
// Usage: node platform/ui/build.js [output directory]
//   It writes unas-kit-override.js and unas-kit-override.js.sha256, in out/ui of the repository unless
//   another directory is given. deploy.sh copies both to the NAS, and nginx-apply.sh installs the
//   script only with that mark.
"use strict";

const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const ROOT = __dirname;
const NAME = "unas-kit-override.js";
// The engine, in the order it reads. Its files share one function, and so their names.
const CORE = ["core/kit.js", "core/webpack.js", "core/api.js", "core/react.js", "core/portal.js", "core/inspect.js"];
// The end of the script: it starts the engine once every file below has registered itself.
const LAST = "core/start.js";
// The folders whose files register themselves under their own path: what the kit draws, then the
// screens of Drive it changes, then the pages of UniFi OS it changes.
const FOLDERS = ["pages", "drive", "portal"];
const HEAD = [
  "// unas-pro-kit: appended by nginx to the main script of UniFi Drive. This line is expendable: it joins the last line of that script when that line has no end.",
  "// React override, assembled by build.js from the files named below: change those files, never this one.",
  "// It starts with \";\" and catches its own errors: it stays valid whatever ends the script of Drive,",
  "// and it can never stop Drive from starting.",
  ";(function () {",
  "\"use strict\";",
];
const TAIL = "})();";

// Returns the script files under a folder, as paths from the root, in an order that never changes.
function filesUnder(root, folder) {
  const found = [];
  for (const entry of fs.readdirSync(path.join(root, folder), { withFileTypes: true })) {
    const inside = folder + "/" + entry.name;
    if (entry.isDirectory()) found.push(...filesUnder(root, inside));
    else if (entry.name.endsWith(".js")) found.push(inside);
  }
  return found.sort();
}

// Refuses a text that is not a valid script, and names where it comes from.
function compile(text, name) {
  try {
    new vm.Script(text, { filename: name });
  } catch (error) {
    throw new Error(name + " is not a valid script: " + error.message + " (" + String(error.stack).split("\n")[0] + ")");
  }
}

// Returns the text of one file of the override, checked on its own so that a mistake names its file.
function sourceOf(root, file) {
  const text = fs.readFileSync(path.join(root, file), "utf8").trimEnd();
  compile(text, file);
  return text;
}

// Refuses a file of pages/ or drive/ that does not register itself once, under its own path: the
// mark a file leaves in the page, and its line in the state, must lead back to that file.
function registered(file, text) {
  const id = file.slice(0, -".js".length);
  const calls = Array.from(text.matchAll(/\bkit\.(?:override|page|define|portal)\(\s*"([^"]*)"/g), (call) => call[1]);
  if (calls.length !== 1 || calls[0] !== id) {
    throw new Error(file + " must register itself once, as \"" + id + "\"; it registers: " + (calls.join(", ") || "nothing"));
  }
  return id;
}

// Returns the whole script. A file of pages/ or drive/ runs in a function of its own, and a failure
// while it registers is kept in the state: the other files still load.
function assemble(root = ROOT) {
  const parts = HEAD.slice();
  for (const file of CORE) parts.push("// ---- " + file, sourceOf(root, file));
  for (const file of FOLDERS.flatMap((folder) => filesUnder(root, folder))) {
    const text = sourceOf(root, file);
    const id = registered(file, text);
    parts.push("// ---- " + file, "try { (function () {", text, "})(); } catch (error) { report(state, " + JSON.stringify(id + " not loaded") + ", error); }");
  }
  parts.push("// ---- " + LAST, sourceOf(root, LAST), TAIL);
  const script = parts.join("\n") + "\n";
  compile(script, NAME);
  return script;
}

// Writes the script and its mark, as sha256sum reads it, and returns that mark.
function write(directory, root = ROOT) {
  const script = assemble(root);
  const mark = crypto.createHash("sha256").update(script).digest("hex");
  fs.mkdirSync(directory, { recursive: true });
  fs.writeFileSync(path.join(directory, NAME), script);
  fs.writeFileSync(path.join(directory, NAME + ".sha256"), mark + "  " + NAME + "\n");
  return mark;
}

// Builds into the directory given on the command line, or into out/ui of the repository.
function main() {
  if (process.argv.length > 3) throw new Error("usage: build.js [output directory]");
  const directory = path.resolve(process.argv[2] || path.join(ROOT, "..", "..", "out", "ui"));
  const mark = write(directory);
  console.log("ui-build: " + path.join(directory, NAME) + " sha256 " + mark);
}

if (require.main === module) {
  try {
    main();
  } catch (error) {
    console.error("ui-build: ERROR: " + error.message);
    process.exit(1);
  }
}

module.exports = { assemble, write, NAME };
