// Engine, 4 of 7: the override itself. Drive describes its pages to React through createElement and
// the jsx functions of React: the engine wraps them, and each file of drive/ changes what Drive
// describes at its own place, so that Drive itself draws the additions with its own components.

// Returns one child or several as a list.
function listOf(children) {
  return Array.isArray(children) ? children : [children];
}

// Returns what the files share: a way to read once what a component shows, and a fence around what
// the kit draws.
function shared(React) {
  // Returns what this reads once the component is shown, and null before.
  function useRead(readOnce) {
    var loaded = React.useState(null);
    var set = loaded[1];
    React.useEffect(function () {
      var shown = true;
      readOnce().then(function (value) { if (shown) set(value); });
      return function () { shown = false; };
    }, []);
    return loaded[0];
  }

  // Returns what this reads, null before the first answer, and a function that reads it again:
  // { value, failed, again }. It reads when the component is shown and each time the key changes.
  function useLoad(read, key) {
    var loaded = React.useState({ value: null, failed: "" });
    var set = loaded[1];
    var turn = React.useState(0);
    React.useEffect(function () {
      var shown = true;
      read().then(function (value) {
        if (shown) set({ value: value, failed: "" });
      }, function (error) {
        if (shown) set({ value: null, failed: error.message });
      });
      return function () { shown = false; };
    }, [key, turn[0]]);
    return { value: loaded[0].value, failed: loaded[0].failed, again: function () { turn[1](function (count) { return count + 1; }); } };
  }

  // Keeps a failure of what the kit draws inside it: around it, the page stays as Drive drew it.
  function Fence(props) {
    React.Component.call(this, props);
    this.state = { failed: false };
  }
  Fence.prototype = Object.create(React.Component.prototype);
  Fence.prototype.constructor = Fence;
  Fence.getDerivedStateFromError = function () { return { failed: true }; };
  Fence.prototype.componentDidCatch = function (error) { report(this.props.part, this.props.what, error, this.props.file); };
  Fence.prototype.render = function () { return this.state.failed ? null : this.props.children; };

  return { useRead: useRead, useLoad: useLoad, Fence: Fence };
}

// Returns the function that puts what a file draws behind a fence: a failure is then kept on that file.
function fenceOf(context, file) {
  return function (what, element, key) {
    return context.create(context.Fence, { key: key, part: file.state, what: what, file: file.id }, element);
  };
}

// Returns what the engine hands one file to prepare itself:
// - id: the path of the file, which it puts as "data-unas-kit" on what it adds to the page;
// - React, create: React as Drive loaded it, and its createElement before the engine wrapped it;
// - moduleWhere, exportWhere, sourceOf, named, exportBeside: ways to find what Drive does not give out:
//   "named" for a component Drive names ("displayName"), "exportBeside" for one it does not name;
// - api, useRead, useLoad: the API of the kit, and ways to read it from a component, once or again;
// - report, fence: what keeps the failures of the file on the file;
// - use, isOn, pages: what the other files made, whether one is still on, and the pages of the kit.
function toolsFor(context, file) {
  return {
    id: file.id,
    React: context.React,
    create: context.create,
    sourceOf: sourceOf,
    listOf: listOf,
    moduleWhere: function (label, test) { return moduleWhere(context.require, label, test); },
    exportWhere: function (label, moduleTest, exportTest) { return exportWhere(context.require, label, moduleTest, exportTest); },
    named: function (name, beside) { return componentNamed(context.require, name, beside); },
    exportBeside: function (label, text) { return exportBeside(context.require, label, text); },
    api: api,
    useRead: context.useRead,
    useLoad: context.useLoad,
    report: function (what, error) { report(file.state, what, error, file.id); },
    fence: fenceOf(context, file),
    use: function (id) { return madeBy(context, id, file.id); },
    isOn: function (id) { return Boolean(state.files[id] && state.files[id].on); },
    pages: function () { return pagesOf(context); },
  };
}

// Prepares one file and switches it on. A file that cannot be prepared is left out, and the others stay.
function prepareFile(context, file) {
  if (file.started) return;
  file.started = true;
  try {
    file.made = file.prepare(toolsFor(context, file));
    file.state.on = true;
  } catch (error) {
    report(file.state, "not set up", error, file.id);
  }
}

// Returns what a file made when it was prepared. It is prepared first when its turn has not come:
// the files need each other in an order the build does not know.
function madeBy(context, id, askedBy) {
  var file = files.filter(function (candidate) { return candidate.id === id; })[0];
  if (!file) throw new Error(askedBy + " uses " + id + ", which is not in the build");
  prepareFile(context, file);
  if (!file.state.on) throw new Error(id + " is not set up");
  return file.made;
}

// Returns the pages of the kit that could be prepared. The entry of a page in the menu of Drive has
// an id of its own, which tells a menu that holds it from one that does not.
function pagesOf(context) {
  return files.filter(function (file) { return file.kind === "page"; }).filter(function (file) {
    prepareFile(context, file);
    return file.state.on;
  }).map(function (file) {
    return { id: file.id, entryId: "unas-kit:" + file.id, address: file.made.address, entry: file.made.entry, draw: file.made.draw, fence: fenceOf(context, file) };
  });
}

// Returns one function of React, wrapped: the first override that applies to an element changes
// its properties or its children, and everything else goes to React as Drive wrote it.
// createElement takes the children as arguments, the jsx functions take them in the properties.
// An override that fails switches its file off: the wrapper then passes the calls on.
function wrap(original, childrenAreArguments, overrides) {
  return function (type, props) {
    if (!type || typeof type === "string") return original.apply(this, arguments);
    for (var index = 0; index < overrides.length; index++) {
      var file = overrides[index];
      if (!file.state.on) continue;
      try {
        if (!file.made.applies(type, props)) continue;
        file.state.seen++;
        var given = childrenAreArguments ? Array.prototype.slice.call(arguments, 2) : [];
        var change = file.made.change(props, given.length ? given : props && props.children);
        if (!change) break;
        file.state.hits++;
        var changed = change.props || props;
        if (childrenAreArguments) return original.apply(this, [type, changed].concat(change.children || given));
        if (change.children) changed = Object.assign({}, changed, { children: change.children });
        return original.call(this, type, changed, arguments[2]);
      } catch (error) {
        file.state.on = false;
        report(file.state, "override switched off", error, file.id);
      }
    }
    return original.apply(this, arguments);
  };
}

// Prepares every file, then wraps the functions of React with the overrides that could be prepared.
function install() {
  var require = driveRequire();
  var React = moduleWhere(require, "React 18", function (source) {
    return /version="18\.\d+\.\d+"/.test(source) && source.indexOf("useState") !== -1 &&
      source.indexOf("createElement") !== -1 && source.indexOf("__reactContainer$") === -1;
  });
  var jsx = moduleWhere(require, "the jsx functions of React", function (source) {
    return /\.jsx=/.test(source) && /\.jsxs=/.test(source);
  });
  var common = shared(React);
  var context = { require: require, React: React, create: React.createElement, useRead: common.useRead, useLoad: common.useLoad, Fence: common.Fence };
  files.forEach(function (file) { prepareFile(context, file); });
  var overrides = files.filter(function (file) { return file.kind === "override" && file.state.on; });
  React.createElement = wrap(React.createElement, true, overrides);
  jsx.jsx = wrap(jsx.jsx, false, overrides);
  jsx.jsxs = wrap(jsx.jsxs, false, overrides);
  state.installed = true;
}
