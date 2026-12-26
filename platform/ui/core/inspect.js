// Engine, 6 of 7: from a place of the page back to the code. In the console of the browser,
// unasProKit.inspect() names, for the element clicked next, the source files of Drive that draw it
// and the file of the kit that goes with them.

// Names Drive gives several of its source files alike: they do not tell which file to open.
var VAGUE = ["styles", "styled", "components"];

// Returns the names of the components that draw this element, the nearest first. Drive keeps in
// production the names of its styled components, "<source file>__<component>", and those its
// interface kit sets. The short names webpack gives the other components say nothing: left out.
function componentsOf(node) {
  var key = Object.keys(node).filter(function (name) { return name.indexOf("__reactFiber$") === 0; })[0];
  var names = [];
  for (var fiber = key ? node[key] : null; fiber; fiber = fiber.return) {
    var type = fiber.elementType;
    var name = type && (type.displayName || (type.type && type.type.displayName));
    if (typeof name === "string" && names.indexOf(name) === -1) names.push(name);
  }
  return names;
}

// Returns the value of this attribute on the element, or on the nearest element around it that has one.
function nearest(node, attribute) {
  for (; node && node.getAttribute; node = node.parentNode) {
    var value = node.getAttribute(attribute);
    if (value) return value;
  }
  return "";
}

// Returns what ties an element of the page to the code: the file of the kit that added it (kit),
// or the file that would change it (file), named after the screen of the address and after the
// nearest source file of Drive with a name of its own. What every page shows goes to drive/layout/.
function describe(node, pathname) {
  var components = componentsOf(node);
  var parts = pathname.split("/").filter(Boolean);
  var screen = parts[parts.indexOf("drive") + 1] || "layout";
  var source = components.map(function (name) { return name.split("__"); })
    .filter(function (name) { return name.length === 2 && VAGUE.indexOf(name[0]) === -1; })[0];
  var added = nearest(node, "data-unas-kit");
  return {
    address: pathname,
    components: components,
    uic: nearest(node, "data-uic-component"),
    kit: added ? added + ".js" : "",
    file: source ? "drive/" + screen + "/" + source[0] + ".js" : "",
  };
}

// Names the code behind the next element clicked, in the console and as unasProKit.inspected, and
// keeps that click from Drive. Escape gives up.
state.inspect = function () {
  var events = ["pointerdown", "mousedown", "pointerup", "mouseup", "click"];
  var stop = function () {
    events.forEach(function (name) { document.removeEventListener(name, pick, true); });
    document.removeEventListener("keydown", giveUp, true);
  };
  var pick = function (event) {
    event.preventDefault();
    event.stopPropagation();
    if (event.type !== "click") return;
    stop();
    state.inspected = describe(event.target, window.location.pathname);
    console.log("unas-pro-kit: inspected", state.inspected);
  };
  var giveUp = function (event) {
    if (event.key === "Escape") stop();
  };
  events.forEach(function (name) { document.addEventListener(name, pick, true); });
  document.addEventListener("keydown", giveUp, true);
};
