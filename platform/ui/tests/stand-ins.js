// Stand-ins for Drive, shared by the tests of the React override: a webpack that hands React over,
// components with the names Drive gives its own, a router, a menu, a layout, and a NAS that answers
// the API of the kit. The tests load the script as build.js assembles it, with the real React 18.
// Usage, in a disposable container (each test file follows the path of the file it tests):
//   docker run --rm -v "$PWD/ui:/src:ro" node:22-alpine sh -c \
//     'mkdir /deps && cd /deps && npm install --silent --no-audit --no-fund react@18.3.1 react-test-renderer@18.3.1 jsdom@24.1.3 \
//      && NODE_PATH=/deps/node_modules node --test --experimental-test-coverage "/src/tests/**/*.test.js"'
"use strict";

const { afterEach } = require("node:test");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const React = require("react");
const jsxRuntime = require("react/jsx-runtime");
const TestRenderer = require("react-test-renderer");
const { assemble } = require("../build.js");

const SOURCES = path.join(__dirname, "..");
const CHUNKS = "WEBPACK_CHUNK_DRIVE_@ubnt/unifi-drive-ui@9.9.9";
// The files of the override, by what they do.
const FILES = { rows: "drive/dashboard/FileServices", menu: "drive/layout/SideNav", layout: "drive/layout/RootLayout", page: "pages/s3/S3Page", icon: "pages/s3/BucketIcon" };
const ORIGINAL = { createElement: React.createElement, cloneElement: React.cloneElement, jsx: jsxRuntime.jsx, jsxs: jsxRuntime.jsxs, error: console.error, log: console.log };
const MESSAGES = { smb: "SMB", nfs: "NFS", on: "Enabled", off: "Disabled" };

globalThis.window = globalThis;
globalThis.IS_REACT_ACT_ENVIRONMENT = true;

// Writes a script where the tests load it from. Every test file writes the same script to the same
// place, some of them at once: the name is only ever given to a whole file.
function place(script, file) {
  const staged = file + "." + process.pid;
  fs.writeFileSync(staged, script);
  fs.renameSync(staged, file);
  return file;
}

// Returns a script as nginx-apply.sh installs it: with the name of the chunk list of this Drive.
function installed(script) {
  return script.replaceAll("@DRIVE_CHUNKS@", CHUNKS);
}

const OVERRIDE = place(installed(assemble()), path.join(os.tmpdir(), "unas-kit-override.js"));

// Where the stand-in for the router of Drive is, and how a test follows it.
const LocationContext = React.createContext(null);
const router = { pathname: null };
// Set by a test to make the empty page of Drive fail when it is drawn.
const flags = { emptyPageFails: false };

// The function of Drive that makes its icons: the icon it returns computes the classes and the size
// of its drawing, with a hook as the one of Drive does, and hands them to that drawing.
const iconOf = function (drawing) {
  const drawn = ORIGINAL.createElement(drawing);
  return (props) => {
    const className = React.useMemo(() => "icon icon-" + props.variant, [props.variant]);
    return React.cloneElement(drawn, { className, baseclassname: props.variant === "fill" ? undefined : "", twotonedclassname: props.variant === "twoTone" ? "twoTone" : undefined, fillclassname: props.variant === "fill" ? "fill" : undefined, width: props.size, height: props.size });
  };
};

// The modules of the stand-in for Drive. The override finds a module by its source: each one holds, in
// a comment or in its code, what the source of the real module holds.
const MODULES = {
  14304: function (module) {
    // React: version="18.3.1", useState, createElement.
    module.exports = React;
  },
  47400: function (module) {
    // react-dom: version="18.3.1", useState, createElement, and __reactContainer$.
    module.exports = {};
  },
  73335: function (module) {
    // The jsx functions: e.jsx=a, e.jsxs=a.
    module.exports = jsxRuntime;
  },
  47767: function (module) {
    // The router: v7_relativeSplatPath.
    const d = LocationContext;
    function f(){return React.useContext(d).location}
    module.exports = { C5: function () { return null; }, zy: f, useLocation: f };
  },
  27080: function (module) {
    const mark = { "data-uic-component":"EmptyResult.Root" };
    const EmptyResult = (props) => {
      if (flags.emptyPageFails) throw new Error("no page");
      return ORIGINAL.createElement("section", mark, ORIGINAL.createElement("h1", null, props.title), ORIGINAL.createElement("p", null, props.description));
    };
    EmptyResult.displayName = "EmptyResult_Default";
    module.exports = { A: EmptyResult };
  },
  1: function (module) {
    module.exports = {};
  },
};

