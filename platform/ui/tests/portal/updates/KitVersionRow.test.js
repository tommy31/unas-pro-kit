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

const KEPT = ["document", "MutationObserver", "location"].map((name) => [name, Object.getOwnPropertyDescriptor(globalThis, name)]);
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

test("a UniFi OS or a Drive that was not tried with the kit is told in the row, unless an update is offered", async () => {
  const versions = { id: "versions", state: "warning", detail: "UniFi OS 6.2.6, Drive 4.7.13: UniFi OS 6.2.6 was not tried with this kit", remedy: "Check the pages of the kit in Drive, and the other checks." };
  const health = { status: 200, body: { state: "warning", checks: [{ id: "lio", state: "ok", detail: "loaded" }, versions] } };
  const release = (updateAvailable) => ({ status: 200, body: { installed: "v0.3.0", latest: updateAvailable ? "v0.3.1" : "v0.3.0", updateAvailable } });
  const current = open("/drive/settings/updates", { "ext/kit/version": release(false), "ext/health": health });
  await settle();
  const status = current.document.querySelector(MARK + ' td[data-column-id="statusData"] [title]');
  assert.equal(status.textContent, "Untested");
  assert.equal(status.title, "UniFi OS 6.2.6, Drive 4.7.13: UniFi OS 6.2.6 was not tried with this kit. Check the pages of the kit in Drive, and the other checks.");
  assert.deepEqual(current.errors, []);
  const behind = open("/drive/settings/updates", { "ext/kit/version": release(true), "ext/health": health });
  await settle();
  assert.equal(texts(behind.document.querySelector(MARK))[1], "Update to 0.3.1");
  const tried = open("/drive/settings/updates", { "ext/kit/version": release(false), "ext/health": { status: 200, body: { state: "ok", checks: [{ id: "versions", state: "ok", detail: "UniFi OS 6.0.20, Drive 4.7.13" }] } } });
  await settle();
  assert.equal(texts(tried.document.querySelector(MARK))[1], "Up to Date");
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

const PROMPT = '[data-unas-kit="portal/updates/UpdatePrompt"]';
// Presses a button of the bubble that asks before an update.
const answer = (document, text) => Array.from(document.querySelectorAll(PROMPT + " button")).find((found) => found.textContent === text)
  .dispatchEvent(new document.defaultView.Event("click", { bubbles: true, cancelable: true }));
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
  // The question is a bubble of the page, under the link: nothing is asked of the NAS before "Proceed".
  const prompt = document.querySelector(PROMPT);
  assert.equal(prompt.getAttribute("role"), "dialog");
  assert.equal(prompt.textContent, "Update unas-pro-kit to 0.3.0✕The NAS verifies the signature of the release before it installs it. The iSCSI targets keep serving. " +
    "The pages of the kit stop answering for a few seconds. Release NotesCancelProceed");
  assert.equal(prompt.querySelector("a").href, "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.0");
  assert.equal(status(document).textContent, "Update to 0.3.0");
  assert.deepEqual(kit.sent, []);
  answer(document, "Proceed");
  assert.equal(document.querySelector(PROMPT), null);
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
  const kit = nas(answers);
  const { document } = open("/drive/settings/updates", answers);
  globalThis.fetch = kit.fetch;
  await settle();
  // Each way to say no closes the bubble and asks nothing of the NAS.
  click(document);
  answer(document, "Cancel");
  click(document);
  answer(document, "✕");
  click(document);
  document.dispatchEvent(new document.defaultView.KeyboardEvent("keydown", { key: "Escape" }));
  click(document);
  document.body.dispatchEvent(new document.defaultView.Event("mousedown", { bubbles: true }));
  assert.equal(document.querySelector(PROMPT), null);
  click(document);
  click(document);
  assert.equal(document.querySelectorAll(PROMPT).length, 1);
  await settle();
  assert.deepEqual(kit.sent, []);
  assert.equal(status(document).textContent, "Update to 0.3.0");
  answer(document, "Proceed");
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

const UP_TO_DATE = { status: 200, body: { installed: "v0.3.4", latest: "v0.3.4", updateAvailable: false } };
const PANEL = '[data-unas-kit="portal/updates/RevertPanel"]';
const revertCell = (document) => document.querySelector(MARK + ' td[data-column-id="revertOptions"]');
const press = (element) => element.dispatchEvent(new element.ownerDocument.defaultView.Event("click", { bubbles: true, cancelable: true }));
const buttons = (document) => Array.from(document.querySelectorAll(PANEL + " button"), (button) => button.textContent);
const button = (document, text) => Array.from(document.querySelectorAll(PANEL + " button")).find((found) => found.textContent === text);

test("when Drive has an update, the row of the kit tells its own state and not the update of Drive", async () => {
  // The status of Drive is then a button, as the bundle of UniFi OS 6.2.6 writes it, and no text.
  const button = '<span data-uic-component="Tooltip.Trigger"><button type="button" class="button__aTn3yHkB button-inline__aTn3yHkB">Update to 4.7.16</button></span>';
  const { document } = open("/drive/settings/updates", {
    "ext/kit/version": { status: 200, body: { installed: "v0.4.0", latest: "v0.4.0", updateAvailable: false } },
  }, PAGE.replace(text("Up to Date"), button));
  await settle();
  const rows = document.querySelectorAll("tbody tr");
  assert.equal(texts(rows[0])[1], "Update to 4.7.16");
  assert.deepEqual(texts(rows[1]).slice(0, 4), ["unas-pro-kit", "Up to Date", "Official", "0.4.0"]);
  assert.equal(rows[1].querySelector("button"), null);
  assert.equal(status(document).querySelectorAll('[data-uic-component="Text"]').length, 1);
});

test("a kit with no release to go back to offers no Revert Options", async () => {
  const none = open("/drive/settings/updates", { "ext/kit/version": UP_TO_DATE, "ext/kit/update": { status: 200, body: { state: "", revertTo: "" } } });
  await settle();
  assert.equal(revertCell(none.document).textContent, "");
  // A kit that cannot update itself does not answer for its update at all.
  const old = open("/drive/settings/updates", { "ext/kit/version": UP_TO_DATE });
  await settle();
  assert.equal(revertCell(old.document).textContent, "");
  assert.equal(old.document.querySelector(PANEL), null);
});

test("Revert Options opens a panel with the two releases, which Cancel, the cross and Escape close", async () => {
  const { document, errors } = open("/drive/settings/updates", { "ext/kit/version": UP_TO_DATE, "ext/kit/update": { status: 200, body: { state: "", revertTo: "v0.3.3" } } });
  await settle();
  const link = revertCell(document).querySelector('a[role="button"]');
  assert.equal(link.textContent, "Revert Options");
  assert.equal(link.title, "Go back to the release 0.3.3 of unas-pro-kit");
  assert.equal(status(document).textContent, "Up to Date");
  press(link);
  const panel = document.querySelector(PANEL);
  assert.equal(panel.getAttribute("role"), "dialog");
  assert.match(panel.textContent, /^unas-pro-kit✕Version 0\.3\.4Current Version:0\.3\.4Notes→Revert to:0\.3\.3NotesRevert NowCancel/);
  assert.match(panel.textContent, /verifies its signature/);
  assert.deepEqual(Array.from(panel.querySelectorAll("a"), (a) => a.href), [
    "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.4", "https://github.com/tommy31/unas-pro-kit/releases/tag/v0.3.3",
  ]);
  assert.deepEqual(buttons(document), ["✕", "Revert Now", "Cancel"]);
  press(button(document, "Cancel"));
  assert.equal(document.querySelector(PANEL), null);
  press(link);
  press(link);
  assert.equal(document.querySelectorAll(PANEL).length, 1);
  press(button(document, "✕"));
  assert.equal(document.querySelector(PANEL), null);
  press(link);
  document.dispatchEvent(new document.defaultView.KeyboardEvent("keydown", { key: "Escape" }));
  assert.equal(document.querySelector(PANEL), null);
  assert.deepEqual(errors, []);
});

test("Revert Now asks the NAS for the release before, the panel and the row follow, then offer to reload", async () => {
  const told = [{ version: "v0.3.3", state: "running", step: "install", revert: true, at: "2026-12-26T10:00:05Z" }];
  const done = { version: "v0.3.3", state: "done", revert: true, at: "2026-12-26T10:00:20Z", revertTo: "" };
  let reads = 0;
  const kit = nas({
    "ext/kit/version": UP_TO_DATE,
    "ext/kit/update": () => ({ status: 200, body: reads++ === 0 ? { state: "", revertTo: "v0.3.3" } : told.shift() || done }),
    "POST ext/kit/revert": (body) => ({ status: 200, body: { version: body.version, state: "running", step: "asked", revert: true, at: "2026-12-26T10:00:00Z" } }),
  });
  const dom = new JSDOM("<!doctype html><html>" + PAGE + "</html>");
  globalThis.document = dom.window.document;
  globalThis.MutationObserver = dom.window.MutationObserver;
  globalThis.location = { pathname: "/drive/settings/updates", hostname: "nas.example" };
  const { errors } = load({ nas: kit });
  const document = dom.window.document;
  await settle();
  press(revertCell(document).querySelector("a"));
  press(button(document, "Revert Now"));
  assert.equal(status(document).textContent, "Reverting…");
  assert.equal(revertCell(document).textContent, "");
  assert.equal(button(document, "Revert Now").disabled, true);
  assert.match(document.querySelector(PANEL + ' [role="status"]').textContent, /^Reverting…/);
  await settle();
  assert.deepEqual(kit.sent, [{ method: "POST", path: "ext/kit/revert", body: { version: "v0.3.3" }, token: "token-of-the-session" }]);
  await polls(2);
  assert.equal(status(document).textContent, "Reload");
  assert.equal(status(document).querySelector("[title]").title, "Reverted to 0.3.3: reload the page to run it");
  assert.equal(document.querySelector(PANEL + ' [role="status"]').textContent, "Reverted to 0.3.3. Reload the page to run it.");
  assert.deepEqual(buttons(document), ["✕", "Reload", "Cancel"]);
  assert.deepEqual(errors, []);
});

test("a way back the NAS refuses is told in the panel, with a way to ask again, and never as an update", async () => {
  const kit = nas({
    "ext/kit/version": { status: 200, body: { installed: "v0.3.4", latest: "v0.3.5", updateAvailable: true } },
    "ext/kit/update": { status: 200, body: { state: "", revertTo: "v0.3.3" } },
    "POST ext/kit/revert": { status: 409, body: { err: { msg: "the kit cannot go back to the release \"v0.3.3\"" } } },
  });
  const dom = new JSDOM("<!doctype html><html>" + PAGE + "</html>");
  globalThis.document = dom.window.document;
  globalThis.MutationObserver = dom.window.MutationObserver;
  globalThis.location = { pathname: "/drive/settings/updates", hostname: "nas.example" };
  load({ nas: kit });
  const document = dom.window.document;
  await settle();
  press(revertCell(document).querySelector("a"));
  press(button(document, "Revert Now"));
  await settle();
  assert.equal(document.querySelector(PANEL + ' [role="status"]').textContent, 'The way back failed: the kit cannot go back to the release "v0.3.3"');
  assert.equal(button(document, "Revert Now").disabled, false);
  assert.equal(status(document).textContent, "Update to 0.3.5");
  assert.equal(revertCell(document).textContent, "Revert Options");
});

test("a page opened during a way back tells it, in words of its own", async () => {
  let reads = 0;
  const { document } = open("/drive/settings/updates", {
    "ext/kit/version": UP_TO_DATE,
    // The way back ends at the second answer: a row that follows one asks until it ends.
    "ext/kit/update": () => ({ status: 200, body: { version: "v0.3.3", state: reads++ === 0 ? "running" : "done", step: "download", revert: true, at: "2026-12-26T10:00:05Z", revertTo: "v0.3.3" } }),
  });
  await settle();
  assert.equal(status(document).textContent, "Reverting…");
  assert.equal(status(document).querySelector("[title]").title, "Going back to 0.3.3: download");
  assert.equal(revertCell(document).textContent, "");
  await polls(1);
  assert.equal(status(document).textContent, "Reload");
});
