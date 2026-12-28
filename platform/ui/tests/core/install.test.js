// Tests of the engine (core/kit.js, webpack.js, react.js, start.js): when the override installs
// itself, what it leaves alone when it cannot, and how one file fails without the others.
// Usage: see tests/stand-ins.js.
"use strict";

const { test } = require("node:test");
const assert = require("node:assert/strict");
const { React, jsxRuntime, ORIGINAL, MODULES, KIT, without, fileServices, nas, driveRuns, load, tree, loadTree, draw } = require("../stand-ins.js");

test("the state has one line for each file of pages/ and drive/, in the order of the build", () => {
  const { state } = load();
  assert.deepEqual(Object.entries(state.files).map(([id, file]) => id + " " + file.kind + " " + file.on), [
    "pages/backup/BackupBrowser piece true",
    "pages/backup/BackupIcon piece true",
    "pages/backup/BackupPage page true",
    "pages/backup/BackupTexts piece true",
    "pages/backup/FolderPicker piece true",
    "pages/backup/FolderRestore piece true",
    "pages/backup/TaskDetails piece true",
    "pages/backup/TaskEditor piece true",
    "pages/s3/BucketBrowser piece true",
    "pages/s3/BucketDetails piece true",
    "pages/s3/BucketIcon piece true",
    "pages/s3/BucketList piece true",
    "pages/s3/ConnectionDetails piece true",
    "pages/s3/CopyButton piece true",
    "pages/s3/DeleteSelected piece true",
    "pages/s3/DriveParts piece true",
    "pages/s3/FilesParts piece true",
    "pages/s3/ItemDetails piece true",
    "pages/s3/Layout piece true",
    "pages/s3/NameDialog piece true",
    "pages/s3/ObjectTable piece true",
    "pages/s3/Paths piece true",
    "pages/s3/S3Page page true",
    "pages/s3/ServerState piece true",
    "pages/s3/UploadButton piece true",
    "pages/s3/Usage piece true",
    "pages/secrets/BrowserState piece true",
    "pages/secrets/FrameSession piece true",
    "pages/secrets/Paths piece true",
    "pages/secrets/Removal piece true",
    "pages/secrets/SecretDetails piece true",
    "pages/secrets/SecretEditor piece true",
    "pages/secrets/SecretIcon piece true",
    "pages/secrets/SecretTable piece true",
    "pages/secrets/SecretsApi piece true",
    "pages/secrets/SecretsBrowser piece true",
    "pages/secrets/SecretsList piece true",
    "pages/secrets/SecretsPage page true",
    "pages/secrets/ValueFrame piece true",
    "pages/secrets/VaultPanel piece true",
    "pages/secrets/VaultRestore piece true",
    "pages/secrets/VaultStates piece true",
    "drive/dashboard/AllDrivesAndSnapshots piece true",
    "drive/dashboard/Dashboard override true",
    "drive/dashboard/FileServices override true",
    "drive/dashboard/IscsiMetrics piece true",
    "drive/dashboard/MainGraph piece true",
    "drive/dashboard/StorageInfo override true",
    "drive/dashboard/styles piece true",
    "drive/iscsi/Controls piece true",
    "drive/iscsi/EditLunPanel override true",
    "drive/iscsi/HostGroupEditor override true",
    "drive/iscsi/RemoveLunDialog override true",
    "drive/layout/RootLayout override true",
    "drive/layout/SideNav override true",
    "portal/updates/KitVersionRow portal true",
    "portal/updates/RevertPanel piece true",
    "portal/updates/UpdatePrompt piece true",
  ]);
  assert.deepEqual({ installed: state.installed, waiting: state.waiting, error: state.error }, { installed: true, waiting: false, error: "" });
});

test("the UniFi OS portal runs the code of Drive after the script: the override waits for the end of that code", async () => {
  const { state, errors } = load({ chunks: null, nas: nas(KIT) });
  assert.deepEqual({ installed: state.installed, waiting: state.waiting }, { installed: false, waiting: true });
  assert.equal(React.createElement, ORIGINAL.createElement);
  driveRuns();
  assert.equal(state.installed, false);
  await Promise.resolve();
  assert.deepEqual({ installed: state.installed, waiting: state.waiting, error: state.error }, { installed: true, waiting: false, error: "" });
  // Each later chunk of Drive names the list again: the override is installed once.
  driveRuns();
  await Promise.resolve();
  assert.deepEqual(await draw(fileServices()), ["File Services", "SMB | Enabled", "NFS | Disabled", "kit:S3 | Running", "kit:iSCSI | 1 Host Connected", "tip"]);
  assert.deepEqual(errors, []);
});