// Returns the modules of Drive without these ones.
function without(...ids) {
  return Object.fromEntries(Object.entries(MODULES).filter(([id]) => !ids.includes(Number(id))));
}

// Returns the list where webpack registers its chunks: it hands its require to the code of a chunk.
function webpackChunks(modules) {
  const cache = {};
  const require = (id) => {
    if (!cache[id]) {
      cache[id] = { exports: {} };
      modules[id](cache[id]);
    }
    return cache[id].exports;
  };
  require.m = modules;
  const chunks = [];
  chunks.push = (chunk) => { if (chunk[2]) chunk[2](require); };
  return chunks;
}

// Returns a stand-in for a styled component of Drive, with the name Drive gives it.
function named(name, tag) {
  const component = (props) => ORIGINAL.createElement(tag, { "data-unas-kit": props["data-unas-kit"] }, props.children);
  component.displayName = name;
  return component;
}

const Card = named("styles__DashboardCard", "section");
const Property = named("FileServices__Property", "div");
const Label = named("FileServices__PropertyLabel", "span");
const Value = named("FileServices__PropertyValue", "span");
const Text = named("Text", "b");
// Drive draws a text as a component that takes the name of a message and no child.
const Message = (props) => MESSAGES[props.id];

// Returns a row as Drive creates it: a label and a value, each a message inside its wrappers.
function driveRow(label, value) {
  return React.createElement(Property, null,
    React.createElement(Label, null, React.createElement(Text, { size: "body" }, React.createElement(Message, { id: label }))),
    React.createElement(Value, null, React.createElement(Text, { size: "body" }, React.createElement(Message, { id: value }))));
}

// Returns the card "File Services" as Drive creates it: no property, the rows in a fragment.
function fileServices() {
  return React.createElement(Card, null,
    React.createElement("h2", null, "File Services"),
    React.createElement(React.Fragment, null, driveRow("smb", "on"), driveRow("nfs", "off"), React.createElement("p", null, "tip")));
}

// Returns an entry of the menu as Drive describes one, with an icon made by the function of Drive,
// or with this component as its icon.
function entry(id, to, type, iconType) {
  const drawing = (props) => ORIGINAL.createElement("svg", { "data-icon": id, className: props.className });
  return { id, to, match: [to], icon: ORIGINAL.createElement(iconType || iconOf(drawing), { variant: "twoTone" }), label: id, type };
}

// Returns an entry that the UniFi OS portal adds to the menu: its icon is a component of the portal, or a plain tag.
function portalEntry(id, iconType) {
  return { id, to: id, match: [id], icon: ORIGINAL.createElement(iconType, { iconName: id, variant: "twoTone" }), label: id, type: "Tertiary" };
}

// The menu of Drive on a NAS where Drive shows its iSCSI page, and on a NAS where it does not. Drive
// keeps the same list while its entries do not change.
const WITH_ISCSI = [entry("Dashboard", "/dashboard"), entry("Home", "/home"), entry("Iscsi", "/iscsi"), entry("BackupTasks", "/backup-tasks"), entry("UserMgmt", "/users", "Secondary"), entry("Settings", "/settings", "Tertiary")];
const STOCK = WITH_ISCSI.filter((item) => item.id !== "Iscsi");
const PAGES = { "/dashboard": "dashboard of Drive", "/home": "files of Drive" };

// The stand-in for the router of Drive: it holds the address and gives the way to change it.
function Router(props) {
  const [pathname, navigate] = React.useState(props.at);
  router.pathname = pathname;
  return ORIGINAL.createElement(LocationContext.Provider, { value: { location: { pathname }, navigate } }, props.children);
}

// One entry of the menu, as Drive draws it: active at the addresses of the entry, and a press goes to its address.
function NavEntry({ to, match, icon, label }) {
  const { location, navigate } = React.useContext(LocationContext);
  const active = match.some((address) => location.pathname.startsWith(address));
  return ORIGINAL.createElement("a", { "aria-label": label, "data-active": active, onClick: () => navigate(to) }, React.cloneElement(icon, { size: 24 }));
}

