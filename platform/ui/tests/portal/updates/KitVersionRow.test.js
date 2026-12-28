// Tests of portal/updates/KitVersionRow.js, against the table "Application" of the Updates page of
// UniFi OS 6.0.20 as the browser holds it: the classes and the marks are the real ones, shortened.
// Usage: see tests/stand-ins.js.
"use strict";

const { test, afterEach } = require("node:test");
const assert = require("node:assert/strict");
const { JSDOM } = require("jsdom");
const { nas, load } = require("../../stand-ins.js");

const MARK = 'tr[data-unas-kit="portal/updates/KitVersionRow"]';
const cell = (column, inside) => '<td data-column-id="' + column + '" class="cell__BQp2qLHx cell-small"><div class="cellInner__BQp2qLHx ">' + inside + '</div><div class="resizeLine__BQp2qLHx"></div></td>';
const text = (value) => '<span data-uic-component="Text" data-uic-variant="body-primary" class="text__n8DSomxW">' + value + "</span>";
const PAGE = '<body id="portal-body"><div class="table-wrapper"><table class="table__BQp2qLHx"><thead><tr><th>Application</th><th>Status</th></tr></thead>' +
  '<tbody class="body__BQp2qLHx"><tr class="row__BQp2qLHx row-dark__BQp2qLHx clickable__BQp2qLHx">' +
  cell("id", '<div style="display: flex"><svg viewBox="0 0 256 256" class="Logo-module_logo__2wFoO"></svg>' + text("Drive") + "</div>") +
  cell("statusData", text("Up to Date")) +
  cell("releaseChannel", '<div data-uic-component="Selector.Root"><button id="react-aria:rn3:" aria-label="Release Channel">Early Access</button></div>') +
  cell("currentVersion", '<div class="container__9xW8x41Z">' + text("4.7.13") + "</div>") +
  cell("revertOptions", "") +
  cell("autoUpdateOn", '<label data-uic-component="Checkbox.Root"><input id="autoUpdate-drive" type="checkbox" checked></label>') +
  cell("auto-whitespace-column", "") +
  "</tr></tbody></table></div></body>";

const KEPT = ["document", "MutationObserver", "location", "confirm"].map((name) => [name, Object.getOwnPropertyDescriptor(globalThis, name)]);
afterEach(() => {
  for (const [name, descriptor] of KEPT) {
    if (descriptor) Object.defineProperty(globalThis, name, descriptor);
    else delete globalThis[name];
  }
});

// Opens a page of UniFi OS at an address, with the kit on the NAS answering, and loads the override.
function open(address, answers, html = PAGE) {
  const dom = new JSDOM("<!doctype html><html>" + html + "</html>");
  globalThis.document = dom.window.document;
  globalThis.MutationObserver = dom.window.MutationObserver;
  globalThis.location = { pathname: address, hostname: "nas.example" };
  const { state, errors } = load({ nas: nas(answers) });
  return { document: dom.window.document, file: state.files["portal/updates/KitVersionRow"], errors };
}

// Waits for the answer of the NAS and for the engine to look at the page again.
const settle = () => new Promise((resolve) => setTimeout(resolve, 250));
const texts = (row) => Array.from(row.querySelectorAll("td"), (td) => td.textContent);