test("a Drive that never runs leaves React as it is", () => {
  const { state, errors } = load({ chunks: null });
  assert.deepEqual({ installed: state.installed, waiting: state.waiting, error: state.error }, { installed: false, waiting: true, error: "" });
  assert.equal(React.createElement, ORIGINAL.createElement);
  assert.deepEqual(Object.values(state.files).map((file) => file.on), new Array(58).fill(false));
  assert.deepEqual(errors, []);
});

test("a list that cannot be watched is a failure, and Drive is left alone", () => {
  const define = Object.defineProperty;
  Object.defineProperty = () => { throw new Error("sealed"); };
  try {
    const { state } = load({ chunks: null });
    assert.deepEqual({ waiting: state.waiting, error: state.error }, { waiting: false, error: "override not installed: sealed" });
  } finally {
    Object.defineProperty = define;
  }
  assert.equal(React.createElement, ORIGINAL.createElement);
});

test("a webpack that does not hand over its require, and a Drive without React 18, wrap nothing", () => {
  assert.equal(load({ chunks: [] }).state.error, "override not installed: webpack did not hand over its require");
  assert.equal(load({ modules: without(14304) }).state.error, "override not installed: expected one module for React 18, found 0");
  const twice = { ...MODULES, 73336: MODULES[73335] };
  assert.equal(load({ modules: twice }).state.error, "override not installed: expected one module for the jsx functions of React, found 2");
  assert.equal(React.createElement, ORIGINAL.createElement);
  assert.equal(jsxRuntime.jsx, ORIGINAL.jsx);
});

test("a file that fails while it registers is kept in the state, and the others load", async () => {
  const root = tree({ "drive/dashboard/Broken.js": 'throw new Error("boom");\nkit.override("drive/dashboard/Broken", function () { return {}; });\n' });
  const { state, errors } = loadTree(root, { nas: nas(KIT) });
  assert.equal(state.error, "drive/dashboard/Broken not loaded: boom");
  assert.deepEqual(errors, ["unas-pro-kit: drive/dashboard/Broken not loaded: boom"]);
  assert.equal(state.files["drive/dashboard/Broken"], undefined);
  assert.equal(state.installed, true);
  assert.deepEqual((await draw(fileServices())).slice(3, 5), ["kit:S3 | Running", "kit:iSCSI | 1 Host Connected"]);
});

test("what a file names stays its own: two files can give the same name to two things", () => {
  const names = (id, value) => 'var SHARED = "' + value + '";\nkit.define("' + id + '", function () {\n  window.named = (window.named || []).concat(SHARED);\n  return SHARED;\n});\n';
  loadTree(tree({ "pages/s3/One.js": names("pages/s3/One", "one"), "pages/s3/Two.js": names("pages/s3/Two", "two") }));
  assert.deepEqual(globalThis.named, ["one", "two"]);
  delete globalThis.named;
});

test("a file that uses a file the build does not hold is left out alone", () => {
  const root = tree({ "drive/dashboard/Lonely.js": 'kit.override("drive/dashboard/Lonely", function (drive) {\n  drive.use("pages/s3/Missing");\n  return {};\n});\n' });
  const { state } = loadTree(root);
  assert.deepEqual(state.files["drive/dashboard/Lonely"], { kind: "override", on: false, seen: 0, hits: 0, error: "not set up: drive/dashboard/Lonely uses pages/s3/Missing, which is not in the build" });
  assert.equal(state.files["drive/dashboard/FileServices"].on, true);
});

test("two files that need each other are both left out", () => {
  const needs = (id, other) => 'kit.define("' + id + '", function (drive) {\n  return drive.use("' + other + '");\n});\n';
  const root = tree({ "pages/s3/Egg.js": needs("pages/s3/Egg", "pages/s3/Hen"), "pages/s3/Hen.js": needs("pages/s3/Hen", "pages/s3/Egg") });
  const { state } = loadTree(root);
  assert.deepEqual([state.files["pages/s3/Egg"].on, state.files["pages/s3/Hen"].on], [false, false]);
  assert.equal(state.files["pages/s3/Hen"].error, "not set up: pages/s3/Egg is not set up");
  assert.equal(state.files["pages/s3/S3Page"].on, true);
});

test("a file sees what another file made, and whether that file is still on", () => {
  const root = tree({
    "pages/s3/Piece.js": 'kit.define("pages/s3/Piece", function () {\n  return { name: "piece" };\n});\n',
    "drive/dashboard/Reader.js": 'kit.override("drive/dashboard/Reader", function (drive) {\n  window.read = [drive.use("pages/s3/Piece").name, drive.isOn("pages/s3/Piece"), drive.isOn("pages/s3/Missing"), drive.id];\n  return { applies: function () { return false; }, change: function () { return null; } };\n});\n',
  });
  loadTree(root);
  assert.deepEqual(globalThis.read, ["piece", true, false, "drive/dashboard/Reader"]);
  delete globalThis.read;
});