const SideNav = React.memo(({ items }) => ORIGINAL.createElement("nav", null, items.map((item) => ORIGINAL.createElement(NavEntry, { key: item.id, ...item }))));
const Layout = React.memo(({ sideNav = null, children }) => ORIGINAL.createElement("main", null, sideNav, ORIGINAL.createElement("article", null, children)));

// What Drive draws at an address it has no page for: nothing, and it leaves for its dashboard.
function Leave() {
  const { navigate } = React.useContext(LocationContext);
  React.useEffect(() => { navigate("/dashboard"); }, [navigate]);
  return null;
}

// Returns the page of Drive at this address.
function pageAt(pathname) {
  return PAGES[pathname] ? ORIGINAL.createElement("p", null, PAGES[pathname]) : ORIGINAL.createElement(Leave);
}

// Drive itself, as it creates its layout: the menu with its entries, and the page of the address.
function Drive({ items }) {
  const { location } = React.useContext(LocationContext);
  return React.createElement(Layout, { sideNav: items.length > 0 && React.createElement(SideNav, { items }) },
    React.createElement(React.Suspense, { fallback: null }, pageAt(location.pathname)));
}

// The same Drive, written with the jsx functions.
function DriveWithJsx({ items }) {
  const { location } = React.useContext(LocationContext);
  return jsxRuntime.jsx(Layout, { sideNav: jsxRuntime.jsx(SideNav, { items }), children: jsxRuntime.jsx(React.Suspense, { fallback: null, children: pageAt(location.pathname) }) });
}

// Returns the answers of fetch for a NAS without the kit, or with it. A read is answered by its path,
// a change by its method and its path ("POST ext/…"); an answer can be a function of the body sent.
// "asked" lists the addresses read, "sent" the changes asked for, with the CSRF token they carried.
function nas(answers) {
  const asked = [];
  const sent = [];
  const fetch = (address, options = {}) => {
    const path = address.replace("/proxy/drive/api/v2/iscsi/", "");
    const method = options.method || "GET";
    const body = options.body === undefined ? undefined : JSON.parse(options.body);
    if (method === "GET") asked.push(address);
    else sent.push({ method, path, body, token: options.headers["X-CSRF-Token"] });
    let answer = answers[method === "GET" ? path : method + " " + path] || { status: 404, body: { err: { msg: "not found" } } };
    if (typeof answer === "function") answer = answer(body);
    return Promise.resolve({
      status: answer.status, ok: answer.status === 200,
      headers: { get: (name) => (name === "X-Csrf-Token" ? "token-of-the-session" : null) },
      json: () => Promise.resolve(answer.body),
    });
  };
  return { fetch, asked, sent };
}

const KIT = {
  "ext/s3/status": { status: 200, body: { state: "running" } },
  luns: { status: 200, body: { luns: [{ activeHostInitiators: ["iqn.a"] }, { activeHostInitiators: ["iqn.a"] }, { activeHostInitiators: [] }] } },
};

// Runs the code of Drive as webpack starts it: it creates its list, then makes it hand over its require.
function driveRuns() {
  const chunks = globalThis[CHUNKS] = globalThis[CHUNKS] || [];
  chunks.push = webpackChunks(MODULES).push;
}

// Loads the override as nginx makes the browser run it: after the script of Drive, before Drive draws.
function load(options = {}) {
  const errors = [];
  console.error = (...parts) => errors.push(parts.join(" "));
  if (options.chunks !== null) globalThis[CHUNKS] = options.chunks || webpackChunks(options.modules || MODULES);
  globalThis.fetch = (options.nas || nas({})).fetch;
  // The address of the page, as the browser gives it.
  globalThis.location = { hostname: "nas.example", ...globalThis.location };
  const script = options.script || OVERRIDE;
  delete require.cache[script];
  require(script);
  return { state: globalThis.unasProKit, errors };
}

