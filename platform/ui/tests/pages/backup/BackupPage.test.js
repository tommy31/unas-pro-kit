// Tests of pages/backup/: the page of the backup tasks of the LUNs, its table and its filters, the side
// panel of a task with its copies, the screen of three columns that creates or edits a task, and the
// restore of a copy.
// Usage: see tests/stand-ins.js.
"use strict";

const { test } = require("node:test");
const assert = require("node:assert/strict");
const { TestRenderer, KIT, STOCK, nas, load, open, menu, marks, restore } = require("../../stand-ins.js");
const { ok, refused, drawnText, pageText, tags, one, press, type, alerts, within } = require("../s3/s3-stand-ins.js");

const TASKS = "ext/backup-tasks";
const COPIES = "ext/backup-copies?share=Sauvegarde&folder=lun-backups";
const moment = (date) => new Date(date).toLocaleString();
const NIGHTLY = {
  id: "aaaaaaaaaaaaaaaa", name: "Nightly db", lunId: "lun-1", lunName: "db", share: "Sauvegarde", folder: "lun-backups",
  enabled: true, frequency: "daily", weekday: 0, hour: 2, minute: 30, keep: 7, since: "2026-12-20T10:00:00Z", next: "2026-12-27T02:30:00Z",
  last: { at: "2026-12-26T02:30:05Z", state: "successful", error: "", copy: "20261226T013000Z.img", slot: "2026-12-26T02:30:00Z" },
};
const MANUAL = {
  id: "bbbbbbbbbbbbbbbb", name: "Web by hand", lunId: "lun-2", lunName: "web", share: "Sauvegarde", folder: "lun-backups",
  enabled: false, frequency: "daily", weekday: 0, hour: 2, minute: 0, keep: 2, since: "2026-12-21T10:00:00Z",
};
const FOUND = { copies: [
  { lun: "db", copy: "20261225T013000Z.img", takenAt: "2026-12-25T01:30:00Z", sizeBytes: 1073741824, usedBytes: 52428800 },
  { lun: "db", copy: "20261226T013000Z.img", takenAt: "2026-12-26T01:30:00Z", sizeBytes: 1073741824, usedBytes: 53477376 },
  { lun: "web", copy: "20261224T013000Z.img", takenAt: "2026-12-24T01:30:00Z", sizeBytes: 1073741824, usedBytes: 1024 },
] };

// Returns the answers of a NAS with two backup tasks, with these ones added or replaced.
function answers(changes = {}) {
  return {
    ...KIT,
    luns: ok({ luns: [{ id: "lun-1", name: "db" }, { id: "lun-2", name: "web" }] }),
    "ext/backup-destinations": ok({ shares: ["Sauvegarde", "Photos"] }),
    [TASKS]: ok({ tasks: [NIGHTLY, MANUAL] }),
    [COPIES]: ok(FOUND),
    ...changes,
  };
}

// Opens the backup page on a NAS with these answers, at the list or at this address under it.
async function openBackup(given = answers(), under = "") {
  restore();
  const server = nas(given);
  const { state, errors } = load({ nas: server });
  const renderer = await open("/lun-backups" + under, STOCK);
  return { renderer, server, state, errors };
}

// Returns the lines of the table of the tasks.
function lines(renderer) {
  return tags(renderer, "tr").map(drawnText);
}

// Returns the side panel that is in.
function panel(renderer) {
  const found = tags(renderer, "aside").filter((node) => node.props["data-side"] === "panel");
  assert.equal(found.length, 1, "one side panel is in");
  return found[0];
}

// Returns the field of the screen of a task with this label.
function field(renderer, label) {
  const found = renderer.root.findByType("article").findAll((node) => node.type === "label" && drawnText(node).startsWith(label) && node.findAllByType("input").some((input) => input.props.type !== "radio"));
  assert.equal(found.length, 1, "one field named " + label);
  return found[0].findByType("input");
}

// Returns the radio of the page with this identifier.
function radio(renderer, id) {
  return renderer.root.find((node) => node.type === "input" && node.props.id === "unas-kit-backup-" + id);
}

