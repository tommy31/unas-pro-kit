// Page of UniFi OS: Settings > Updates (/drive/settings/updates), table "Application".
// Adds a row for unas-pro-kit under the row of Drive: the release that runs on the NAS, and whether
// a newer one is published. The row is a copy of the row of Drive, so it keeps the look of the table
// whatever names UniFi OS gives its classes, and it reads like the rows of UniFi OS: a logo, a plain
// status, a channel, and a version made of three numbers.
// When a newer release is published, the status offers to install it: the NAS verifies its signature
// before it installs anything, and the row tells how far the update is.
// When an update replaced a release, the row offers "Revert Options", in the column UniFi OS has for
// it: a panel that goes back to that release, which the NAS downloads and verifies as an update.
// With no update to offer, the status tells when UniFi OS or Drive was not tried with the kit.
kit.portal("portal/updates/KitVersionRow", function (portal) {
  var MARK = "portal/updates/KitVersionRow";
  var RELEASES = "https://github.com/";
  // Where the notes of a release of the kit are.
  var NOTES = "https://github.com/tommy31/unas-pro-kit/releases/tag/";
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
  // The release the kit can go back to, as ext/kit/update tells it: empty when there is none.
  var revertTo = "";
  // The panel "Revert Options" while it is open.
  var panel = null;
  // The check "versions" of ext/health when it is not ok: UniFi OS or Drive was not tried with the kit.
  var untried;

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
  function stateOf(answer, run, check) {
    if (run && run.state === "running" && run.revert) return { text: "Reverting…", title: "Going back to " + numbersOf(run.version) + (run.step ? ": " + run.step : "") };
    if (run && run.state === "running") return { text: "Updating…", title: "Updating to " + numbersOf(run.version) + (run.step ? ": " + run.step : "") };
    if (run && run.state === "done") return { action: "Reload", act: reload, title: (run.revert ? "Reverted to " : "Updated to ") + numbersOf(run.version) + ": reload the page to run it" };
    if (answer === null || answer === undefined) return { text: "Checking…" };
    if (check && !answer.updateAvailable) return { text: "Untested", title: check.detail + "." + (check.remedy ? " " + check.remedy : "") };
    if (!answer.latest) return { text: "Unknown" };
    if (!answer.updateAvailable) return { text: "Up to Date" };
    if (run && run.state === "failed" && !run.revert) return { action: "Retry Update", act: install, title: "The update failed: " + run.error };
    return { action: "Update to " + numbersOf(answer.latest), act: install, title: "Install the release " + numbersOf(answer.latest) + " of unas-pro-kit" };
  }

  // Returns a link of the status column that makes the row do something. What it does gets the
  // link itself too: a question is asked under the link that was clicked.
  function linkOf(document, text, target) {
    var link = document.createElement("a");
    link.textContent = text;
    link.href = "#";
    link.setAttribute("role", "button");
    link.addEventListener("click", function (event) {
      event.preventDefault();
      target(document, link);
    });
    return link;
  }

  // Writes the release and its state in the row of the kit.
  function fill(row) {
    var document = row.ownerDocument;
    var state = stateOf(status, update, untried);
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
    fillRevert(row);
    if (panel) panel.tell(update && update.revert ? update : null);
  }

  // Writes "Revert Options" in its column when the kit has a release to go back to and nothing runs.
  function fillRevert(row) {
    var cell = cellOf(row, "revertOptions");
    var inner = cell && cell.firstElementChild;
    if (!inner) return;
    inner.textContent = "";
    if (!revertTo || (update && update.state === "running")) return;
    var link = linkOf(row.ownerDocument, "Revert Options", openRevert);
    link.setAttribute("title", "Go back to the release " + numbersOf(revertTo) + " of unas-pro-kit");
    inner.appendChild(link);
  }

  // Opens the panel of the way back, with the release that runs and the one before it.
  function openRevert(document) {
    var installed = (status && status.installed) || "";
    var target = revertTo;
    var current = { numbers: numbersOf(installed), notes: /^v[0-9]+\.[0-9]+\.[0-9]+$/.test(installed) ? NOTES + installed : "" };
    panel = portal.use("portal/updates/RevertPanel").open(document, {
      name: "unas-pro-kit", current: current, target: { numbers: numbersOf(target), notes: NOTES + target },
      act: function () { revert(document, target); },
    });
  }

  // Asks the NAS to go back to the release before. The NAS finds that release itself, and refuses
  // when it is not the one the panel named.
  function revert(document, version) {
    update = { version: version, state: "running", revert: true };
    refresh(document);
    portal.api.send("POST", "ext/kit/revert", { version: version }).then(function (answer) {
      update = answer;
      askedAt = Date.parse(answer.at) || 0;
      follow(document);
    }).catch(function (error) {
      update = { version: version, state: "failed", error: error.message, revert: true };
    }).then(function () {
      refresh(document);
    });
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

  // Asks the person, under the link, whether to install the latest release: what the update does,
  // and where its notes are.
  function install(document, link) {
    var version = status && status.latest;
    if (!version) return;
    portal.use("portal/updates/UpdatePrompt").open(document, link, {
      title: "Update unas-pro-kit to " + numbersOf(version),
      text: "The NAS verifies the signature of the release before it installs it. The iSCSI targets keep serving. " +
        "The pages of the kit stop answering for a few seconds.",
      notes: String(status.url || "").indexOf(RELEASES) === 0 ? status.url : "",
      proceed: function () { installNow(document, version); },
    });
  }

  // Asks the NAS to install the latest release, once the person agreed. The NAS refuses any other
  // release, and one whose signature it cannot verify.
  function installNow(document, version) {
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

  // Asks the NAS whether its UniFi OS and its Drive were tried with the kit. A NAS whose kit has no
  // check does not answer: the row then tells nothing about it.
  function askVersions(document) {
    portal.api.read("ext/health").then(function (answer) {
      untried = ((answer && answer.checks) || []).filter(function (check) { return check.id === "versions" && check.state !== "ok"; })[0];
      refresh(document);
    }).catch(function () {});
  }

  // Asks the NAS for the release, and for an update that would be in progress, then writes them in
  // the row if the row is still there.
  function ask(document) {
    if (status === undefined) status = null;
    askVersions(document);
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
      revertTo = (answer && answer.revertTo) || "";
      if (answer && answer.state === "running" && !following) {
        update = answer;
        follow(document);
      }
      refresh(document);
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
    // When Drive has an update, its status is a button and not a text: the row of the kit gets a
    // text of its own, so it never shows the update of Drive.
    var state = cellOf(row, "statusData");
    var model = textOf(state) || textOf(name);
    if (state && state.firstElementChild && model) {
      state.firstElementChild.textContent = "";
      state.firstElementChild.appendChild(model.cloneNode(false));
    }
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