// Returns a copy of the sources of the override with these files added or replaced, for what the
// real files must never do.
function tree(changes) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "unas-kit-tree-"));
  for (const folder of ["core", "pages", "drive", "portal"]) fs.cpSync(path.join(SOURCES, folder), path.join(root, folder), { recursive: true });
  for (const [file, text] of Object.entries(changes)) {
    fs.mkdirSync(path.dirname(path.join(root, file)), { recursive: true });
    fs.writeFileSync(path.join(root, file), text);
  }
  return root;
}

// Loads the override assembled from a copy of the sources.
function loadTree(root, options = {}) {
  return load({ ...options, script: place(installed(assemble(root)), path.join(root, "assembled.js")) });
}

// Waits for what the kit reads and for what Drive does once a page is drawn.
async function settle() {
  await TestRenderer.act(async () => { await new Promise((resolve) => setTimeout(resolve, 10)); });
}

// Draws an element, waits for what it reads, and returns what is drawn.
async function render(element) {
  let renderer;
  await TestRenderer.act(async () => { renderer = TestRenderer.create(element); });
  await settle();
  return renderer;
}

// Draws a card and returns the text of each of its lines, with a mark on the rows of the kit.
async function draw(element) {
  return lines((await render(element)).toJSON());
}

// Opens Drive at an address and returns what is drawn.
function open(at, items, component = Drive) {
  return render(ORIGINAL.createElement(Router, { at }, ORIGINAL.createElement(component, { items })));
}

// Presses an entry of the menu.
async function press(renderer, label) {
  const [link] = renderer.root.findAll((node) => node.type === "a" && node.props["aria-label"] === label);
  await TestRenderer.act(async () => { link.props.onClick(); });
  await settle();
}

// Returns the entries of the drawn menu, the active one in brackets.
function menu(renderer) {
  return renderer.root.findAll((node) => node.type === "a" && node.props["aria-label"]).map((link) => (link.props["data-active"] ? "[" + link.props["aria-label"] + "]" : link.props["aria-label"]));
}

// Returns the text of the drawn page.
function page(renderer) {
  return textOf(renderer.toJSON().children[renderer.toJSON().children.length - 1]);
}

// Returns the marks the kit left on what is drawn: the path of the file that added each element.
function marks(renderer) {
  return renderer.root.findAll((node) => typeof node.type === "string" && node.props["data-unas-kit"]).map((node) => node.props["data-unas-kit"]);
}

// Returns the text of a drawn node.
function textOf(node) {
  if (node === null) return "";
  if (typeof node === "string") return node;
  return (node.children || []).map(textOf).join(node.type === "div" || node.type === "section" ? " | " : "");
}

// Returns one text per child of the drawn card, with a mark on the rows of the kit.
function lines(card) {
  return (card.children || []).map((child) => (child.props["data-unas-kit"] ? "kit:" : "") + textOf(child));
}

// Puts React and the page back as a test found them.
function restore() {
  React.createElement = ORIGINAL.createElement;
  React.cloneElement = ORIGINAL.cloneElement;
  jsxRuntime.jsx = ORIGINAL.jsx;
  jsxRuntime.jsxs = ORIGINAL.jsxs;
  console.error = ORIGINAL.error;
  console.log = ORIGINAL.log;
  flags.emptyPageFails = false;
  delete globalThis[CHUNKS];
  delete globalThis.unasProKit;
  delete globalThis.document;
  delete globalThis.location;
}

afterEach(restore);

module.exports = {
  React, jsxRuntime, TestRenderer, ORIGINAL, CHUNKS, FILES, MODULES, KIT, WITH_ISCSI, STOCK,
  Card, Property, Label, Value, Layout, SideNav, Router, Drive, DriveWithJsx, router, flags,
  without, driveRow, fileServices, entry, portalEntry, nas, driveRuns, load, restore, tree, loadTree,
  settle, render, draw, open, press, menu, page, marks,
};

