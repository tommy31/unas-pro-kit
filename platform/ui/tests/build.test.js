// Tests of build.js: the one script made from the files of the override, and what it refuses.
// Usage: see tests/stand-ins.js.
"use strict";

const { test } = require("node:test");
const assert = require("node:assert/strict");
const crypto = require("node:crypto");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const vm = require("node:vm");
const { assemble, write, NAME } = require("../build.js");
const { tree } = require("./stand-ins.js");

test("the script holds the engine, then what the kit draws, then the screens of Drive, then the start", () => {
  const script = assemble();
  assert.deepEqual(script.split("\n").filter((line) => line.startsWith("// ---- ")).map((line) => line.slice(8)), [
    "core/kit.js", "core/webpack.js", "core/api.js", "core/react.js", "core/portal.js", "core/inspect.js",
    "pages/backup/BackupBrowser.js", "pages/backup/BackupIcon.js", "pages/backup/BackupPage.js", "pages/backup/BackupTexts.js", "pages/backup/FolderPicker.js", "pages/backup/FolderRestore.js", "pages/backup/TaskDetails.js", "pages/backup/TaskEditor.js",
    "pages/s3/BucketBrowser.js", "pages/s3/BucketDetails.js", "pages/s3/BucketIcon.js", "pages/s3/BucketList.js", "pages/s3/ConnectionDetails.js", "pages/s3/CopyButton.js", "pages/s3/DeleteSelected.js", "pages/s3/DriveParts.js", "pages/s3/FilesParts.js", "pages/s3/ItemDetails.js", "pages/s3/Layout.js",
    "pages/s3/NameDialog.js", "pages/s3/ObjectTable.js", "pages/s3/Paths.js", "pages/s3/S3Page.js", "pages/s3/ServerState.js", "pages/s3/UploadButton.js", "pages/s3/Usage.js",
    "pages/secrets/BrowserState.js", "pages/secrets/FrameSession.js", "pages/secrets/Paths.js", "pages/secrets/Removal.js", "pages/secrets/SecretDetails.js",
    "pages/secrets/SecretEditor.js", "pages/secrets/SecretIcon.js", "pages/secrets/SecretTable.js", "pages/secrets/SecretsApi.js", "pages/secrets/SecretsBrowser.js", "pages/secrets/SecretsList.js",
    "pages/secrets/SecretsPage.js", "pages/secrets/ValueFrame.js", "pages/secrets/VaultPanel.js", "pages/secrets/VaultRestore.js", "pages/secrets/VaultStates.js",
    "drive/dashboard/AllDrivesAndSnapshots.js", "drive/dashboard/Dashboard.js", "drive/dashboard/FileServices.js", "drive/dashboard/IscsiMetrics.js", "drive/dashboard/MainGraph.js",
    "drive/dashboard/StorageInfo.js", "drive/dashboard/styles.js", "drive/iscsi/Controls.js", "drive/iscsi/EditLunPanel.js",
    "drive/iscsi/HostGroupEditor.js", "drive/iscsi/RemoveLunDialog.js", "drive/layout/RootLayout.js", "drive/layout/SideNav.js",
    "portal/updates/KitVersionRow.js", "portal/updates/RevertPanel.js", "portal/updates/UpdatePrompt.js",
    "core/start.js",
  ]);
});

test("the script stays valid whatever ends the script of Drive: its first line can be lost", () => {
  const script = assemble();
  const [first, ...rest] = script.split("\n");
  assert.equal(first.startsWith("// unas-pro-kit:"), true);
  assert.equal(rest.find((line) => !line.startsWith("//")), ";(function () {");
  assert.equal(script.endsWith("})();\n"), true);
  assert.doesNotThrow(() => new vm.Script("window.drive = true;\n//# sourceMappingURL=swai.js.map" + script));
});

test("the same files give the same script", () => {
  assert.equal(assemble(), assemble());
});

test("a file that does not register itself once, under its own path, is refused", () => {
  const registers = (id) => 'kit.override("' + id + '", function () {\n  return {};\n});\n';
  assert.throws(() => assemble(tree({ "drive/dashboard/Moved.js": registers("drive/layout/Moved") })),
    { message: 'drive/dashboard/Moved.js must register itself once, as "drive/dashboard/Moved"; it registers: drive/layout/Moved' });
  assert.throws(() => assemble(tree({ "drive/dashboard/Twice.js": registers("drive/dashboard/Twice") + registers("drive/dashboard/Twice") })),
    { message: 'drive/dashboard/Twice.js must register itself once, as "drive/dashboard/Twice"; it registers: drive/dashboard/Twice, drive/dashboard/Twice' });
  assert.throws(() => assemble(tree({ "pages/s3/Silent.js": "var nothing = true;\n" })),
    { message: 'pages/s3/Silent.js must register itself once, as "pages/s3/Silent"; it registers: nothing' });
});

test("a file that is not a valid script is refused by its name: nothing of it reaches the script of Drive", () => {
  assert.throws(() => assemble(tree({ "drive/dashboard/Typo.js": 'kit.override("drive/dashboard/Typo", function () {\n  return {;\n});\n' })),
    /^Error: drive\/dashboard\/Typo\.js is not a valid script: Unexpected token ';'/);
  assert.throws(() => assemble(tree({ "core/api.js": "var api = {;\n" })), /^Error: core\/api\.js is not a valid script: /);
});

test("files that are valid one by one and not once together are refused", () => {
  // Valid in a script of its own, refused in the strict function the files of the engine share.
  assert.throws(() => assemble(tree({ "core/api.js": "var api = {};\nwith (api) {}\n" })), /^Error: unas-kit-override\.js is not a valid script: /);
});

test("the build writes the script with the mark nginx-apply.sh checks", () => {
  const directory = path.join(fs.mkdtempSync(path.join(os.tmpdir(), "unas-kit-out-")), "out");
  const mark = write(directory);
  const script = fs.readFileSync(path.join(directory, NAME));
  assert.equal(script.toString(), assemble());
  assert.equal(mark, crypto.createHash("sha256").update(script).digest("hex"));
  assert.equal(fs.readFileSync(path.join(directory, NAME + ".sha256"), "utf8"), mark + "  unas-kit-override.js\n");
  assert.deepEqual(fs.readdirSync(directory).sort(), ["unas-kit-override.js", "unas-kit-override.js.sha256"]);
});