// Returns the changes the page asked for, as "METHOD path".
function changes(server) {
  return server.sent.map((call) => call.method + " " + call.path);
}

test("the menu holds LUN Backup after the Backup of Drive, and its address lists the tasks as the Backup page of Drive does", async () => {
  const { renderer, state, errors } = await openBackup();
  assert.deepEqual(menu(renderer), ["Dashboard", "Home", "S3", "Secrets", "BackupTasks", "[LUN Backup]", "UserMgmt", "Settings"]);
  assert.deepEqual(lines(renderer), [
    "Name LUN Destination Status Next Backup",
    "Nightly db db Sauvegarde/lun-backups Successful (" + moment("2026-12-26T02:30:05Z") + ") " + moment("2026-12-27T02:30:00Z"),
    "Web by hand web Sauvegarde/lun-backups Never Run -",
  ]);
  assert.match(pageText(renderer), /^Create Backup Task Restore from Folder Status All Successful Failed Running Never Run Clear Filters Added by unas-pro-kit, not by Ubiquiti\./);
  assert.deepEqual([...new Set(marks(renderer))].filter((mark) => mark.startsWith("pages/backup/")).sort(), ["pages/backup/BackupBrowser", "pages/backup/BackupIcon", "pages/backup/BackupPage"]);
  assert.equal(state.files["pages/backup/BackupPage"].on, true);
  assert.deepEqual(errors, []);
});

test("an alert tells each check of the kit that an update left broken, with what to do", async () => {
  const fine = await openBackup(answers({ "ext/health": ok({ state: "ok", checks: [{ id: "lio", state: "ok", detail: "loaded" }] }) }));
  assert.deepEqual(alerts(fine.renderer), []);
  const hurt = await openBackup(answers({ "ext/health": ok({ state: "broken", checks: [
    { id: "lio", state: "ok", detail: "loaded" },
    { id: "lio-tools", state: "broken", detail: "the package targetcli-fb is gone", remedy: "Install it again and run install.sh." },
    { id: "versions", state: "warning", detail: "Drive 4.8.0 was not tried with this kit" },
  ] }) }));
  assert.deepEqual(alerts(hurt.renderer), [
    "danger: unas-pro-kit, lio-tools: the package targetcli-fb is gone. Install it again and run install.sh.",
    "warning: unas-pro-kit, versions: Drive 4.8.0 was not tried with this kit.",
  ]);
});

test("an alert tells the volume that is the furthest under its reserve of free space", async () => {
  const volume = (state, freeBytes) => ({ freeBytes, totalBytes: 100 * 2 ** 30, warnPercent: 15, blockPercent: 10, state });
  const roomy = await openBackup(answers({ "ext/space": ok({ luns: volume("ok", 50 * 2 ** 30), sharedDrives: volume("ok", 50 * 2 ** 30) }) }));
  assert.deepEqual(alerts(roomy.renderer), []);
  const low = await openBackup(answers({ "ext/space": ok({ luns: volume("low", 12 * 2 ** 30) }) }));
  assert.deepEqual(alerts(low.renderer), ["warning: The volume of the LUNs is almost full: 12.0 GB free of 100.0 GB. Snapshots, backups and restores stop under 10% free. Delete snapshots, copies or files."]);
  const full = await openBackup(answers({ "ext/space": ok({ luns: volume("low", 12 * 2 ** 30), sharedDrives: volume("blocked", 9 * 2 ** 30) }) }));
  assert.deepEqual(alerts(full.renderer), ["danger: The volume of the shared drives is full: 9.0 GB free of 100.0 GB. Snapshots, backups and restores are refused under 10% free. Delete snapshots, copies or files."]);
  const blind = await openBackup(answers({ "ext/space": { status: 500, body: {} } }));
  assert.deepEqual(alerts(blind.renderer), ["warning: The free space of the volumes is not read: ext/space answers HTTP 500"]);
});