// Stand-ins for the components of Drive the S3 page is drawn with (pages/s3/DriveParts.js). Each
// module holds what the source of the real one holds: the name Drive gives the component, or a text
// of its own. A stand-in draws plain tags, with the properties a test presses or reads.
const host = ORIGINAL.createElement;
Object.assign(MODULES, {
  90101: function (module) {
    // The text of Drive: "data-uic-component":"Text".
    const Text = (props) => host("span", { title: props.title }, props.children);
    module.exports = { E: Text };
  },
  90102: function (module) {
    // The button of Drive: its classes are "content", "content-hidden", …
    const Button = (props) => (props.href
      ? host("a", { href: props.href, download: props.download, "aria-label": props["aria-label"] }, props.children)
      : host("button", { disabled: props.disabled, "data-variant": props.variant, onClick: props.onClick }, props.children));
    module.exports = { A: Button };
  },
  90103: function (module) {
    const ButtonIcon = (props) => host("button", { "data-unas-kit": props["data-unas-kit"], "aria-label": props["aria-label"], "aria-expanded": props["aria-expanded"], onClick: props.onPress }, props.children);
    ButtonIcon.displayName="ButtonIcon";
    module.exports = { A: ButtonIcon };
  },
  90104: function (module) {
    const TextInput = (props) => host("label", null, props.label,
      host("input", { value: props.value, "aria-label": props["aria-label"], placeholder: props.placeholder, "aria-invalid": props.isInvalid, onChange: props.onChange }), props.helpMessage ? host("small", null, props.helpMessage) : null);
    TextInput.displayName="TextInput_Default";
    module.exports = { ea: TextInput };
  },
  90105: function (module) {
    const SearchInput = (props) => host("input", { type: "search", "aria-label": props["aria-label"], value: props.value, onChange: props.onChange });
    SearchInput.displayName="SearchInput_Default";
    module.exports = { A: SearchInput };
  },
  90106: function (module) {
    const Table = (props) => host("table", null,
      host("thead", null, host("tr", null, props.columns.map((column) => host("th", { key: column.id }, column.renderLabel())))),
      host("tbody", null, props.items.map((item) => host("tr", { key: item[props.idField], onClick: () => props.onRowClick(item) },
        props.columns.map((column) => host("td", { key: column.id }, column.renderCell(item)))))));
    Table.displayName="styles__Table";
    module.exports = { XI: Table };
  },
  90107: function (module) {
    // The panel card of Drive: its classes are "trigger", "trigger-sidepanel-tight", …
    const PanelCard = (props) => host("section", null, props.header ? host("h2", null, props.header) : null, props.children);
    module.exports = { A: PanelCard };
  },
  90108: function (module) {
    // The alert of Drive: its classes are "alert", "alert-global", …
    const Alert = (props) => host("p", { role: "alert", "data-type": props.type }, props.text);
    module.exports = { A: Alert };
  },
  90109: function (module) {
    const StatusBall = (props) => host("i", { "data-status": props.variant });
    StatusBall.displayName="StatusBall";
    // The UI kit of Drive also gives out things that refuse to be read.
    const unreadable = new Proxy({}, { get() { throw new Error("can not be used in this way"); } });
    module.exports = { A: StatusBall, B: unreadable };
  },
  90110: function (module) {
    const Loading = () => host("progress");
    Loading.displayName="LoadingIndicator_Default";
    module.exports = { A: Loading };
  },
  90111: function (module) {
    const Modal = React.memo((props) => (props.isOpen ? host("dialog", { "aria-label": props.title, onClose: props.onRequestClose }, host("h2", null, props.title), props.children,
      props.actions.map((action, index) => host("button", { key: index, disabled: action.disabled, onClick: action.onClick }, action.text))) : null));
    Modal.displayName="Modal";
    module.exports = { A: Modal };
  },
  // The removal dialog of Drive. It has the number the tests of drive/iscsi/ give their own stand-in
  // for the same source file of Drive, which then replaces this one: Drive holds it alone only once.
  5011: function (module) {
    // displayName:"CountdownDialog__TextWrapper"
    // Its button opens a confirmation whose own button waits; the stand-in is that last button,
    // with what the confirmation says.
    const Countdown = React.memo(function (props) {
      const { countSeconds, title, body } = props;
      return host("button", { "data-seconds": countSeconds, "data-title": title, "data-body": body, disabled: props.isDisabledConfirm, onClick: props.onConfirm }, props.buttonText);
    });
    module.exports = { A: Countdown };
  },
  90113: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"CopyIcon", width: props.size }) };
  },
  90114: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"DownloadIcon", width: props.size }) };
  },
  90115: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"FileIcon", width: props.size }) };
  },
  90116: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"FolderIcon", width: props.size }) };
  },
  90117: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"TrashIcon", width: props.size }) };
  },
  90118: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"ArrowRightSecondaryIcon", width: props.size, style: props.style }) };
  },
  5006: function (module) {
    const mark = { "data-uic-component":"ButtonInline" };
    module.exports = { A: (props) => host("a", { ...mark, "aria-disabled": Boolean(props.isDisabled), onClick: props.isDisabled ? undefined : props.onClick }, props.children) };
  },
  90122: function (module) {
    // The card of a group in the column of filters of Drive.
    const GroupCard = (props) => host("section", null, host("h2", null, props.header), props.children);
    GroupCard.displayName="SecondaryPanelCard";
    module.exports = { f: GroupCard };
  },
  90123: function (module) {
    // The radio of Drive: its classes are "radio-light__…", "inputBox__…", …
    const Radio = (props) => host("label", null, host("input", { type: "radio", id: props.id, checked: props.checked, readOnly: true, onClick: props.onClick }), props.children);
    module.exports = { A: Radio };
  },
  90124: function (module) {
    // The progress bar of Drive, a styled thing: displayName:"ProgressBar__StyledStatusBar".
    const Progress = (props) => host("progress", { value: props.done, max: props.total });
    module.exports = { A: Progress };
  },
  90120: function (module) {
    module.exports = { A: (props) => host("svg", { "data-icon":"AddWithCircleIcon", width: props.size }) };
  },
  90121: function (module) {
    // styled-components: it marks its style tags "data-styled". A styled thing runs its rules with
    // the theme of Drive, and draws what it styles with what it is given, but for what starts with "$".
    const theme = { designToken: (name) => "token:" + name, viewportMinWidth: (name, rules) => rules };
    const make = (base) => {
      const style = (strings, ...rules) => React.forwardRef((props, ref) => {
        rules.forEach((rule) => rule({ ...props, theme }));
        return host(base, { ...Object.fromEntries(Object.entries(props).filter(([name]) => !name.startsWith("$"))), ref });
      });
      style.withConfig = () => style;
      return style;
    };
    const styled = (base) => make(base);
    for (const tag of ["div", "ul", "label", "line", "span"]) styled[tag] = make(tag);
    module.exports = { Ay: styled, NP: () => null };
  },
  90150: function (module) {
    // The styles of the dashboard of Drive: displayName:"styles__DashboardCard" displayName:"styles__DashboardCardHeader"
    // displayName:"styles__Title" displayName:"styles__ReadLikeText" displayName:"styles__WriteLikeText"
    module.exports = { pK: Card, uw: named("styles__DashboardCardHeader", "header"), hE: named("styles__Title", "h2"), jP: named("styles__ReadLikeText", "span"), mc: named("styles__WriteLikeText", "span"), e2: { Aqua: "color-aqua-06" } };
  },
  90152: function (module) {
    // The choice between a few things of Drive: displayName="QuickFilter_Default". It draws one
    // button for each thing, pressed when it is selected.
    const Tabs = (props) => host("nav", null, props.tabs.map((tab) => host("button", { key: tab.id, "aria-pressed": props.selectedTabs.has(tab.id), onClick: () => props.onTabSelect(tab.id) }, tab.label)));
    Tabs.displayName="QuickFilter_Default";
    module.exports = { A: Tabs };
  },
  90151: function (module) {
    // Another source file of Drive that names a title the same way: displayName:"styles__Title"
    module.exports = { A: named("styles__Title", "h3") };
  },
  90125: function (module) {
    // The checkbox of Drive: its classes are "checkbox-light__…", "inputBox__…", …
    const Checkbox = (props) => host("input", { type: "checkbox", id: props.id, "aria-label": props["aria-label"], "aria-checked": props.checked, checked: props.checked === true, onChange: props.onChange });
    module.exports = { A: React.memo(Checkbox) };
  },
  90126: function (module) {
    // The folder of Drive in its blue: it styles the icon, which another module draws.
    const Folder = (props) => host("svg", { "data-folder": props.variant });
    Folder.displayName="FolderIcon__StyledFolderIcon";
    module.exports = { A: Folder };
  },
  90119: function (module) {
    // The router, again: v7_relativeSplatPath. The function of Drive that gives the way to go to an address.
    const u = LocationContext;
    function y(){let{isDataRoute:e}=React.useContext(u);return e?null:React.useContext(u).navigate/*UseNavigateStable*/}
    module.exports = { Zp: y };
  },
});