test("the Updates page gets a row for the kit, with its release and the newer one", async () => {
  const { document, file, errors } = open("/drive/settings/updates", {
    "ext/kit/version": { status: 200, body: { installed: "v0.2.0-3-gfc1d1e6", latest: "v0.3.0", url: "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.0", updateAvailable: true } },
  });
  await settle();
  const rows = document.querySelectorAll("tbody tr");
  assert.equal(rows.length, 2);
  const row = document.querySelector(MARK);
  assert.equal(row, rows[1]);
  assert.deepEqual(texts(row), ["unas-pro-kit", "Update to 0.3.0", "Official", "0.2.0", "", "", ""]);
  assert.equal(row.querySelector('td[data-column-id="currentVersion"] [title]').title, "v0.2.0-3-gfc1d1e6");
  assert.equal(row.querySelector('td[data-column-id="releaseChannel"] button'), null);
  // One short link and nothing else: the column cuts a longer status, and what is cut cannot be clicked.
  assert.equal(row.querySelectorAll("a").length, 1);
  assert.equal(row.querySelector("a").getAttribute("role"), "button");
  assert.equal(row.querySelector('td[data-column-id="statusData"] [title]').title, "Install the release 0.3.0 of unas-pro-kit");
  const logo = row.querySelector('td[data-column-id="id"] svg');
  assert.equal(logo.getAttribute("class"), "Logo-module_logo__2wFoO");
  assert.equal(logo.children.length, 1);
  assert.equal(logo.firstChild.namespaceURI, "http://www.w3.org/2000/svg");
  assert.equal(logo.nextSibling.textContent, "unas-pro-kit");
  assert.equal(row.querySelectorAll("[id]").length, 0);
  assert.equal(row.className, "row__BQp2qLHx row-dark__BQp2qLHx");
  assert.deepEqual(texts(rows[0]).slice(0, 2), ["Drive", "Up to Date"]);
  assert.equal(document.getElementById("autoUpdate-drive").closest("tr"), rows[0]);
  assert.equal(file.hits, 1);
  assert.deepEqual(errors, []);
});

test("a kit that runs the latest release is up to date in plain text, and the row is put back when the page drops it", async () => {
  const { document, file } = open("/drive/settings/updates", {
    "ext/kit/version": { status: 200, body: { installed: "v0.3.0", latest: "v0.3.0", url: "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.0", updateAvailable: false } },
  });
  await settle();
  assert.deepEqual(texts(document.querySelector(MARK)).slice(0, 4), ["unas-pro-kit", "Up to Date", "Official", "0.3.0"]);
  assert.equal(document.querySelector(MARK + " a"), null);
  document.querySelector(MARK).remove();
  await settle();
  assert.deepEqual(texts(document.querySelector(MARK)).slice(0, 4), ["unas-pro-kit", "Up to Date", "Official", "0.3.0"]);
  assert.equal(document.querySelectorAll(MARK).length, 1);
  assert.equal(file.hits, 2);
});

test("a NAS that cannot tell the latest release shows the one installed, or nothing", async () => {
  const unknown = open("/drive/settings/updates", { "ext/kit/version": { status: 200, body: { installed: "dev", error: "the server answered 403" } } });
  await settle();
  assert.deepEqual(texts(unknown.document.querySelector(MARK)).slice(0, 4), ["unas-pro-kit", "Unknown", "Official", "dev"]);
  const off = open("/drive/settings/updates", { "ext/kit/version": { status: 501, body: { err: { msg: "not implemented" } } } });
  await settle();
  assert.deepEqual(texts(off.document.querySelector(MARK)).slice(0, 4), ["unas-pro-kit", "Unknown", "Official", ""]);
  assert.equal(off.document.querySelector(MARK + " [title]"), null);
  assert.match(off.file.error, /release not read/);
});

test("another page, or a page without the row of Drive, is left as it is", async () => {
  const other = open("/drive/dashboard", {});
  await settle();
  assert.equal(other.document.querySelector(MARK), null);
  assert.equal(other.file.seen, 0);
  const bare = open("/drive/settings/updates", {}, "<body><table><tbody><tr><td>UniFi OS</td></tr></tbody></table></body>");
  await settle();
  assert.equal(bare.document.querySelectorAll("tr").length, 1);
  assert.equal(bare.file.hits, 0);
});

const NEWER = { status: 200, body: { installed: "v0.2.0", latest: "v0.3.0", url: "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.0", updateAvailable: true } };
const status = (document) => document.querySelector(MARK + ' td[data-column-id="statusData"]');
const action = (document) => status(document).querySelector('a[role="button"]');
const click = (document) => action(document).dispatchEvent(new document.defaultView.Event("click", { bubbles: true, cancelable: true }));
// Waits for the row to ask how far the update is, this many times.
const polls = (count) => new Promise((resolve) => setTimeout(resolve, count * 2000 + 400));

