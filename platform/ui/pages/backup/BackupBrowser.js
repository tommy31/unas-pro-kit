// Piece of the backup page: the backup tasks laid out as the iSCSI screen of Drive.
// Address: /drive/lun-backups.
// Screens of Drive it follows: Backup, /drive/backup-tasks/offsite (the columns of its table, its button
// and its group "Status"), drawn with the layout of iSCSI, /drive/iscsi/luns (pages/s3/Layout.js).
// Draws: on the left the search, "Create Backup Task", the group "Status" and "Clear Filters"; beside them
// the restore in progress or the last one, and the table of the tasks: name, LUN, destination, status and
// next backup. A row opens the side panel of Drive on the task (pages/backup/TaskDetails.js). "Create
// Backup Task" and "Edit" go to the screen of a task, /drive/lun-backups/new and /drive/lun-backups/edit/<id>.
// "Restore from Folder" opens the side panel on the copies of any folder (pages/backup/FolderRestore.js).
// Above the table, an alert per check of the kit that an update left broken, and one while a volume is
// under its reserve of free space.
// Reads: GET ext/backup-tasks, again every 3 seconds while a backup or a restore runs; GET ext/space; GET ext/health.
// Writes: POST ext/backup-copies/restore/cancel.
// Used by: pages/backup/BackupPage.js.
kit.define("pages/backup/BackupBrowser", function (drive) {
  var React = drive.React;
  var create = drive.create;
  var parts = drive.use("pages/s3/DriveParts");
  var layout = drive.use("pages/s3/Layout");
  var texts = drive.use("pages/backup/BackupTexts");
  var TaskDetails = drive.use("pages/backup/TaskDetails");
  var FolderRestore = drive.use("pages/backup/FolderRestore");
  // What the side panel holds while it shows the copies of a folder, in the place of the identifier of a task.
  var FROM_FOLDER = "from a folder";
  var EVERY = 3000;
  var FILTERS = ["all", "successful", "failed", "running", "never"];
  var COLUMNS = [
    { id: "state", growthFactor: 0, renderLabel: function () { return ""; }, renderCell: function (task) { return create(layout.Centered, null, create(parts.StatusBall, { variant: texts.STATES[texts.stateOf(task)].ball })); } },
    { id: "name", growthFactor: 3, renderLabel: function () { return "Name"; }, renderCell: function (task) { return create(parts.Text, { isTruncated: true }, task.name); } },
    { id: "lun", growthFactor: 3, renderLabel: function () { return "LUN"; }, renderCell: function (task) { return create(parts.Text, { isTruncated: true }, task.lunName); } },
    { id: "destination", growthFactor: 3, renderLabel: function () { return "Destination"; }, renderCell: function (task) { return create(parts.Text, { isTruncated: true }, texts.place(task)); } },
    { id: "status", growthFactor: 4, renderLabel: function () { return "Status"; }, renderCell: function (task) { return texts.status(task); } },
    { id: "next", growthFactor: 2, renderLabel: function () { return "Next Backup"; }, renderCell: function (task) { return task.next ? texts.moment(task.next) : "-"; } },
  ];

  // Reads the tasks. A NAS whose kit has no backup task answers nothing.
  function readTasks() {
    return drive.api.read("ext/backup-tasks").then(function (answer) {
      if (answer === null) throw new Error("the kit on this NAS has no backup task");
      return answer;
    });
  }

  // Writes the restore in progress, or how the last one ended, as an alert: { restore, onCancel() }.
  function RestoreNotice(props) {
    var restore = props.restore;
    var what = "Restore of " + restore.copy + " as the LUN " + restore.name;
    if (restore.state === "running") {
      return create(layout.Row, null,
        create(parts.Alert, { type: "info", text: what + ": " + texts.size(restore.copiedBytes) + " of " + texts.size(restore.totalBytes) + " copied." }),
        create(parts.Link, { fontSize: "medium", onClick: props.onCancel }, "Cancel Restore"));
    }
    if (restore.state === "successful") return create(parts.Alert, { type: "success", text: what + ": done on " + texts.moment(restore.at) + ". Map it to a Host Group in iSCSI." });
    return create(parts.Alert, { type: restore.state === "failed" ? "danger" : "warning", text: what + ": " + restore.error + "." });
  }

  // Draws the page.
  return function BackupBrowser() {
    var listed = drive.useLoad(readTasks, "");
    var space = drive.useLoad(function () { return drive.api.read("ext/space"); }, "");
    var health = drive.useLoad(function () { return drive.api.read("ext/health"); }, "");
    var navigate = parts.useNavigate();
    var search = React.useState("");
    var filter = React.useState("all");
    // The identifier of the task whose side panel is in, FROM_FOLDER for the copies of a folder, or nothing.
    var panel = React.useState("");
    var failed = React.useState("");
    var tasks = (listed.value && listed.value.tasks) || [];
    var restore = listed.value ? listed.value.restore : null;
    var busy = tasks.some(function (task) { return Boolean(task.running); }) || Boolean(restore && restore.state === "running");
    React.useEffect(function () {
      if (!busy) return undefined;
      var timer = setInterval(listed.again, EVERY);
      return function () { clearInterval(timer); };
    }, [busy]);
    var wanted = search[0].trim().toLowerCase();
    var shown = tasks.filter(function (task) {
      return (filter[0] === "all" || texts.stateOf(task) === filter[0]) && (task.name + " " + task.lunName).toLowerCase().indexOf(wanted) !== -1;
    });
    var open = tasks.filter(function (task) { return task.id === panel[0]; })[0] || null;

    // Shows the page again as the NAS has it after a change, and forgets the last refusal.
    function refresh() {
      failed[1]("");
      listed.again();
      space.again();
    }
    // Slides the open panel out.
    function close() {
      panel[1]("");
    }
    // Goes to the screen that creates a task.
    function createTask() {
      navigate(texts.HOME + "/new");
    }
    // Clears the search and the filter.
    function clear() {
      search[1]("");
      filter[1]("all");
    }
    // Keeps the message of a change the NAS refused.
    function fail(error) {
      failed[1](error.message);
    }

    var content = create(parts.Loading, null);
    if (listed.failed) content = create(parts.Alert, { type: "danger", text: "The backup tasks are not listed: " + listed.failed });
    else if (listed.value && !tasks.length) {
      content = create(layout.Notice, { title: "No Backup Tasks Created" },
        create(parts.Text, { variant: "body-primary" }, "A backup task copies a LUN to a folder of a shared drive, by hand or on a schedule. ",
          create(parts.Link, { onClick: createTask }, "Create a backup task"), " to keep a copy outside the volume of the LUNs."));
    } else if (listed.value && !shown.length) {
      content = create(layout.Notice, { title: "No Backup Tasks Found" },
        create(parts.Text, { variant: "body-primary" }, "No task matches the filters. ", create(parts.Link, { onClick: clear }, "Clear the filters"), "."));
    } else if (listed.value) {
      content = create(parts.Table, {
        idField: "id", disableColumnFilters: true, selectedIds: open ? [open.id] : [], columns: COLUMNS, items: shown,
        onRowClick: function (task) { panel[1](task.id); },
      });
    }

    var left = [
      create("div", { key: "search" }, create(parts.Search, { "aria-label": "Search the backup tasks", placeholder: "Search", value: search[0], onChange: search[1] })),
      create(parts.Button, { key: "create", variant: "secondary", Icon: parts.icons.add, onClick: createTask }, "Create Backup Task"),
      create(parts.Button, { key: "restore", variant: "tertiary", onClick: function () { panel[1](FROM_FOLDER); } }, "Restore from Folder"),
      create(layout.Groups, { key: "groups" }, create(layout.Group, { header: "Status" }, FILTERS.map(function (id) {
        return create(layout.Choice, { key: id, id: "unas-kit-backup-status-" + id, checked: filter[0] === id, onClick: function () { filter[1](id); } },
          id === "all" ? null : create(parts.StatusBall, { variant: texts.STATES[id].ball }),
          create(parts.Text, { size: "medium", isTruncated: true }, id === "all" ? "All" : texts.STATES[id].name));
      }))),
      create(layout.Padded, { key: "clear" }, create(parts.Link, { isDisabled: !search[0] && filter[0] === "all", fontSize: "medium", onClick: clear }, "Clear Filters")),
      create(layout.Origin, { key: "origin" }, create(parts.Text, { variant: "body-secondary" }, "Added by unas-pro-kit, not by Ubiquiti.")),
    ];

    var full = space.failed ? { type: "warning", text: "The free space of the volumes is not read: " + space.failed } : texts.spaceAlert(space.value);
    var side = open ? create(TaskDetails, {
      key: open.id, task: open, busy: busy, onChanged: refresh, onFailed: fail,
      onEdit: function () { navigate(texts.HOME + "/edit/" + open.id); },
      onDeleted: function () { close(); refresh(); },
    }) : null;
    if (panel[0] === FROM_FOLDER) side = create(FolderRestore, { busy: busy, onClose: close, onRestored: function () { close(); refresh(); } });
    return create(layout.Layout, { file: drive.id, left: left, right: [
      create(parts.SidePanel, { key: "panel", in: Boolean(side), onClose: close, header: open ? open.name : "Restore from Folder" }, side),
      create(React.Fragment, { key: "health" }, texts.healthAlerts(health.value).map(function (alert, index) {
        return create(parts.Alert, { key: index, type: alert.type, text: alert.text });
      })),
      full ? create(parts.Alert, { key: "space", type: full.type, text: full.text }) : null,
      failed[0] ? create(parts.Alert, { key: "failed", type: "danger", text: failed[0] }) : null,
      restore ? create(RestoreNotice, {
        key: "restore", restore: restore,
        onCancel: function () { drive.api.send("POST", "ext/backup-copies/restore/cancel").then(refresh, fail); },
      }) : null,
      create(React.Fragment, { key: "content" }, content),
    ] });
  };
});
