// Engine of the React override, 1 of 7: the state every file reads and writes, and the way the files
// of pages/ and drive/ register themselves. build.js assembles the files of core/ one after the other
// inside one function, so they share their names. Each file of pages/ and drive/ gets a function of
// its own: it reaches the engine through "kit" and through what the engine hands it, nothing else.

// The list where webpack registers the chunks of Drive. Its name ends with the version of Drive:
// nginx-apply.sh reads it in the main script of Drive and writes it here.
var CHUNKS = "@DRIVE_CHUNKS@";

// Read from the console of the browser, as window.unasProKit. console.table(unasProKit.files) gives
// one line for each file of pages/ and drive/: whether it is on, how many times it met its place in
// Drive (seen) and changed it (hits), and its last failure.
var state = { installed: false, waiting: false, error: "", files: {} };
window.unasProKit = state;

// The files that registered themselves, in the order of the build.
var files = [];

// Keeps the cause of a failure where the console and the state show it: on the file that failed, or
// on the state itself when the failure is not that of one file.
function report(part, what, error, file) {
  part.error = what + ": " + String(error && error.message ? error.message : error);
  console.error("unas-pro-kit: " + (file ? file + ": " : "") + part.error);
}

// Keeps what one file registers until Drive runs: the engine then prepares the file, and leaves it
// out alone when it fails.
function register(kind, id, prepare) {
  state.files[id] = { kind: kind, on: false, seen: 0, hits: 0, error: "" };
  files.push({ id: id, kind: kind, prepare: prepare, state: state.files[id], made: null, started: false });
}

// What a file of pages/ or drive/ calls, once, with its own path and the function that prepares it.
// That function gets the tools of the engine (toolsFor, in core/react.js) and returns:
// - override: { applies(type, props), change(props, children) }, for one place of a screen of Drive;
// - page: { address, entry: { label, after, icon }, draw }, for a screen that Drive does not have;
// - define: anything that other files use;
// - portal: { address, place(document) }, for a page that UniFi OS draws itself (core/portal.js).
var kit = {
  override: function (id, prepare) { register("override", id, prepare); },
  page: function (id, prepare) { register("page", id, prepare); },
  define: function (id, prepare) { register("piece", id, prepare); },
  portal: function (id, prepare) { register("portal", id, prepare); },
};
