// Page of UniFi OS: Settings > Updates (/drive/settings/updates).
// The question the row of unas-pro-kit asks before an update: a dark bubble under the link that was
// clicked, with a title, what the update does, a link to the notes of the release, "Cancel" and
// "Proceed". It is laid out like the bubble UniFi OS opens before it updates itself.
// UniFi OS draws that page with a React of its own, which the kit never meets: the bubble is built in
// the document.
kit.define("portal/updates/UpdatePrompt", function () {
  var MARK = "portal/updates/UpdatePrompt";
  var WIDTH = 360;
  // The colours of the bubbles of UniFi OS, which are dark in the light theme too, and its blue.
  var DARK = "#282828";
  var LIGHT = "#f4f5f6";
  var BLUE = "#006fff";
  var LINK = "#4797ff";
  // The gap between the link and the bubble, where the tip of the bubble is.
  var GAP = 10;

  // Returns an element with these styles and this text.
  function make(document, tag, styles, text) {
    var element = document.createElement(tag);
    Object.keys(styles || {}).forEach(function (name) { element.style[name] = styles[name]; });
    if (text !== undefined) element.textContent = text;
    return element;
  }

  // Returns a button of the bubble: the one that goes on is blue, the others are plain.
  function buttonOf(document, text, main, act) {
    var button = make(document, "button", {
      font: "inherit", cursor: "pointer", padding: "8px 12px", borderRadius: "4px", border: "0",
      background: main ? BLUE : "transparent", color: main ? "#fff" : LIGHT,
    }, text);
    button.type = "button";
    button.addEventListener("click", act);
    return button;
  }

  // Returns where the bubble goes: under the link, its tip under the middle of the link, and never
  // out of the window on the left or on the right.
  function placeOf(document, anchor) {
    var at = anchor.getBoundingClientRect ? anchor.getBoundingClientRect() : { left: 0, bottom: 0, width: 0 };
    var wide = document.defaultView.innerWidth || WIDTH;
    var middle = at.left + at.width / 2;
    var left = Math.max(8, Math.min(middle - WIDTH / 4, wide - WIDTH - 8));
    return { left: left, top: at.bottom + GAP, tip: Math.max(12, Math.min(middle - left, WIDTH - 12)) };
  }

  // Opens the bubble under an element, in place of one that would be open. "prompt" is
  // { title, text, notes, proceed }: notes is the address of the notes of the release, or nothing,
  // and proceed is called when the person goes on. The bubble closes on "Cancel", on its cross, on
  // Escape and on a click outside of it. It returns { close }.
  function open(document, anchor, prompt) {
    var before = document.querySelector('[data-unas-kit="' + MARK + '"]');
    if (before) before.remove();
    var place = placeOf(document, anchor);
    var root = make(document, "div", {
      position: "fixed", left: place.left + "px", top: place.top + "px", width: WIDTH + "px", maxWidth: "calc(100vw - 16px)", boxSizing: "border-box",
      padding: "16px", borderRadius: "8px", zIndex: "1001", background: DARK, color: LIGHT, fontSize: "14px", lineHeight: "20px",
      boxShadow: "0 8px 24px rgba(0, 0, 0, 0.3)",
    });
    root.setAttribute("data-unas-kit", MARK);
    root.setAttribute("role", "dialog");
    root.setAttribute("aria-label", prompt.title);

    var close = function () {
      document.removeEventListener("keydown", onKey);
      document.removeEventListener("mousedown", onOutside);
      root.remove();
    };
    var onKey = function (event) { if (event.key === "Escape") close(); };
    var onOutside = function (event) { if (!root.contains(event.target)) close(); };
    document.addEventListener("keydown", onKey);
    document.addEventListener("mousedown", onOutside);

    root.appendChild(make(document, "div", {
      position: "absolute", top: "-6px", left: place.tip - 6 + "px", width: "12px", height: "12px", background: DARK, transform: "rotate(45deg)",
    }));
    var header = make(document, "div", { display: "flex", alignItems: "flex-start", justifyContent: "space-between", gap: "8px", marginBottom: "8px" });
    header.appendChild(make(document, "div", { fontWeight: "600" }, prompt.title));
    var cross = buttonOf(document, "\u2715", false, close);
    cross.setAttribute("aria-label", "Close");
    cross.style.padding = "0 4px";
    header.appendChild(cross);
    root.appendChild(header);

    var body = make(document, "div", {}, prompt.text + " ");
    if (prompt.notes) {
      var notes = make(document, "a", { color: LINK, textDecoration: "none" }, "Release Notes");
      notes.href = prompt.notes;
      notes.target = "_blank";
      notes.rel = "noopener noreferrer";
      body.appendChild(notes);
    }
    root.appendChild(body);

    var actions = make(document, "div", { display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "16px" });
    actions.appendChild(buttonOf(document, "Cancel", false, close));
    var proceed = buttonOf(document, "Proceed", true, function () {
      close();
      prompt.proceed();
    });
    actions.appendChild(proceed);
    root.appendChild(actions);

    document.body.appendChild(root);
    proceed.focus();
    return { close: close };
  }

  return { open: open };
});
