// Page of UniFi OS: Settings > Updates (/drive/settings/updates), table "Application".
// Adds a row for unas-pro-kit under the row of Drive: the release that runs on the NAS, and whether
// a newer one is published. The row is a copy of the row of Drive, so it keeps the look of the table
// whatever names UniFi OS gives its classes, and it reads like the rows of UniFi OS: a logo, a plain
// status, a channel, and a version made of three numbers.
kit.portal("portal/updates/KitVersionRow", function (portal) {
  var MARK = "portal/updates/KitVersionRow";
  var RELEASES = "https://github.com/";
  var SVG = "http://www.w3.org/2000/svg";
  // The releases of the kit have one channel: the signed releases of its repository.
  var CHANNEL = "Official";
  // The logo of the kit, drawn in a square of 256 like the logos of UniFi OS: a box with a plus.
  var LOGO = "M48 32h160a16 16 0 0 1 16 16v160a16 16 0 0 1-16 16H48a16 16 0 0 1-16-16V48a16 16 0 0 1 16-16zm68 52v32H84v24h32v32h24v-32h32v-24h-32V84z";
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

  // Returns a release the way UniFi OS writes its versions, three numbers: "v0.3.0-3-gfc1d1e6", which
  // a build made after a release carries, does not fit the column. A build with no release keeps its name.
  function numbersOf(release) {
    var found = /^v?([0-9]+\.[0-9]+\.[0-9]+)/.exec(String(release || ""));
    return found ? found[1] : String(release || "");
  }

  // Says what the status column shows, and where it leads when a newer release is to be read.
  function stateOf(answer) {
    if (answer === null || answer === undefined) return { text: "Checking…" };
    if (!answer.latest) return { text: "Unknown" };
    if (!answer.updateAvailable) return { text: "Up to Date" };
    var link = String(answer.url || "").indexOf(RELEASES) === 0 ? answer.url : "";
    return { text: "Update Available: " + numbersOf(answer.latest), link: link };
  }

  // Writes the release and its state in the row of the kit.
  function fill(row) {
    var state = stateOf(status);
    var version = textOf(cellOf(row, "currentVersion"));
    var installed = (status && status.installed) || "";
    if (version) {
      version.textContent = numbersOf(installed);
      // The whole name of the build stays one pointer away.
      if (installed) version.setAttribute("title", installed);
    }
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

  // Draws the logo of the kit in the place of the logo of Drive, which gives it its size.
  function drawLogo(logo) {
    while (logo.firstChild) logo.removeChild(logo.firstChild);
    logo.setAttribute("viewBox", "0 0 256 256");
    var path = logo.ownerDocument.createElementNS(SVG, "path");
    path.setAttribute("d", LOGO);
    path.setAttribute("fill", "currentColor");
    path.setAttribute("fill-rule", "evenodd");
    logo.appendChild(path);
  }

  // Returns a copy of the row of Drive that names the kit: its logo, no control of Drive, and no id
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
    if (logo) drawLogo(logo);
    if (textOf(name)) textOf(name).textContent = "unas-pro-kit";
    // The channel is written as the other texts of the row: the kit has no list to choose from.
    var channel = cellOf(row, "releaseChannel");
    if (channel && channel.firstElementChild && textOf(name)) {
      var label = textOf(name).cloneNode(false);
      label.textContent = CHANNEL;
      channel.firstElementChild.appendChild(label);
    }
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