test("a NAS without a task says what a task is, and one that does not list them says why", async () => {
  const empty = await openBackup(answers({ [TASKS]: ok({ tasks: [] }) }));
  assert.match(pageText(empty.renderer), /No Backup Tasks Created A backup task copies a LUN to a folder of a shared drive/);
  const failing = await openBackup(answers({ [TASKS]: { status: 500, body: {} } }));
  assert.deepEqual(alerts(failing.renderer), ["danger: The backup tasks are not listed: ext/backup-tasks answers HTTP 500"]);
  const absent = await openBackup(answers({ [TASKS]: undefined }));
  assert.deepEqual(alerts(absent.renderer), ["danger: The backup tasks are not listed: the kit on this NAS has no backup task"]);
});

test("the search and the group Status keep the tasks that match, and Clear Filters shows them all again", async () => {
  const { renderer } = await openBackup();
  await type(one(renderer, "input", "Search the backup tasks"), "WEB");
  assert.deepEqual(lines(renderer).slice(1).map((line) => line.split(" ")[0]), ["Web"]);
  await press(radio(renderer, "status-successful"));
  assert.match(pageText(renderer), /No Backup Tasks Found No task matches the filters\./);
  await press(one(renderer, "a", "Clear Filters"));
  assert.equal(lines(renderer).length, 3);
  await press(radio(renderer, "status-never"));
  assert.deepEqual(lines(renderer).slice(1).map((line) => line.split(" ")[0]), ["Web"]);
});

test("a row opens the panel of its task: its lines, the copies of its LUN, and the run it asks for", async () => {
  const { renderer, server } = await openBackup(answers({ ["POST " + TASKS + "/" + NIGHTLY.id + "/run"]: ok(NIGHTLY) }));
  await press(tags(renderer, "tr")[1]);
  const text = drawnText(panel(renderer));
  assert.match(text, /^Nightly db LUN db Destination Sauvegarde\/lun-backups\/db Schedule Every day at 02:30 Copies Kept 7 Status Successful /);
  assert.match(text, /Run Now Edit Copies .* 50\.0 MB Restore Delete .* 51\.0 MB Restore Delete Delete Task$/);
  assert.equal(text.split("Restore").length - 1, 2, "the copy of another LUN in the folder is not shown");
  await press(within(panel(renderer), "a", "Run Now"));
  assert.deepEqual(changes(server), ["POST " + TASKS + "/" + NIGHTLY.id + "/run"]);
  assert.equal(server.sent[0].token, "token-of-the-session");
});

test("a run the NAS refuses shows its message, and a task that copies tells how far it is and can be cancelled", async () => {
  const refusing = await openBackup(answers({ ["POST " + TASKS + "/" + MANUAL.id + "/run"]: refused(409, "not enough free space in the shared drive") }));
  await press(tags(refusing.renderer, "tr")[2]);
  await press(within(panel(refusing.renderer), "a", "Run Now"));
  assert.deepEqual(alerts(refusing.renderer), ["danger: not enough free space in the shared drive"]);

  const copying = { ...MANUAL, running: { startedAt: "2026-12-26T10:00:00Z", copiedBytes: 1048576, totalBytes: 52428800 } };
  const { renderer, server } = await openBackup(answers({ [TASKS]: ok({ tasks: [NIGHTLY, copying] }), ["POST " + TASKS + "/" + MANUAL.id + "/cancel"]: ok(copying) }));
  assert.match(lines(renderer)[2], /Running \(1\.0 MB of 50\.0 MB\)/);
  await press(tags(renderer, "tr")[1]);
  assert.equal(within(panel(renderer), "a", "Run Now").props["aria-disabled"], true, "the NAS takes one copy at a time");
  await press(tags(renderer, "tr")[2]);
  await press(within(panel(renderer), "a", "Cancel Backup"));
  assert.deepEqual(changes(server), ["POST " + TASKS + "/" + MANUAL.id + "/cancel"]);
  await TestRenderer.act(async () => { renderer.unmount(); });
});

// Returns the answers of a NAS whose shared drive Sauvegarde holds the folder luns, which holds hourly.
function withFolders(changes = {}) {
  return answers({
    "ext/backup-folders?share=Sauvegarde&folder=": ok({ folders: ["lun-backups", "luns", "photos"] }),
    "ext/backup-folders?share=Sauvegarde&folder=luns": ok({ folders: ["hourly"] }),
    ...changes,
  });
}

