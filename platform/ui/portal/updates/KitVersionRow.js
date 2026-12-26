// Page of UniFi OS: Settings > Updates (/drive/settings/updates), table "Application".
// Adds a row for unas-pro-kit under the row of Drive: the release that runs on the NAS, and whether
// a newer one is published. The row is a copy of the row of Drive, so it keeps the look of the table
// whatever names UniFi OS gives its classes.
kit.portal("portal/updates/KitVersionRow", function (portal) {
  var MARK = "portal/updates/KitVersionRow";
  var RELEASES = "https://github.com/";
  // The answer of ext/kit/version: undefined until it is asked for, null while it is awaited.
  var status;

  // Returns the element that holds the text of a cell, as UniFi OS marks it.
  function textOf(cell) {
    return cell && cell.querySelector('[data-uic-component="Text"]');
  }

  // Returns the cell of a row for one column of the table.
  function cellOf(row, column) {
    return row.querySelector('td[data-column-id="' + column + '"]');
  }

  // Says what the status column shows, and where it leads when a release is to be read.
  function stateOf(answer) {
    if (answer === null || answer === undefined) return { text: "Checking…" };
    if (!answer.latest) return { text: "Unknown" };
    var link = String(answer.url || "").indexOf(RELEASES) === 0 ? answer.url : "";
    if (answer.updateAvailable) return { text: "Update Available: " + answer.latest, link: link };
    return { text: "Up to Date", link: link };
  }

  // Writes the release and its state in the row of the kit.
  function fill(row) {
    var state = stateOf(status);
    var version = textOf(cellOf(row, "currentVersion"));
    if (version) version.textContent = (status && status.installed) || "";
    var text = textOf(cellOf(row, "statusData"));
    if (!text) return;
    text.textContent = "";
    if (!state.link) {
      text.textContent = state.text;
      return;
    }
    var link = row.ownerDocument.createElement("a");
    link.href = state.link;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.textContent = state.text;
    text.appendChild(link);
  }

  // Asks the NAS for the release once, then writes it in the row if the row is still there.
  function ask(document) {
    status = null;
    portal.api.read("ext/kit/version").then(function (answer) {
      status = answer || {};
    }).catch(function (error) {
      status = {};
      portal.report("release not read", error);
    }).then(function () {
      var row = document.querySelector('tr[data-unas-kit="' + MARK + '"]');
      if (row) fill(row);
    });
  }

  // Returns a copy of the row of Drive that names the kit: no logo, no control of Drive, and no id
  // that the page would then hold twice.
  function rowLike(driveRow) {
    var row = driveRow.cloneNode(true);
    row.setAttribute("data-unas-kit", MARK);
    Array.prototype.forEach.call(row.classList, function (name) {
      if (name.indexOf("clickable") === 0) row.classList.remove(name);
    });
    Array.prototype.forEach.call(row.querySelectorAll("[id]"), function (element) { element.removeAttribute("id"); });
    ["releaseChannel", "revertOptions", "autoUpdateOn"].forEach(function (column) {
      var cell = cellOf(row, column);
      if (cell && cell.firstElementChild) cell.firstElementChild.textContent = "";
    });
    var name = cellOf(row, "id");
    var logo = name && name.querySelector("svg");
    if (logo) logo.remove();
    if (textOf(name)) textOf(name).textContent = "unas-pro-kit";
    return row;
  }

  return {
    address: "/drive/settings/updates",
    // Adds the row under the one of Drive, once. The row of Drive is found by its auto-update box.
    place: function (document) {
      var box = document.getElementById("autoUpdate-drive");
      var driveRow = box && box.closest("tr");
      if (!driveRow || !textOf(cellOf(driveRow, "id")) || !driveRow.parentNode) return false;
      if (driveRow.parentNode.querySelector('tr[data-unas-kit="' + MARK + '"]')) return false;
      var row = rowLike(driveRow);
      fill(row);
      driveRow.parentNode.appendChild(row);
      if (status === undefined) ask(document);
      return true;
    },
  };
});
