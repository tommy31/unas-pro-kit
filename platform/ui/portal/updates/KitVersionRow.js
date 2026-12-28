// Page of UniFi OS: Settings > Updates (/drive/settings/updates), table "Application".
// Adds a row for unas-pro-kit under the row of Drive: the release that runs on the NAS, and whether
// a newer one is published. The row is a copy of the row of Drive, so it keeps the look of the table
// whatever names UniFi OS gives its classes, and it reads like the rows of UniFi OS: a logo, a plain
// status, a channel, and a version made of three numbers.
// When a newer release is published, the status offers to install it: the NAS verifies its signature
// before it installs anything, and the row tells how far the update is.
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
  // The update the row follows, as ext/kit/update tells it: undefined when there is none.
  var update;
  // When that update was asked. An answer told before is the end of an update before it.
  var askedAt = 0;
  // How often the row asks how far the update is, and for how long: an update stops itself before.
  var POLL_MS = 2000;
  var POLL_LIMIT_MS = 20 * 60 * 1000;
  var following = false;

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

  // Says what the status column shows: a text, or what the person can do, and a title that tells
  // the rest. The column is as narrow as "Up to Date" needs: a longer status is cut, and what is
  // cut cannot be clicked. So the status is one short text or one short link, never both.
  function stateOf(answer, run) {
    if (run && run.state === "running") return { text: "Updating…", title: "Updating to " + numbersOf(run.version) + (run.step ? ": " + run.step : "") };
    if (run && run.state === "done") return { action: "Reload", act: reload, title: "Updated to " + numbersOf(run.version) + ": reload the page to run it" };
    if (answer === null || answer === undefined) return { text: "Checking…" };
    if (!answer.latest) return { text: "Unknown" };
    if (!answer.updateAvailable) return { text: "Up to Date" };
    if (run && run.state === "failed") return { action: "Retry Update", act: install, title: "The update failed: " + run.error };
    return { action: "Update to " + numbersOf(answer.latest), act: install, title: "Install the release " + numbersOf(answer.latest) + " of unas-pro-kit" };
  }

  // Returns a link of the status column that makes the row do something.
  function linkOf(document, text, target) {
    var link = document.createElement("a");
    link.textContent = text;
    link.href = "#";
    link.setAttribute("role", "button");
    link.addEventListener("click", function (event) {
      event.preventDefault();
      target(document);
    });
    return link;
  }

  // Writes the release and its state in the row of the kit.
  function fill(row) {
    var document = row.ownerDocument;
    var state = stateOf(status, update);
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
    // What the short status leaves out is one pointer away: the release, the step, why an update failed.
    if (state.title) text.setAttribute("title", state.title);
    else text.removeAttribute("title");
    text.appendChild(state.act ? linkOf(document, state.action, state.act) : document.createTextNode(state.text));
  }

  // Writes the row again, if the page still has it.
  function refresh(document) {
    var row = document.querySelector('tr[data-unas-kit="' + MARK + '"]');
    if (row) fill(row);
  }

  // Loads the page again: after an update, the browser still runs the script of the release before.
  function reload() {
    window.location.reload();
  }

  // Asks the NAS how far the update is until it ends. The service of the kit restarts during an
  // update: a call that fails then is asked again.
  function follow(document) {
    if (following) return;
    following = true;
    var until = Date.now() + POLL_LIMIT_MS;
    var look = function () {
      portal.api.read("ext/kit/update").then(function (answer) {
        if (answer && answer.state && (answer.state === "running" || Date.parse(answer.at) >= askedAt)) update = answer;
      }).catch(function () {}).then(function () {
        if (update && update.state === "running" && Date.now() < until) {
          refresh(document);
          setTimeout(look, POLL_MS);
          return;
        }
        following = false;
        // The release that runs changed, or did not: the row reads it again.
        ask(document);
      });
    };
    setTimeout(look, POLL_MS);
  }

  // Asks the NAS to install the latest release, once the person agreed. The NAS refuses any other
  // release, and one whose signature it cannot verify.
  function install(document) {
    var version = status && status.latest;
    if (!version) return;
    var notes = String(status.url || "").indexOf(RELEASES) === 0 ? "\n\nRelease notes: " + status.url : "";
    var question = "Install unas-pro-kit " + numbersOf(version) + "?\n\nThe NAS verifies the signature of the release first. " +
      "The iSCSI targets keep serving. The pages of the kit stop answering for a few seconds." + notes;
    if (!window.confirm(question)) return;
    update = { version: version, state: "running" };
    refresh(document);
    portal.api.send("POST", "ext/kit/update", { version: version }).then(function (answer) {
      update = answer;
      askedAt = Date.parse(answer.at) || 0;
      follow(document);
    }).catch(function (error) {
      update = { version: version, state: "failed", error: error.message };
    }).then(function () {
      refresh(document);
    });
  }

  // Asks the NAS for the release, and for an update that would be in progress, then writes them in
  // the row if the row is still there.
  function ask(document) {
    if (status === undefined) status = null;
    portal.api.read("ext/kit/version").then(function (answer) {
      status = answer || {};
    }).catch(function (error) {
      status = {};
      portal.report("release not read", error);
    }).then(function () {
      refresh(document);
      // A NAS whose kit cannot update itself does not answer: the row then offers nothing more.
      return portal.api.read("ext/kit/update");
    }).then(function (answer) {
      if (!answer || answer.state !== "running" || following) return;
      update = answer;
      refresh(document);
      follow(document);
    }).catch(function () {});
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