// Returns the tree of the destination folders.
function tree(renderer) {
  return renderer.root.find((node) => node.type === "div" && node.props["aria-label"] === "Destination folders");
}

// Returns the square that opens or closes a line of the tree.
function square(renderer, name) {
  return tree(renderer).find((node) => node.type === "div" && node.props.role === "button" && node.props["aria-label"] === name);
}

test("Create Backup Task opens the screen of three columns, where only Local Backup can be chosen", async () => {
  const { renderer, errors } = await openBackup();
  await press(one(renderer, "button", "Create Backup Task"));
  assert.match(pageText(renderer), /^Create Cancel Off-Site Backup Local Backup Copy a LUN to a folder of a shared drive of this NAS, for a fast and reliable recovery\. LUN Shared Drive Schedule Protected Cloud Backup Added by unas-pro-kit, not by Ubiquiti\. Source This NAS Select LUN to Back Up db web Destination This NAS Destination Select a destination folder Select Destination Folder \+ Sauvegarde \+ Photos Select Cancel Copies to Keep/);
  assert.equal(one(renderer, "input", "Task Name").props.placeholder, "Enter Task Name");
  assert.equal(radio(renderer, "type-local").props.checked, true);
  const pale = renderer.root.findAll((node) => node.type === "div" && node.props["aria-disabled"] === true);
  assert.deepEqual(pale.map(drawnText), ["Off-Site Backup", "Protected Cloud Backup"]);
  assert.equal(pale[0].props.title, "A LUN is only copied to this NAS.");
  assert.equal(tags(renderer, "tr").length, 0, "the list is out");
  assert.ok(marks(renderer).includes("pages/backup/TaskEditor") && marks(renderer).includes("pages/backup/FolderPicker"));
  await press(renderer.root.findAll((node) => node.type === "button" && drawnText(node) === "Cancel")[0]);
  assert.equal(lines(renderer).length, 3, "Cancel shows the list again");
  assert.deepEqual(errors, []);
});

test("Create can always be pressed: it shows what is missing, then creates the task and shows the list", async () => {
  const created = { ...MANUAL, id: "cccccccccccccccc", name: "Hourly web" };
  const { renderer, server } = await openBackup(withFolders({ ["POST " + TASKS]: ok(created) }), "/new");
  const create = () => one(renderer, "button", "Create");
  assert.equal(create().props.disabled, false);
  await press(create());
  assert.deepEqual(server.sent, []);
  assert.match(pageText(renderer), /Enter a task name\. .* Select 1 LUN .* Select a destination folder Select Destination Folder Select a destination folder/);
  await type(one(renderer, "input", "Task Name"), "Hourly web");
  await press(radio(renderer, "lun-lun-2"));
  assert.doesNotMatch(pageText(renderer), /Enter a task name|Select 1 LUN/);

  assert.equal(within(tree(renderer), "button", "Select").props.disabled, true);
  await press(square(renderer, "Open Sauvegarde"));
  await press(square(renderer, "Open Sauvegarde/luns"));
  assert.match(drawnText(tree(renderer)), /^\u2212 Sauvegarde \+ lun-backups \u2212 luns \+ hourly \+ photos \+ Photos Select Cancel$/);
  await press(square(renderer, "Close Sauvegarde/luns"));
  assert.match(drawnText(tree(renderer)), /^\u2212 Sauvegarde \+ lun-backups \+ luns \+ photos \+ Photos Select Cancel$/);
  await press(square(renderer, "Open Sauvegarde/luns"));
  await press(radio(renderer, "folder-Sauvegarde/luns/hourly"));
  await press(within(tree(renderer), "button", "Select"));
  assert.match(pageText(renderer), /Destination Sauvegarde\/luns\/hourly Select Destination Folder Copies to Keep .* The copies go to Sauvegarde\/luns\/hourly\/web\.$/);

  await TestRenderer.act(async () => { renderer.root.find((node) => node.type === "input" && node.props.id === "unas-kit-backup-schedule").props.onChange(); });
  assert.deepEqual(alerts(renderer), ["info: This task will occur every day at 00:00."]);
  await press(radio(renderer, "frequency-hourly"));
  await type(field(renderer, "Minute of the Hour"), "75");
  await press(create());
  assert.deepEqual(server.sent, [], "a minute that is wrong keeps the task from being created");
  await type(field(renderer, "Minute of the Hour"), "15");
  assert.deepEqual(alerts(renderer), ["info: This task will occur every hour at minute 15."]);
  await type(field(renderer, "Copies to Keep"), "24");
  await press(create());
  assert.deepEqual(server.sent, [{
    method: "POST", path: TASKS, token: "token-of-the-session",
    body: { name: "Hourly web", lunId: "lun-2", share: "Sauvegarde", folder: "luns/hourly", keep: 24, enabled: true, frequency: "hourly", weekday: 0, hour: 0, minute: 15 },
  }]);
  assert.equal(lines(renderer).length, 3, "the list is back");
});

