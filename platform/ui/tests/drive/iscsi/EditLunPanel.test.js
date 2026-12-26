// Tests of drive/iscsi/EditLunPanel.js and of drive/iscsi/Controls.js: the card "Snapshots" the kit
// adds to the panel of a LUN, drawn with the controls of Drive.
// Usage: see tests/stand-ins.js.
"use strict";

const { test } = require("node:test");
const assert = require("node:assert/strict");
const { React, TestRenderer, nas, load, render, marks } = require("../../stand-ins.js");
const { ALL, runs, without, LunPanel, text, press, enabled, type, choose } = require("./stand-ins.js");

const FILE = "drive/iscsi/EditLunPanel";
const LUN = { id: "lun-1", name: "data" };
const PATH = "ext/luns/lun-1/";
const FIRST = "20261224T120000Z";
const OK = { status: 200, body: {} };
const when = (instant) => new Date(instant).toLocaleString();

// Returns a NAS that keeps the snapshots of the LUN and their schedule, and changes them as asked.
function server(answers = {}) {
  const kept = {
    snapshots: [
      { id: FIRST, createdAt: "2026-12-24T12:00:00Z", sizeBytes: 5, scheduled: false },
      { id: "20261225T020000Z-auto", createdAt: "2026-12-25T02:00:00Z", sizeBytes: 5, scheduled: true },
    ],
    schedule: { enabled: false, frequency: "daily", weekday: 0, hour: 2, minute: 0, keep: 7, lastError: "" },
  };
  const fake = nas({
    [PATH + "snapshots"]: () => ({ status: 200, body: { snapshots: kept.snapshots } }),
    [PATH + "snapshot-schedule"]: () => ({ status: 200, body: kept.schedule }),
    [PATH + "snapshot-usage"]: { status: 200, body: { snapshotBytes: 3 * 1024 * 1024, snapshots: [{ id: FIRST, heldBytes: 4096, ownBytes: 2048 }], volumeBytes: 10 * 2 ** 30, freeBytes: 5 * 2 ** 30 } },
    ["POST " + PATH + "snapshots"]: () => {
      kept.snapshots = kept.snapshots.concat([{ id: "20261225T150000Z", createdAt: "2026-12-25T15:00:00Z", sizeBytes: 5, scheduled: false }]);
      return OK;
    },
    ["DELETE " + PATH + "snapshots"]: () => { kept.snapshots = []; return OK; },
    ["DELETE " + PATH + "snapshots/" + FIRST]: () => { kept.snapshots = kept.snapshots.slice(1); return OK; },
    ["POST " + PATH + "snapshots/" + FIRST + "/restore"]: (body) => (body.name === "taken" ? { status: 409, body: { err: { msg: "LUN \"taken\" exists already" } } } : OK),
    ["PATCH " + PATH + "snapshot-schedule"]: (body) => { kept.schedule = { ...body, lastError: "" }; return { status: 200, body: kept.schedule }; },
    ...answers,
  });
  return { ...fake, kept };
}

// Gives the browser a clipboard that takes a text this way.
function clipboard(writeText) {
  Object.defineProperty(globalThis, "navigator", { configurable: true, value: { clipboard: { writeText } } });
}

// Loads the override on a Drive with its iSCSI screens, and draws the panel of the LUN.
async function panel(fake, props = {}, modules = ALL) {
  const loaded = load({ nas: fake, modules });
  return { ...loaded, drawn: await render(React.createElement(LunPanel, { lun: LUN, ...props })) };
}

test("a snapshot that Kubernetes took is told so and has no Delete: its VolumeSnapshot deletes it", async () => {
  const fake = server();
  fake.kept.snapshots = [{ id: "20261224T120000Z-k8s-snapshot-1", createdAt: "2026-12-24T12:00:00Z", sizeBytes: 5, scheduled: false, kubernetes: "snapshot-1" }];
  const { drawn } = await panel(fake);
  assert.match(text(drawn), new RegExp("Snapshot List " + when("2026-12-24T12:00:00Z").replace(/[.*+?^${}()|[\]\\]/g, "\\$&") + " \\(Kubernetes\\) = RestoreRevert Delete All"));
});

