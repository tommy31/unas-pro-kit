// Screen of Drive: the panel of a LUN, on the right of the LUN list (/drive/iscsi/luns/<id>).
// Source file of Drive: EditLunPanel (class "EditLunPanel__Wrapper").
// Places: the first card, above the name of the LUN; and the cards of the panel, after the last
// one, which removes the LUN.
// Adds: a line "ID" with the identifier of the LUN, which stays when the LUN is renamed, and a button
// that copies it; and two cards, made of the card and of the list of properties of the panel itself:
// "Snapshots", the space the snapshots take, their schedule (edited in an inline editor of Drive) and
// "Take Snapshot"; below it "Snapshot List", the snapshots of the LUN (restore as a new LUN, revert
// the LUN to the snapshot, delete) and "Delete All".
// Reads and writes: the snapshots, their schedule and their space, through the API of the kit; and
// the reserve of free space of the volume (GET ext/space), told in the card "Snapshots" once reached.
kit.override("drive/iscsi/EditLunPanel", function (drive) {
  var React = drive.React;
  var create = drive.create;
  var controls = drive.use("drive/iscsi/Controls");
  // The name Drive gives the frame of the panel: it comes from its source file and stays in production.
  var WRAPPER = "EditLunPanel__Wrapper";
  var FREQUENCIES = [
    { id: "off", label: "Off" }, { id: "hourly", label: "Every Hour" },
    { id: "daily", label: "Every Day" }, { id: "weekly", label: "Every Week" },
  ];
  var WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
  var UNITS = ["B", "KB", "MB", "GB", "TB", "PB"];

  // Returns a number on two digits.
  function two(number) {
    return (number < 10 ? "0" : "") + number;
  }

  // Returns an instant the API gives, as the browser of the person writes dates.
  function dateText(instant) {
    return new Date(instant).toLocaleString();
  }

  // Returns a size in bytes with the largest unit that keeps it above one.
  function sizeText(bytes) {
    var unit = 0;
    while (bytes >= 1024 && unit < UNITS.length - 1) {
      bytes /= 1024;
      unit++;
    }
    return (unit === 0 ? String(bytes) : bytes.toFixed(1)) + " " + UNITS[unit];
  }

  // Returns a schedule in a few words.
  function scheduleText(schedule) {
    if (!schedule.enabled) return "Off";
    var keeps = ", keeps " + schedule.keep;
    if (schedule.frequency === "hourly") return "Every hour at minute " + two(schedule.minute) + keeps;
    var at = " at " + two(schedule.hour) + ":" + two(schedule.minute);
    if (schedule.frequency === "daily") return "Every day" + at + keeps;
    return "Every " + WEEKDAYS[schedule.weekday] + at + keeps;
  }

  // Reads the snapshots of a LUN and their schedule.
  function readSnapshots(path) {
    return Promise.all([drive.api.read(path + "snapshots"), drive.api.read(path + "snapshot-schedule")]).then(function (answers) {
      if (answers[0] === null || answers[1] === null) throw new Error("The kit on this NAS does not keep snapshots of this LUN.");
      return { snapshots: answers[0].snapshots, schedule: answers[1] };
    });
  }

  // Draws the editor that restores a snapshot as a new LUN: the original is never touched.
  // Properties: path (of the snapshot in the API), name (proposed for the new LUN), onClose, onDone.
  function Restore(props) {
    var ui = controls.parts();
    var name = React.useState(props.name);
    var change = controls.useChange(props.onDone);
    return create(controls.Editor, {
      title: "Restore as a New LUN",
      blocked: !name[0] || change.busy,
      failed: change.failed,
      onClose: props.onClose,
      onSave: function () {
        change.run(function () { return drive.api.send("POST", props.path + "/restore", { name: name[0], hostGroupIds: [] }); });
      },
    }, create(ui.Input, {
      full: true, variant: "secondary", label: "Name of the New LUN", value: name[0],
      onChange: function (event) { name[1](event.target.value || ""); },
    }));
  }

  // Draws the editor of the schedule: how often, when on the clock of the NAS, and how many
  // scheduled snapshots are kept. Properties: path (of the LUN in the API), schedule, onClose, onDone.
  function Schedule(props) {
    var ui = controls.parts();
    var now = props.schedule;
    var frequency = React.useState(now.enabled ? now.frequency : "off");
    var weekday = React.useState(String(now.weekday));
    var time = React.useState(two(now.hour) + ":" + two(now.minute));
    var minute = React.useState(String(now.minute));
    var keep = React.useState(String(now.keep));
    var change = controls.useChange(props.onDone);
    var hourly = frequency[0] === "hourly";
    var on = frequency[0] !== "off";
    var at = hourly ? /^()([0-5]?\d)$/.exec(minute[0]) : /^([01]\d|2[0-3]):([0-5]\d)$/.exec(time[0]);
    var kept = /^\d{1,3}$/.test(keep[0]) ? Number(keep[0]) : 0;
    var keepRefused = kept < 1 || kept > 100;
    // Returns a text field of the editor.
    function field(label, state, invalid) {
      return create(ui.Input, {
        full: true, variant: "secondary", label: label, value: state[0], invalid: invalid,
        onChange: function (event) { state[1](event.target.value || ""); },
      });
    }
    // Asks the API for the schedule as the editor shows it.
    function save() {
      var asked = { enabled: false, frequency: now.frequency, weekday: now.weekday, hour: now.hour, minute: now.minute, keep: now.keep };
      if (on) asked = { enabled: true, frequency: frequency[0], weekday: Number(weekday[0]), hour: Number(at[1]), minute: Number(at[2]), keep: kept };
      change.run(function () { return drive.api.send("PATCH", props.path + "snapshot-schedule", asked); });
    }
    return create(controls.Editor, {
      title: "Snapshot Schedule",
      blocked: change.busy || (on && (!at || keepRefused)),
      failed: change.failed,
      onClose: props.onClose,
      onSave: save,
    },
    create(controls.Choice, { label: "Frequency", value: frequency[0], options: FREQUENCIES, onChange: frequency[1] }),
    frequency[0] === "weekly" ? create(controls.Choice, {
      label: "Day", value: weekday[0], onChange: weekday[1],
      options: WEEKDAYS.map(function (day, index) { return { id: String(index), label: day }; }),
    }) : null,
    hourly ? field("Minute of the Hour (0 to 59)", minute, at ? "" : "A minute from 0 to 59") : null,
    on && !hourly ? field("Time on the Clock of the NAS (HH:MM)", time, at ? "" : "A time such as 02:00") : null,
    on ? field("Scheduled Snapshots to Keep (1 to 100)", keep, keepRefused ? "A number from 1 to 100" : "") : null);
  }

  // Draws the card "Snapshots" of one LUN. Properties: lun (id and name), Card and List (the card
  // and the list of properties Drive draws the panel with).
  function Snapshots(props) {
    var ui = controls.parts();
    var path = "ext/luns/" + props.lun.id + "/";
    var loaded = drive.useLoad(function () { return readSnapshots(path); }, props.lun.id);
    var space = drive.useLoad(function () { return drive.api.read(path + "snapshot-usage"); }, props.lun.id);
    // The volume of the LUNs against its reserve of free space: nothing on a NAS whose kit has none.
    var reserve = drive.useLoad(function () { return drive.api.read("ext/space"); }, props.lun.id);
    var volume = reserve.value ? reserve.value.luns : null;
    var blocked = Boolean(volume) && volume.state === "blocked";
    // What is open under a line: "" for nothing, "schedule", or the id of the snapshot to restore.
    var opened = React.useState("");
    // Shows the panel again as the NAS has it after a change.
    function refresh() {
      opened[1]("");
      loaded.again();
      space.again();
      reserve.again();
    }
    var change = controls.useChange(refresh);
    // Returns the card with this header and the rest inside.
    function card(header) {
      var inside = Array.prototype.slice.call(arguments, 1);
      return create("div", { key: header, "data-unas-kit": drive.id },
        create.apply(null, [props.Card, { header: header, isCollapsible: true, defaultIsOpen: true }].concat(inside)));
    }
    // Returns a button that asks for a confirmation whose own button waits 5 seconds, then sends
    // the change. Properties of ask: text (of the button), confirm (of the button of the
    // confirmation), title, body, method, address.
    function confirmed(ask) {
      return create(ui.Countdown, {
        buttonText: ask.text, buttonColor: "danger", countSeconds: 5, title: ask.title, body: ask.body, confirmText: ask.confirm,
        isDisabledConfirm: change.busy,
        onConfirm: function () { return change.run(function () { return drive.api.send(ask.method, ask.address); }); },
        onCancel: function () {},
      });
    }
    // Returns the button that deletes what is at this address.
    function removal(text, title, body, address) {
      return confirmed({ text: text, confirm: "Delete", title: title, body: body, method: "DELETE", address: address });
    }
    // Returns the button that gives the LUN the data of a snapshot again. The NAS refuses while a
    // host is connected, and keeps what the LUN held as a new snapshot, except on a volume under
    // its reserve, where it keeps nothing.
    function revert(day, address) {
      return confirmed({
        text: "Revert", confirm: "Revert", title: "Revert LUN", method: "POST", address: address + "/revert",
        body: "The data of " + props.lun.name + " is replaced by the data it held on " + day + ". " +
          (blocked ? "The volume is full: what the LUN holds now is NOT kept as a snapshot, and the revert cannot be undone. " : "What it holds now is kept as a new snapshot. ") +
          "Unmount and disconnect the LUN on every host first, and keep it so until the revert is done.",
      });
    }
    if (loaded.failed) return card("Snapshots", create(ui.Text, { variant: "body-secondary" }, loaded.failed));
    if (!loaded.value) return null;
    var snapshots = loaded.value.snapshots;
    var schedule = loaded.value.schedule;
    var own = {};
    if (space.value) space.value.snapshots.forEach(function (measured) { own[measured.id] = measured.ownBytes; });
    var close = function () { opened[1](""); };

    var taken = snapshots.map(function (snapshot) {
      var day = dateText(snapshot.createdAt);
      return {
        label: day + (snapshot.scheduled ? " (Scheduled)" : snapshot.beforeStop ? " (Before a Stop of the NAS)" : snapshot.kubernetes ? " (Kubernetes)" : ""),
        value: create(ui.Row, { gap: "8px" },
          own[snapshot.id] === undefined ? null : create(ui.Text, { variant: "body-secondary" }, sizeText(own[snapshot.id])),
          create(ui.Link, { isDisabled: change.busy, onClick: function () { opened[1](snapshot.id); } }, "Restore"),
          revert(day, path + "snapshots/" + snapshot.id),
          // A snapshot that a cluster took is deleted there, with its VolumeSnapshot.
          snapshot.kubernetes ? null : removal("Delete", "Delete Snapshot", "The snapshot of " + props.lun.name + " taken on " + day + " is deleted. This cannot be undone.", path + "snapshots/" + snapshot.id)),
        extraContent: opened[0] === snapshot.id ? create(Restore, {
          path: path + "snapshots/" + snapshot.id, name: props.lun.name + "-restored", onClose: close, onDone: refresh,
        }) : null,
      };
    });
    if (snapshots.length === 0) taken.push({ label: "Snapshots", value: "None" });
    var properties = [{
      label: "Space Used",
      value: space.failed ? "Not measured" : space.value ? sizeText(space.value.snapshotBytes) + " (" + sizeText(space.value.freeBytes) + " free on the volume)" : "Measuring",
    }];
    properties.push({
      label: "Schedule",
      value: create(ui.Link, { isDisabled: change.busy, onClick: function () { opened[1]("schedule"); } }, scheduleText(schedule)),
      extraContent: opened[0] === "schedule" ? create(Schedule, { path: path, schedule: schedule, onClose: close, onDone: refresh }) : null,
    });
    if (schedule.enabled && schedule.next) properties.push({ label: "Next Snapshot", value: dateText(schedule.next) });
    if (schedule.lastError) properties.push({ label: "Last Scheduled Snapshot", value: schedule.lastError });
    if (volume && volume.state !== "ok") {
      properties.push({
        label: blocked ? "Volume Full" : "Volume Almost Full",
        value: sizeText(volume.freeBytes) + " free of " + sizeText(volume.totalBytes) + ": snapshots " + (blocked ? "are refused" : "stop") + " under " + volume.blockPercent + "% free",
      });
    }

    // Two cards: the settings, then below them the list of the snapshots taken.
    return create(React.Fragment, null, card("Snapshots",
      create(props.List, { valueColor: "secondary", properties: properties }),
      change.failed ? create(ui.Text, { variant: "body-secondary" }, change.failed) : null,
      create(ui.Row, { gap: "8px", withMarginTop: true },
        create(ui.Link, {
          isDisabled: change.busy,
          onClick: function () { change.run(function () { return drive.api.send("POST", path + "snapshots"); }); },
        }, "Take Snapshot"))), card("Snapshot List",
      create(props.List, { valueColor: "secondary", properties: taken }),
      snapshots.length === 0 ? null : create(ui.Row, { gap: "8px", withMarginTop: true }, removal("Delete All", "Delete All Snapshots",
          "The " + snapshots.length + " snapshots of " + props.lun.name + " are deleted. This cannot be undone.", path + "snapshots"))));
  }

  // Draws the line "ID": the identifier of a LUN and the button that copies it. The line takes the
  // whole width of the card, so that the identifier, which is read and copied whole, stays on one
  // line: the list of properties of Drive gives a value half of that width. Properties: id.
  function Identifier(props) {
    var ui = controls.parts();
    return create(ui.Row, { withSpaceBetween: true, gap: "8px", "data-unas-kit": drive.id, style: { whiteSpace: "nowrap" } },
      create(ui.Text, { variant: "body-primary" }, "ID"),
      create(ui.Row, { gap: "4px" },
        create(ui.Text, { variant: "body-secondary" }, props.id),
        create(controls.Copy, { text: props.id, what: "ID" })));
  }

  // Returns a card of the panel with the line "ID" above what it holds.
  function withIdentifier(card, id) {
    var line = drive.fence("ID not drawn", create(Identifier, { id: id }), "unas-kit-id");
    return React.cloneElement.apply(null, [card, undefined, line].concat(drive.listOf(card.props.children)));
  }

  // Returns the elements Drive describes under this one, a few levels down.
  function elementsIn(node, depth, into) {
    drive.listOf(node).forEach(function (child) {
      if (!child || typeof child !== "object" || !child.props) return;
      into.push(child);
      if (depth > 0) elementsIn(child.props.children, depth - 1, into);
    });
    return into;
  }

  // Tells whether an element is the list of properties of a card.
  function isList(element) {
    return Array.isArray(element.props.properties);
  }

  // Returns the cards of the panel with the line "ID" in the first one and the card "Snapshots"
  // after the last one, or null for a
  // LUN Drive shows without its settings (its image is missing): there is nothing to snapshot.
  function extend(children) {
    var cards = drive.listOf(children);
    var holder = elementsIn(cards, 3, []).filter(function (element) { return element.props.lun && typeof element.props.lun.id === "string"; })[0];
    if (!holder) return null;
    var first = cards.filter(function (card) { return card && card.props && elementsIn(card.props.children, 0, []).some(isList); })[0];
    if (!first) throw new Error("the panel of a LUN has no card with a list of properties");
    var list = elementsIn(first.props.children, 0, []).filter(isList)[0];
    var next = cards.slice();
    next[cards.indexOf(first)] = withIdentifier(first, holder.props.lun.id);
    next.push(drive.fence("snapshots not drawn", create(Snapshots, {
      lun: { id: holder.props.lun.id, name: holder.props.lun.name }, Card: first.type, List: list.type,
    }), "unas-kit-snapshots"));
    return next;
  }

  return {
    applies: function (type) { return type.displayName === WRAPPER; },
    change: function (props, children) {
      var next = extend(children);
      return next ? { children: next } : null;
    },
  };
});