// Stand-ins for what the page of the files of Drive is made of, which an open bucket is drawn with.
Object.assign(MODULES, {
  90130: function (module) {
    // The frame of the page of the files: displayName:"TwoColumnLayout__Container"
    const Frame = (props) => host("div", null,
      host("aside", { "data-side": "column" }, props.leftSideNav),
      host("div", { "data-side": "content" }, props.header, props.children),
      host("aside", { "data-side": "panel", "data-key": props.sideKey, "data-shown": props.showSidePanelOnMobile, onClose: props.closeSidePanelOnMobile },
        host("h2", null, props.sidePanelHeader), props.sidePanel));
    module.exports = { A: React.memo(Frame) };
  },
  90131: function (module) {
    const pass = (name) => {
      const component = (props) => host("div", null, props.children);
      component.displayName = name;
      return component;
    };
    // displayName:"ScrollContainer", displayName:"BrowseSidebarContent", displayName:"RowContainer"
    module.exports = { P: pass("ScrollContainer"), e: pass("BrowseSidebarContent"), Y: pass("RowContainer") };
  },
  90132: function (module) {
    const Disclosure = (props) => host("section", null, host("h2", null, props.label), props.children);
    Disclosure.displayName="Disclosure_Default";
    module.exports = { A: Disclosure };
  },
  90133: function (module) {
    const FilterOption = (props) => host("label", null, host("input", { type: "checkbox", id: props.id, "aria-label": props.label, checked: props.isSelected, onChange: props.onChange }), props.label);
    FilterOption.displayName="FilterCheckbox__FilterOption";
    module.exports = { U: FilterOption };
  },
  90134: function (module) {
    // The cards of the side panel: displayName:"SidebarCard", displayName:"Actions"
    const SidebarCard = (props) => host("section", { "data-unas-kit": props["data-unas-kit"] }, props.header ? host("h3", null, props.header) : null, props.children);
    SidebarCard.displayName = "SidebarCard";
    const Actions = (props) => host("div", null, props.children);
    Actions.displayName = "Actions";
    module.exports = { Ay: SidebarCard, ay: Actions };
  },
  90135: function (module) {
    // The property list of Drive marks its lines "data-sidebar-property":""
    function Properties(props) {
      const valueFallback = "";
      return host("dl", null, props.properties.map((line, index) => host("div", { key: index }, host("dt", null, line.label), host("dd", null, line.value || valueFallback))));
    }
    module.exports = { Ay: Properties, AR: () => null };
  },
  90136: function (module) {
    // The action of the side panel: displayName:"SidePanelActionButton__Container"
    const ActionLink = (props) => host("a", { "data-variant": props.variant, onClick: props.onClick }, props.children);
    module.exports = { A: React.memo(ActionLink) };
  },
  90137: function (module) {
    // The menu of a row: displayName:"TableRowPopover__Wrapper". The stand-in shows the menu at once.
    const RowMenu = (props) => host("div", null,
      host("button", { "aria-label": "Menu of " + props.item.path, onClick: props.onClickRow }),
      props.renderRowPopoverContent(() => { props.item.closed = (props.item.closed || 0) + 1; }, props.item));
    module.exports = { A: React.memo(RowMenu) };
  },
  90138: function (module) {
    // The entry of a menu: displayName:"ActionButton__StyledButton", justify-content:left;
    const MenuItem = (props) => host("button", { "data-color": props.color, onClick: props.onClick }, props.children);
    module.exports = { A: React.memo(MenuItem) };
  },
  90139: function (module) {
    // The side panel of Drive: displayName:"SidePanel__StyledSidePanel". The stand-in draws it only while it is in.
    const SidePanel = (props) => (props.in ? host("aside", { "data-side": "panel", "aria-label": "Side panel" },
      host("h2", null, props.header), host("button", { "aria-label": "Close", onClick: props.onClose }), props.children) : null);
    const Panel = React.memo(SidePanel);
    Panel.Footer = (props) => host("footer", null, props.children);
    module.exports = { A: Panel };
  },
});