test("two cards come after the card that removes the LUN: the space and the schedule of the snapshots, then their list", async () => {
  const fake = server();
  const { state, errors, drawn } = await panel(fake);
  assert.equal(text(drawn), [
    "IDlun-1 Name = data", "Map LUN to Host Groups", "Remove LUN",
    "Snapshots Space Used = 3.0 MB (5.0 GB free on the volume) Schedule = Off Take Snapshot",
    "Snapshot List " + when("2026-12-24T12:00:00Z") + " = 2.0 KBRestoreRevertDelete " + when("2026-12-25T02:00:00Z") + " (Scheduled) = RestoreRevertDelete Delete All",
  ].join(" "));
  assert.deepEqual(fake.asked.map((address) => address.replace("/proxy/drive/api/v2/iscsi/" + PATH, "")).sort(), ["/proxy/drive/api/v2/iscsi/ext/space", "snapshot-schedule", "snapshot-usage", "snapshots"]);
  assert.deepEqual(state.files[FILE], { kind: "override", on: true, seen: 1, hits: 1, error: "" });
  assert.deepEqual(marks(drawn), [FILE, "drive/iscsi/Controls", FILE, FILE]);
  assert.deepEqual(errors, []);
  assert.equal(runs.large, 0);
});

test("the card is the card of Drive, collapsible and open, and the list is its list of properties", async () => {
  const { drawn } = await panel(server());
  const card = drawn.root.findAll((node) => node.type === "section" && node.props["data-collapsible"] === true);
  assert.equal(card.length, 3);
  for (const added of card.slice(1)) {
    assert.equal(added.props["data-open"], true);
    assert.equal(added.findByType("ul").props["data-color"], "secondary");
  }
});

test("a LUN without snapshot says so, and has nothing to delete", async () => {
  const fake = server();
  fake.kept.snapshots = [];
  const { drawn } = await panel(fake);
  assert.match(text(drawn), /Take Snapshot Snapshot List Snapshots = None$/);
  assert.doesNotMatch(text(drawn), /Delete All/);
});

test("\"Take Snapshot\" asks the API with the CSRF token of the session, then shows the list again", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Take Snapshot");
  assert.deepEqual(fake.sent, [{ method: "POST", path: PATH + "snapshots", body: undefined, token: "token-of-the-session" }]);
  assert.match(text(drawn), new RegExp(when("2026-12-25T15:00:00Z").replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
});

test("deleting a snapshot asks for a confirmation whose button waits 5 seconds", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Delete");
  assert.equal(drawn.root.findByType("dialog").props["data-seconds"], 5);
  assert.match(text(drawn), /Delete Snapshot \| The snapshot of data taken on .* is deleted\. This cannot be undone\./);
  assert.deepEqual(fake.sent, []);
  await press(drawn, "confirm:Delete");
  assert.deepEqual(fake.sent.map((asked) => asked.method + " " + asked.path), ["DELETE " + PATH + "snapshots/" + FIRST]);
  assert.doesNotMatch(text(drawn), /2\.0 KB/);
});

test("a volume under its reserve is told in the card, and a revert on a full one warns that nothing is kept", async () => {
  const space = (state, freeBytes) => ({ "ext/space": { status: 200, body: { luns: { freeBytes, totalBytes: 100 * 2 ** 30, warnPercent: 15, blockPercent: 10, state } } } });
  const low = await panel(server(space("low", 12 * 2 ** 30)));
  assert.match(text(low.drawn), /Volume Almost Full = 12\.0 GB free of 100\.0 GB: snapshots stop under 10% free/);
  await press(low.drawn, "Revert");
  assert.match(text(low.drawn), /What it holds now is kept as a new snapshot\./);
  const full = await panel(server(space("blocked", 9 * 2 ** 30)));
  assert.match(text(full.drawn), /Volume Full = 9\.0 GB free of 100\.0 GB: snapshots are refused under 10% free/);
  await press(full.drawn, "Revert");
  assert.match(text(full.drawn), /The volume is full: what the LUN holds now is NOT kept as a snapshot, and the revert cannot be undone\. Unmount/);
  const roomy = await panel(server(space("ok", 50 * 2 ** 30)));
  assert.doesNotMatch(text(roomy.drawn), /Volume (Almost )?Full/);
});

test("\"Revert\" asks for a confirmation that tells to disconnect the hosts, then gives the LUN the data of the snapshot", async () => {
  const fake = server({ ["POST " + PATH + "snapshots/" + FIRST + "/revert"]: OK });
  const { drawn } = await panel(fake);
  await press(drawn, "Revert");
  assert.equal(drawn.root.findByType("dialog").props["data-seconds"], 5);
  assert.match(text(drawn), /Revert LUN \| The data of data is replaced by the data it held on .*kept as a new snapshot\. Unmount and disconnect the LUN on every host first/);
  assert.deepEqual(fake.sent, []);
  await press(drawn, "confirm:Revert");
  assert.deepEqual(fake.sent, [{ method: "POST", path: PATH + "snapshots/" + FIRST + "/revert", body: undefined, token: "token-of-the-session" }]);
});