test("Install asks the NAS for the latest release once the person agreed, and the row follows the update", async () => {
  const told = [
    { version: "v0.2.5", state: "failed", error: "an update before", at: "2026-12-26T09:00:00Z" },
    { version: "v0.3.0", state: "running", step: "install", at: "2026-12-26T10:00:05Z" },
    { version: "v0.3.0", state: "done", at: "2026-12-26T10:00:20Z" },
  ];
  let reads = 0;
  const answers = {
    "ext/kit/version": NEWER,
    "ext/kit/update": () => ({ status: 200, body: reads++ === 0 ? { state: "" } : told.shift() || told.done }),
    "POST ext/kit/update": (body) => ({ status: 200, body: { version: body.version, state: "running", step: "asked", at: "2026-12-26T10:00:00Z" } }),
  };
  told.done = { version: "v0.3.0", state: "done", at: "2026-12-26T10:00:20Z" };
  const questions = [];
  globalThis.confirm = (question) => { questions.push(question); return true; };
  const kit = nas(answers);
  const dom = new JSDOM("<!doctype html><html>" + PAGE + "</html>");
  globalThis.document = dom.window.document;
  globalThis.MutationObserver = dom.window.MutationObserver;
  globalThis.location = { pathname: "/drive/settings/updates", hostname: "nas.example" };
  const { errors } = load({ nas: kit });
  const document = dom.window.document;
  await settle();
  assert.equal(action(document).textContent, "Update to 0.3.0");
  click(document);
  assert.match(questions[0], /Install unas-pro-kit 0\.3\.0\?[\s\S]*verifies the signature[\s\S]*Release notes: https:\/\/github\.com\/tommy31\/unas-pro-kit\/releases\/tag\/v0\.3\.0$/);
  assert.equal(status(document).textContent, "Updating…");
  assert.equal(action(document), null);
  await settle();
  assert.deepEqual(kit.sent, [{ method: "POST", path: "ext/kit/update", body: { version: "v0.3.0" }, token: "token-of-the-session" }]);
  // The first answer is the end of an update before this one: the row keeps waiting.
  await polls(1);
  assert.equal(status(document).textContent, "Updating…");
  await polls(2);
  assert.equal(status(document).textContent, "Reload");
  assert.equal(status(document).querySelector("[title]").title, "Updated to 0.3.0: reload the page to run it");
  let reloaded = 0;
  globalThis.location = { pathname: "/drive/settings/updates", reload: () => { reloaded++; } };
  click(document);
  assert.equal(reloaded, 1);
  assert.deepEqual(errors, []);
});

test("an update is not asked without an agreement, and a refusal of the NAS is told with a way to try again", async () => {
  const answers = {
    "ext/kit/version": NEWER,
    "POST ext/kit/update": { status: 409, body: { err: { msg: "the update to v0.3.0 is in progress" } } },
  };
  let agreed = false;
  globalThis.confirm = () => agreed;
  const kit = nas(answers);
  const { document } = open("/drive/settings/updates", answers);
  globalThis.fetch = kit.fetch;
  await settle();
  click(document);
  await settle();
  assert.deepEqual(kit.sent, []);
  assert.equal(status(document).textContent, "Update to 0.3.0");
  agreed = true;
  click(document);
  await settle();
  assert.equal(kit.sent.length, 1);
  assert.equal(status(document).textContent, "Retry Update");
  assert.equal(status(document).querySelector("[title]").title, "The update failed: the update to v0.3.0 is in progress");
});

test("a page opened during an update tells how far it is, until the update ends", async () => {
  let reads = 0;
  const { document } = open("/drive/settings/updates", {
    "ext/kit/version": NEWER,
    "ext/kit/update": () => ({ status: 200, body: { version: "v0.3.0", state: reads++ === 0 ? "running" : "failed", error: "not signed", step: "download", at: "2026-12-26T10:00:05Z" } }),
  });
  await settle();
  assert.equal(status(document).textContent, "Updating…");
  assert.equal(action(document), null);
  await polls(1);
  assert.equal(status(document).textContent, "Retry Update");
  assert.equal(status(document).querySelector("[title]").title, "The update failed: not signed");
});