test("the tree takes a shared drive itself as the destination, and says why the folders of a line are not listed", async () => {
  const { renderer, server } = await openBackup(withFolders({ "ext/backup-folders?share=Photos&folder=": { status: 500, body: {} }, ["POST " + TASKS]: ok(MANUAL) }), "/new");
  await press(square(renderer, "Open Photos"));
  assert.match(drawnText(tree(renderer)), /\u2212 Photos Not listed: ext\/backup-folders\?share=Photos&folder= answers HTTP 500/);
  await press(radio(renderer, "folder-Photos"));
  await press(within(tree(renderer), "button", "Select"));
  assert.match(pageText(renderer), /Destination Photos Select Destination Folder Copies to Keep/);
  await press(one(renderer, "a", "Select Destination Folder"));
  assert.equal(radio(renderer, "folder-Photos").props.checked, true, "the tree opens on the chosen place");
  await press(within(tree(renderer), "button", "Cancel"));
  await type(one(renderer, "input", "Task Name"), "Web by hand");
  await press(radio(renderer, "lun-lun-1"));
  await press(one(renderer, "button", "Create"));
  assert.deepEqual(server.sent[0].body, { name: "Web by hand", lunId: "lun-1", share: "Photos", folder: "", keep: 7, enabled: false, frequency: "daily", weekday: 0, hour: 0, minute: 0 });
});

test("Edit opens the screen on the task, saves it whole, and shows a refusal of the NAS", async () => {
  const saved = { ...NIGHTLY, frequency: "weekly", weekday: 3 };
  const { renderer, server } = await openBackup(answers({ ["PATCH " + TASKS + "/" + NIGHTLY.id]: (body) => (body.keep === 1 ? refused(400, "the LUN is gone") : ok(saved)) }));
  await press(tags(renderer, "tr")[1]);
  await press(within(panel(renderer), "a", "Edit"));
  assert.equal(one(renderer, "input", "Task Name").props.value, "Nightly db");
  assert.equal(field(renderer, "Time").props.value, "02:30");
  assert.match(pageText(renderer), /Destination Sauvegarde\/lun-backups Select Destination Folder Copies to Keep/);
  await press(radio(renderer, "frequency-weekly"));
  await press(radio(renderer, "weekday-3"));
  await type(field(renderer, "Time"), "25:00");
  await press(one(renderer, "button", "Save"));
  assert.deepEqual(server.sent, []);
  await type(field(renderer, "Time"), "04:05");
  assert.deepEqual(alerts(renderer), ["info: This task will occur every Wednesday at 04:05."]);
  await type(field(renderer, "Copies to Keep"), "1");
  await press(one(renderer, "button", "Save"));
  assert.deepEqual(alerts(renderer)[0], "danger: the LUN is gone");
  await type(field(renderer, "Copies to Keep"), "3");
  await press(one(renderer, "button", "Save"));
  assert.deepEqual(server.sent[1].body, { name: "Nightly db", lunId: "lun-1", share: "Sauvegarde", folder: "lun-backups", keep: 3, enabled: true, frequency: "weekly", weekday: 3, hour: 4, minute: 5 });
  assert.equal(lines(renderer).length, 3, "the list is back");
  await press(tags(renderer, "tr")[1]);
  await press(within(panel(renderer), "a", "Edit"));
  await TestRenderer.act(async () => { renderer.root.find((node) => node.type === "input" && node.props.id === "unas-kit-backup-schedule").props.onChange(); });
  await press(one(renderer, "button", "Save"));
  assert.deepEqual(server.sent[2].body, { name: "Nightly db", lunId: "lun-1", share: "Sauvegarde", folder: "lun-backups", keep: 7, enabled: false, frequency: "daily", weekday: 0, hour: 2, minute: 30 });
});