test("a revert the NAS refuses, as a host is connected, shows its message", async () => {
  const refused = { status: 409, body: { err: { msg: "LUN \"data\" is in use by iqn.host: unmount and disconnect it first" } } };
  const fake = server({ ["POST " + PATH + "snapshots/" + FIRST + "/revert"]: refused });
  const { drawn, errors } = await panel(fake);
  await press(drawn, "Revert");
  await press(drawn, "confirm:Revert");
  assert.match(text(drawn), /is in use by iqn\.host: unmount and disconnect it first/);
  assert.deepEqual(errors, []);
});

test("a confirmation that is cancelled asks for nothing", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Delete All");
  await press(drawn, "cancel");
  assert.deepEqual(fake.sent, []);
});

test("\"Delete All\" deletes every snapshot of the LUN", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Delete All");
  assert.match(text(drawn), /Delete All Snapshots \| The 2 snapshots of data are deleted/);
  await press(drawn, "confirm:Delete");
  assert.deepEqual(fake.sent.map((asked) => asked.method + " " + asked.path), ["DELETE " + PATH + "snapshots"]);
  assert.match(text(drawn), /Snapshots = None/);
});

test("a change the API refuses shows its message under the list", async () => {
  const fake = server({ ["POST " + PATH + "snapshots"]: { status: 507, body: { err: { msg: "not enough free space on the volume" } } } });
  const { drawn, errors } = await panel(fake);
  await press(drawn, "Take Snapshot");
  assert.match(text(drawn), /not enough free space on the volume/);
  assert.deepEqual(errors, []);
});

test("\"Restore\" opens an inline editor of Drive under the snapshot, and restores it as a new LUN", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Restore");
  assert.match(text(drawn), /Restore as a New LUNcollapse/);
  assert.equal(drawn.root.findByType("form").props["data-unas-kit"], "drive/iscsi/Controls");
  assert.equal(drawn.root.findByType("input").props.value, "data-restored");
  await type(drawn, "Name of the New LUN", "");
  assert.equal(enabled(drawn, "Save"), false);
  await type(drawn, "Name of the New LUN", "taken");
  await press(drawn, "Save");
  assert.match(text(drawn), /LUN "taken" exists already/);
  await type(drawn, "Name of the New LUN", "copy");
  await press(drawn, "Save");
  assert.deepEqual(fake.sent[1], { method: "POST", path: PATH + "snapshots/" + FIRST + "/restore", body: { name: "copy", hostGroupIds: [] }, token: "token-of-the-session" });
  assert.equal(drawn.root.findAllByType("form").length, 0);
});

test("\"Cancel\" and the header of an editor close it without a change", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Restore");
  await press(drawn, "Cancel");
  assert.equal(drawn.root.findAllByType("form").length, 0);
  await press(drawn, "Off");
  await press(drawn, "collapse");
  assert.equal(drawn.root.findAllByType("form").length, 0);
  assert.deepEqual(fake.sent, []);
});

test("the schedule is set every day, at a time on the clock of the NAS", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Off");
  assert.match(text(drawn), /Snapshot Schedule/);
  assert.equal(drawn.root.findAllByType("input").length, 0);
  await choose(drawn, "Frequency", "daily");
  await type(drawn, "Time on the Clock of the NAS (HH:MM)", "25:00");
  assert.match(text(drawn), /A time such as 02:00/);
  assert.equal(enabled(drawn, "Save"), false);
  await type(drawn, "Time on the Clock of the NAS (HH:MM)", "03:30");
  await type(drawn, "Scheduled Snapshots to Keep (1 to 100)", "0");
  assert.match(text(drawn), /A number from 1 to 100/);
  assert.equal(enabled(drawn, "Save"), false);
  await type(drawn, "Scheduled Snapshots to Keep (1 to 100)", "14");
  await press(drawn, "Save");
  assert.deepEqual(fake.sent[0].body, { enabled: true, frequency: "daily", weekday: 0, hour: 3, minute: 30, keep: 14 });
  assert.equal(fake.sent[0].method + " " + fake.sent[0].path, "PATCH " + PATH + "snapshot-schedule");
  assert.match(text(drawn), /Schedule = Every day at 03:30, keeps 14/);
});

test("the schedule is set every week on a day, or every hour at a minute", async () => {
  const fake = server();
  const { drawn } = await panel(fake);
  await press(drawn, "Off");
  await choose(drawn, "Frequency", "weekly");
  await choose(drawn, "Day", "1");
  await press(drawn, "Save");
  assert.deepEqual(fake.sent[0].body, { enabled: true, frequency: "weekly", weekday: 1, hour: 2, minute: 0, keep: 7 });
  await press(drawn, "Every Monday at 02:00, keeps 7");
  await choose(drawn, "Frequency", "hourly");
  await type(drawn, "Minute of the Hour (0 to 59)", "75");
  assert.match(text(drawn), /A minute from 0 to 59/);
  await type(drawn, "Minute of the Hour (0 to 59)", "5");
  await press(drawn, "Save");
  assert.deepEqual(fake.sent[1].body, { enabled: true, frequency: "hourly", weekday: 1, hour: 0, minute: 5, keep: 7 });
  assert.match(text(drawn), /Schedule = Every hour at minute 05, keeps 7/);
});

