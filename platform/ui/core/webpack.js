// Engine, 2 of 7: what Drive does not give out by name. webpack numbers the modules of Drive and
// shortens their names, and both change with each version: a module is found by its source.

// Returns the source of a function, which stays the same from one version of Drive to the next
// when the numbers and the short names webpack gives do not.
function sourceOf(code) {
  return Function.prototype.toString.call(code);
}

// Returns the internal "require" of Drive, which webpack hands to the code of each chunk it registers.
function driveRequire() {
  var found = null;
  window[CHUNKS].push([[Symbol("unas-pro-kit")], {}, function (require) { found = require; }]);
  if (typeof found !== "function" || !found.m) throw new Error("webpack did not hand over its require");
  return found;
}

// Returns the one module of Drive whose source passes the test.
function moduleWhere(require, label, test) {
  var ids = Object.keys(require.m).filter(function (id) { return test(sourceOf(require.m[id])); });
  if (ids.length !== 1) throw new Error("expected one module for " + label + ", found " + ids.length);
  return require(ids[0]);
}

// Returns the one thing that passes the test among what the modules whose source passes theirs give
// out. The test of a thing must not call it: a component of Drive called outside React fails.
function exportWhere(require, label, moduleTest, exportTest) {
  var found = [];
  Object.keys(require.m).forEach(function (id) {
    if (!moduleTest(sourceOf(require.m[id]))) return;
    var exports = require(id);
    Object.keys(exports).forEach(function (name) {
      if (exportTest(exports[name]) && found.indexOf(exports[name]) === -1) found.push(exports[name]);
    });
  });
  if (found.length !== 1) throw new Error("expected one export for " + label + ", found " + found.length);
  return found[0];
}

// Returns the name Drive gives a component ("displayName"), or "" when it has none. A component
// wrapped by React.memo carries its name on what it wraps. Some of what Drive gives out refuses to
// be read at all: it has no name.
function nameOf(value) {
  if (!value || (typeof value !== "function" && typeof value !== "object")) return "";
  try {
    return value.displayName || (value.type && value.type.displayName) || "";
  } catch (error) {
    return "";
  }
}

// Returns the component Drive gives this name: a component of its UI kit, such as
// "Selector_Default", or a styled component, named after its source file, such as
// "styles__FooterButton". The names stay from one version of Drive to the next. When two source
// files of Drive use the same name, "beside" is another name that only the right one sets. Only the
// modules that set the names are run, and nothing they give out is called.
function componentNamed(require, name, beside) {
  var sets = function (source, wanted) {
    return source.indexOf('displayName="' + wanted + '"') !== -1 || source.indexOf('displayName:"' + wanted + '"') !== -1;
  };
  return exportWhere(require, 'the component "' + name + '"', function (source) {
    return sets(source, name) && (!beside || sets(source, beside));
  }, function (value) { return nameOf(value) === name; });
}

// Returns the one thing given out by the one module of Drive whose source holds this text: a
// component that has no name is found by a text only its source file holds.
function exportBeside(require, label, text) {
  return exportWhere(require, label, function (source) { return source.indexOf(text) !== -1; }, function (value) {
    return typeof value === "function" || (Boolean(value) && typeof value === "object");
  });
}

// Runs the installation once the code of Drive has run, and before Drive draws its first page.
// A browser that loads the script alone runs that code at once. The UniFi OS portal runs it after
// the script, when the script is loaded: webpack then creates its list, which this watches for.
function whenDriveRuns(run) {
  if (window[CHUNKS]) {
    run();
    return;
  }
  var chunks;
  Object.defineProperty(window, CHUNKS, {
    configurable: true,
    enumerable: true,
    get: function () { return chunks; },
    set: function (list) {
      var created = chunks === undefined;
      chunks = list;
      // webpack creates its list, then makes it hand over its require, in one run of code: the
      // installation waits for the end of that run. Drive draws later, on a task of its own.
      if (created) queueMicrotask(run);
    },
  });
  state.waiting = true;
}