test("the screen of a task says why it cannot be shown: what the NAS does not list, a task that is gone, nothing to choose from", async () => {
  const blind = await openBackup(answers({ "ext/backup-destinations": { status: 500, body: {} } }), "/new");
  assert.deepEqual(alerts(blind.renderer), ["danger: A task cannot be created: ext/backup-destinations answers HTTP 500"]);
  await press(one(blind.renderer, "a", "Back to the backup tasks"));
  assert.equal(lines(blind.renderer).length, 3);
  const old = await openBackup(answers({ luns: undefined }), "/edit/" + NIGHTLY.id);
  assert.deepEqual(alerts(old.renderer), ["danger: A task cannot be edited: the kit on this NAS does not list its LUNs, its shared drives or its backup tasks"]);
  const gone = await openBackup(answers(), "/edit/dddddddddddddddd");
  assert.match(pageText(gone.renderer), /^Edit Backup Task This address names no backup task\. Back to the backup tasks$/);
  const bare = await openBackup(answers({ luns: ok({ luns: [] }), "ext/backup-destinations": ok({ shares: [] }) }), "/new");
  assert.match(pageText(bare.renderer), /This NAS has no LUN\. Create one in iSCSI first\. .* This NAS has no shared drive\. Create one in Drive first\./);
  const other = await openBackup(answers(), "/elsewhere");
  assert.equal(lines(other.renderer).length, 3, "any other address under the page shows the list");
});

test("Restore asks the name of the new LUN, then the NAS for a LUN made of the copy", async () => {
  const { renderer, server } = await openBackup(answers({ "POST ext/backup-copies/restore": (body) => (body.name === "db" ? refused(409, "a LUN named \"db\" already exists") : ok({})) }));
  await press(tags(renderer, "tr")[1]);
  await press(panel(renderer).findAll((node) => node.type === "a" && drawnText(node) === "Restore")[1]);
  const dialog = () => renderer.root.findByType("dialog");
  assert.match(drawnText(dialog()), /^Restore as a New LUN The copy of .* becomes a new LUN, mapped to no Host Group\. db is not touched\./);
  await type(dialog().findByType("input"), "bad name");
  assert.equal(within(dialog(), "button", "Restore").props.disabled, true);
  await type(dialog().findByType("input"), "db");
  await press(within(dialog(), "button", "Restore"));
  assert.match(drawnText(dialog()), /a LUN named "db" already exists/);
  await type(dialog().findByType("input"), "db-restored");
  await press(within(dialog(), "button", "Restore"));
  assert.deepEqual(server.sent[1], {
    method: "POST", path: "ext/backup-copies/restore", token: "token-of-the-session",
    body: { share: "Sauvegarde", folder: "lun-backups", lun: "db", copy: "20261226T013000Z.img", name: "db-restored", hostGroupIds: [] },
  });
  assert.equal(renderer.root.findAllByType("dialog").length, 0);
});

