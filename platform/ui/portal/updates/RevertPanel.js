// Page of UniFi OS: Settings > Updates (/drive/settings/updates).
// The panel "Revert Options" of the row of unas-pro-kit: the release that runs, the release before it,
// and the way back from one to the other. It is laid out like the panel UniFi OS opens for its own
// applications, with the parts that mean something for the kit: it has no channel to choose, no
// automatic update, and it is not stopped nor removed from here.
// UniFi OS draws that page with a React of its own, which the kit never meets: the panel is built in
// the document, and takes its colours from the page, so it follows the light and the dark theme.
kit.define("portal/updates/RevertPanel", function () {
  var MARK = "portal/updates/RevertPanel";
  var WIDTH = 400;
  // The blue of the buttons of UniFi OS.
  var BLUE = "#006fff";

  // Returns an element with these styles and this text.
  function make(document, tag, styles, text) {
    var element = document.createElement(tag);
    Object.keys(styles || {}).forEach(function (name) { element.style[name] = styles[name]; });
    if (text !== undefined) element.textContent = text;
    return element;
  }

  // Returns a button of the panel: the one that acts is blue, the other is plain.
  function buttonOf(document, text, main, act) {
    var button = make(document, "button", {
      font: "inherit", cursor: "pointer", padding: "6px 10px", borderRadius: "4px", border: "0",
      background: main ? BLUE : "transparent", color: main ? "#fff" : "inherit",
    }, text);
    button.type = "button";
    button.addEventListener("click", act);
    return button;
  }

  // Returns one release with its label above it, and a link to its notes when it has some.
  function releaseOf(document, label, release) {
    var box = make(document, "div", { textAlign: "center" });
    box.appendChild(make(document, "div", { fontSize: "12px", opacity: "0.65" }, label));
    var line = make(document, "div", { marginTop: "4px" });
    line.appendChild(make(document, "span", {}, release.numbers));
    if (release.notes) {
      var notes = make(document, "a", { marginLeft: "6px", color: BLUE, fontSize: "12px" }, "Notes");
      notes.href = release.notes;
      notes.target = "_blank";
      notes.rel = "noopener noreferrer";
      notes.title = "Release notes of " + release.numbers;
      line.appendChild(notes);
    }
    box.appendChild(line);
    return box;
  }

  // Returns a card of the panel, lighter or darker than the panel as the theme asks.
  function cardOf(document) {
    return make(document, "div", { margin: "0 0 12px", padding: "16px 20px", borderRadius: "8px", background: "rgba(128, 128, 128, 0.1)" });
  }

  // Returns where the panel starts from the top: under the bar of UniFi OS, which the table is under too.
  function topOf(document) {
    var table = document.querySelector("table");
    var top = table && table.getBoundingClientRect ? table.getBoundingClientRect().top - 32 : 0;
    return Math.max(0, Math.round(top || 0)) + "px";
  }

  // Returns the colours of the page, read where UniFi OS wrote them.
  function coloursOf(document) {
    var view = document.defaultView;
    var body = document.getElementById("portal-body") || document.body;
    var text = document.querySelector('[data-uic-component="Text"]') || body;
    var background = view.getComputedStyle(body).backgroundColor;
    // A page that paints its background elsewhere gives none here: the panel must not be see-through.
    if (!background || background === "transparent" || background === "rgba(0, 0, 0, 0)") background = "#fff";
    return { background: background, color: view.getComputedStyle(text).color || "#000" };
  }

  // Opens the panel, in place of one that would be open. "panel" is { name, current, target, act }:
  // current and target are { numbers, notes }, and act starts the way back. It returns { tell, close }:
  // tell(run) writes how far the way back is, as ext/kit/update tells it.
  function open(document, panel) {
    var before = document.querySelector('[data-unas-kit="' + MARK + '"]');
    if (before) before.remove();
    var colours = coloursOf(document);
    var root = make(document, "aside", {
      position: "fixed", top: topOf(document), right: "0", bottom: "0", width: WIDTH + "px", maxWidth: "100vw", boxSizing: "border-box",
      padding: "16px", overflowY: "auto", zIndex: "1000", background: colours.background, color: colours.color,
      boxShadow: "-8px 0 24px rgba(0, 0, 0, 0.12)", fontSize: "14px",
    });
    root.setAttribute("data-unas-kit", MARK);
    root.setAttribute("role", "dialog");
    root.setAttribute("aria-label", panel.name + ": Revert Options");

    var close = function () {
      document.removeEventListener("keydown", onKey);
      root.remove();
    };
    var onKey = function (event) { if (event.key === "Escape") close(); };
    document.addEventListener("keydown", onKey);

    var header = make(document, "div", { display: "flex", alignItems: "center", justifyContent: "center", position: "relative", margin: "4px 0 20px", fontWeight: "600" });
    header.appendChild(make(document, "span", {}, panel.name));
    var cross = buttonOf(document, "\u2715", false, close);
    cross.setAttribute("aria-label", "Close");
    cross.style.position = "absolute";
    cross.style.right = "0";
    header.appendChild(cross);
    root.appendChild(header);

    var version = cardOf(document);
    version.appendChild(make(document, "span", {}, "Version " + panel.current.numbers));
    root.appendChild(version);

    var way = cardOf(document);
    var releases = make(document, "div", { display: "flex", alignItems: "center", justifyContent: "space-between" });
    releases.appendChild(releaseOf(document, "Current Version:", panel.current));
    releases.appendChild(make(document, "span", { opacity: "0.65" }, "\u2192"));
    releases.appendChild(releaseOf(document, "Revert to:", panel.target));
    way.appendChild(releases);
    var actions = make(document, "div", { display: "flex", gap: "8px", marginTop: "16px" });
    var revert = buttonOf(document, "Revert Now", true, function () { panel.act(); });
    actions.appendChild(revert);
    actions.appendChild(buttonOf(document, "Cancel", false, close));
    way.appendChild(actions);
    var told = make(document, "div", { marginTop: "12px", fontSize: "12px" });
    told.setAttribute("role", "status");
    way.appendChild(told);
    way.appendChild(make(document, "div", { marginTop: "12px", fontSize: "12px", opacity: "0.65" },
      "The NAS downloads the release " + panel.target.numbers + " and verifies its signature before it installs it. " +
      "The iSCSI targets keep serving. The pages of the kit stop answering for a few seconds."));
    root.appendChild(way);

    document.body.appendChild(root);
    cross.focus();

    // Writes how far the way back is: its step while it runs, a way to load the page again once it
    // is done, and why it failed with a way to ask again.
    function tell(run) {
      var state = run && run.state;
      revert.disabled = state === "running";
      revert.style.opacity = state === "running" ? "0.5" : "1";
      revert.textContent = state === "done" ? "Reload" : "Revert Now";
      told.textContent = state === "running" ? "Reverting\u2026" + (run.step ? " " + run.step : "") :
        state === "done" ? "Reverted to " + panel.target.numbers + ". Reload the page to run it." :
        state === "failed" ? "The way back failed: " + run.error : "";
      if (state === "done") panel.act = function () { document.defaultView.location.reload(); };
    }

    return { tell: tell, close: close };
  }

  return { open: open };
});