test("a schedule that is on tells its next snapshot and its last failure, and can be turned off", async () => {
  const fake = server();
  fake.kept.schedule = { enabled: true, frequency: "daily", weekday: 0, hour: 2, minute: 0, keep: 7, next: "2026-12-26T02:00:00Z", lastError: "not enough free space" };
  const { drawn } = await panel(fake);
  assert.match(text(drawn), /Next Snapshot = .* Last Scheduled Snapshot = not enough free space/);
  await press(drawn, "Every day at 02:00, keeps 7");
  await choose(drawn, "Frequency", "off");
  await press(drawn, "Save");
  assert.deepEqual(fake.sent[0].body, { enabled: false, frequency: "daily", weekday: 0, hour: 2, minute: 0, keep: 7 });
  assert.match(text(drawn), /Schedule = Off/);
});

test("the space is told as not measured when the NAS could not measure it", async () => {
  const slow = server({ [PATH + "snapshot-usage"]: { status: 504, body: {} } });
  const { drawn, errors } = await panel(slow);
  assert.match(text(drawn), /Space Used = Not measured/);
  assert.deepEqual(errors, []);
});

test("a LUN whose image is missing gets no card: Drive shows it without its settings", async () => {
  const fake = server();
  const { state, drawn } = await panel(fake, { missing: true });
  assert.equal(text(drawn), "Name = data Remove LUN");
  assert.deepEqual(fake.asked, []);
  assert.deepEqual({ seen: state.files[FILE].seen, hits: state.files[FILE].hits }, { seen: 1, hits: 0 });
});

test("a kit that does not keep snapshots says so in the card", async () => {
  const { drawn } = await panel(nas({ [PATH + "snapshots"]: { status: 200, body: { snapshots: [] } } }));
  assert.match(text(drawn), /Snapshots The kit on this NAS does not keep snapshots of this LUN\./);
});

test("a panel of Drive made another way switches this file off, and stays as Drive drew it", async () => {
  const { state, errors, drawn } = await panel(server(), { plain: true });
  assert.equal(text(drawn), "settings Map LUN to Host Groups Remove LUN");
  assert.equal(state.files[FILE].on, false);
  assert.match(state.files[FILE].error, /override switched off: the panel of a LUN has no card with a list of properties/);
  assert.equal(errors.length, 1);
});

test("a control Drive no longer has keeps what the kit draws out, and the rest of the panel as Drive drew it", async () => {
  const { state, drawn } = await panel(server(), {}, without(5011));
  assert.equal(text(drawn), "Name = data Map LUN to Host Groups Remove LUN");
  assert.match(state.files[FILE].error, /snapshots not drawn: expected one export for the confirmation with a countdown, found 0/);
  assert.equal(state.files[FILE].on, true);
});

test("of two source files of Drive with a frame of the same name, the one of the inline editor is taken", async () => {
  const { drawn } = await panel(server());
  await press(drawn, "Restore");
  assert.equal(drawn.root.findAllByType("form").length, 1);
  assert.equal(drawn.root.findAllByType("aside").length, 0);
});

test("the identifier of the LUN is above its name, with a button that copies it", async () => {
  const copied = [];
  clipboard((value) => { copied.push(value); return Promise.resolve(); });
  const { drawn } = await panel(server());
  const [button] = drawn.root.findAll((node) => node.type === "button" && node.props["aria-label"] === "Copy ID");
  assert.equal(button.findByType("svg").props["data-icon"], "CopyIcon");
  await TestRenderer.act(async () => { await button.props.onClick(); });
  assert.deepEqual(copied, ["lun-1"]);
  assert.equal(drawn.root.findAll((node) => node.type === "button" && node.props["aria-label"] === "ID Copied").length, 1);
  await TestRenderer.act(async () => { await new Promise((resolve) => setTimeout(resolve, 2100)); });
  assert.equal(drawn.root.findAll((node) => node.type === "button" && node.props["aria-label"] === "Copy ID").length, 1);
});

test("a browser that refuses the copy is told in the state of the controls", async () => {
  clipboard(() => Promise.reject(new Error("no permission")));
  const { state, drawn } = await panel(server());
  const [button] = drawn.root.findAll((node) => node.type === "button" && node.props["aria-label"] === "Copy ID");
  await TestRenderer.act(async () => { await button.props.onClick(); });
  assert.match(state.files["drive/iscsi/Controls"].error, /text not copied: no permission/);
});