test("Delete, on a copy, asks for a confirmation, then the NAS to delete the copy, and reads the copies again", async () => {
  let kept = FOUND.copies;
  const { renderer, server } = await openBackup(answers({
    [COPIES]: () => ok({ copies: kept }),
    "POST ext/backup-copies/delete": (body) => {
      if (body.copy === "20261225T013000Z.img") return refused(409, "a backup or a restore runs: delete the copy when it is over");
      kept = kept.filter((copy) => copy.copy !== body.copy);
      return ok({ deleted: body.copy });
    },
  }));
  await press(tags(renderer, "tr")[1]);
  const links = () => panel(renderer).findAll((node) => node.type === "a" && drawnText(node) === "Delete");
  const dialog = () => renderer.root.findByType("dialog");
  assert.equal(links().length, 2);
  await press(links()[0]);
  assert.match(drawnText(dialog()), /^Delete the Copy\? The copy of .* of db is deleted from the shared drive Sauvegarde\. It cannot be restored afterwards\. Cancel Delete$/);
  await press(within(dialog(), "button", "Delete"));
  assert.match(drawnText(dialog()), /a backup or a restore runs: delete the copy when it is over/);
  await press(within(dialog(), "button", "Cancel"));
  assert.equal(renderer.root.findAllByType("dialog").length, 0);
  assert.equal(links().length, 2, "a refused deletion keeps the copy");
  await press(links()[1]);
  await press(within(dialog(), "button", "Delete"));
  assert.deepEqual(server.sent[1], {
    method: "POST", path: "ext/backup-copies/delete", token: "token-of-the-session",
    body: { share: "Sauvegarde", folder: "lun-backups", lun: "db", copy: "20261226T013000Z.img" },
  });
  assert.equal(renderer.root.findAllByType("dialog").length, 0);
  assert.equal(links().length, 1, "the copies are read again");
});

test("Restore from Folder lists the copies of a chosen folder, of every LUN, and restores one as a new LUN", async () => {
  const { renderer, server } = await openBackup(withFolders({
    "ext/backup-copies?share=Sauvegarde&folder=luns": ok({ copies: [] }),
    "POST ext/backup-copies/restore": ok({}),
  }));
  await press(one(renderer, "button", "Restore from Folder"));
  assert.match(drawnText(panel(renderer)), /^Restore from Folder Choose the folder that holds the copies\. \+ Sauvegarde \+ Photos Select Cancel$/);
  await press(square(renderer, "Open Sauvegarde"));
  await press(radio(renderer, "folder-Sauvegarde/luns"));
  await press(within(tree(renderer), "button", "Select"));
  assert.match(drawnText(panel(renderer)), /^Restore from Folder Folder Sauvegarde\/luns Change Folder Copies Copies None A copy is a file <name of the LUN>\/<date>\.img in the folder, as a backup task writes it\.$/);
  await press(within(panel(renderer), "a", "Change Folder"));
  await press(square(renderer, "Open Sauvegarde"));
  await press(radio(renderer, "folder-Sauvegarde/lun-backups"));
  await press(within(tree(renderer), "button", "Select"));
  const text = drawnText(panel(renderer));
  assert.match(text, /Folder Sauvegarde\/lun-backups Change Folder Copies db, .* 50\.0 MB Restore db, .* 51\.0 MB Restore web, .* 1\.0 KB Restore$/);
  await press(panel(renderer).findAll((node) => node.type === "a" && drawnText(node) === "Restore")[2]);
  const dialog = () => renderer.root.findByType("dialog");
  assert.match(drawnText(dialog()), /^Restore as a New LUN The copy of .* of web becomes a new LUN, mapped to no Host Group\./);
  await type(dialog().findByType("input"), "web-restored");
  await press(within(dialog(), "button", "Restore"));
  assert.deepEqual(server.sent, [{
    method: "POST", path: "ext/backup-copies/restore", token: "token-of-the-session",
    body: { share: "Sauvegarde", folder: "lun-backups", lun: "web", copy: "20261224T013000Z.img", name: "web-restored", hostGroupIds: [] },
  }]);
  assert.equal(tags(renderer, "aside").filter((node) => node.props["data-side"] === "panel").length, 0, "the panel closes once the restore is asked");
});

test("Restore from Folder says why the shared drives or the copies are not listed, and Cancel closes it", async () => {
  const blind = await openBackup(answers({ "ext/backup-destinations": { status: 500, body: {} } }));
  await press(one(blind.renderer, "button", "Restore from Folder"));
  assert.deepEqual(alerts(blind.renderer), ["danger: The shared drives are not listed: ext/backup-destinations answers HTTP 500"]);
  const { renderer } = await openBackup(withFolders({ [COPIES]: { status: 500, body: {} } }));
  await press(one(renderer, "button", "Restore from Folder"));
  await press(within(tree(renderer), "button", "Cancel"));
  assert.equal(tags(renderer, "aside").filter((node) => node.props["data-side"] === "panel").length, 0);
  await press(one(renderer, "button", "Restore from Folder"));
  await press(square(renderer, "Open Sauvegarde"));
  await press(radio(renderer, "folder-Sauvegarde/lun-backups"));
  await press(within(tree(renderer), "button", "Select"));
  assert.match(drawnText(panel(renderer)), /Copies Copies Not listed: ext\/backup-copies\?share=Sauvegarde&folder=lun-backups answers HTTP 500/);
});

test("a restore tells how far it is and can be cancelled, then how it ended", async () => {
  const going = { name: "db-restored", copy: "db/20261226T013000Z.img", state: "running", error: "", startedAt: "2026-12-26T10:00:00Z", copiedBytes: 1048576, totalBytes: 52428800 };
  const { renderer, server } = await openBackup(answers({ [TASKS]: ok({ tasks: [NIGHTLY], restore: going }), "POST ext/backup-copies/restore/cancel": ok(going) }));
  assert.deepEqual(alerts(renderer), ["info: Restore of db/20261226T013000Z.img as the LUN db-restored: 1.0 MB of 50.0 MB copied."]);
  await press(one(renderer, "a", "Cancel Restore"));
  assert.deepEqual(changes(server), ["POST ext/backup-copies/restore/cancel"]);
  await TestRenderer.act(async () => { renderer.unmount(); });
  const done = await openBackup(answers({ [TASKS]: ok({ tasks: [NIGHTLY], restore: { ...going, state: "successful", at: "2026-12-26T10:01:00Z" } }) }));
  assert.deepEqual(alerts(done.renderer), ["success: Restore of db/20261226T013000Z.img as the LUN db-restored: done on " + moment("2026-12-26T10:01:00Z") + ". Map it to a Host Group in iSCSI."]);
  const failed = await openBackup(answers({ [TASKS]: ok({ tasks: [NIGHTLY], restore: { ...going, state: "failed", error: "disk gone" } }) }));
  assert.deepEqual(alerts(failed.renderer), ["danger: Restore of db/20261226T013000Z.img as the LUN db-restored: disk gone."]);
});

test("Delete Task asks for a confirmation whose button waits 5 seconds, deletes the task and keeps its copies", async () => {
  let tasks = [NIGHTLY, MANUAL];
  const { renderer, server } = await openBackup(answers({
    [TASKS]: () => ok({ tasks }),
    [COPIES]: ok({ copies: [] }),
    ["DELETE " + TASKS + "/" + MANUAL.id]: () => { tasks = [NIGHTLY]; return ok({}); },
  }));
  await press(tags(renderer, "tr")[2]);
  assert.match(drawnText(panel(renderer)), /Copies Copies None Delete Task$/);
  const button = within(panel(renderer), "button", "Delete Task");
  assert.equal(button.props["data-seconds"], 5);
  assert.equal(button.props["data-body"], "The task no longer runs. The copies it made stay in the shared drive Sauvegarde.");
  await press(button);
  assert.deepEqual(changes(server), ["DELETE " + TASKS + "/" + MANUAL.id]);
  assert.equal(lines(renderer).length, 2);
  assert.equal(tags(renderer, "aside").filter((node) => node.props["data-side"] === "panel").length, 0);
});

test("copies that are not listed say why, in the panel of the task", async () => {
  const { renderer } = await openBackup(answers({ [COPIES]: { status: 500, body: {} } }));
  await press(tags(renderer, "tr")[1]);
  assert.match(drawnText(panel(renderer)), /Copies Copies Not listed: ext\/backup-copies\?share=Sauvegarde&folder=lun-backups answers HTTP 500/);
});
