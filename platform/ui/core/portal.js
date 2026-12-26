// Engine, 5 of 7: the pages of UniFi OS. The portal of UniFi OS draws some pages itself, with a React
// of its own that the override of Drive never meets: its Updates page is one. The script of Drive is
// loaded there all the same, so a file of portal/ changes such a page through the document.
// Such a file returns { address, place(document) }: place is called each time the page at that
// address changes, adds what is missing, and tells whether it added something.

// How long the engine waits after a change of the page before it looks again: a page that is being
// drawn changes many times in a row.
var PORTAL_DELAY_MS = 100;

// Calls the files of portal/ whose page is open. A file that fails is switched off, alone.
function placeInPortal(portal) {
  portal.forEach(function (file) {
    if (!file.state.on || window.location.pathname !== file.made.address) return;
    try {
      file.state.seen++;
      if (file.made.place(document)) file.state.hits++;
    } catch (error) {
      file.state.on = false;
      report(file.state, "switched off", error, file.id);
    }
  });
}

// Watches the page for the files of portal/ that could be prepared. A browser without a document
// to watch, as the tests of the other files have, is left alone.
function watchPortal() {
  var portal = files.filter(function (file) { return file.kind === "portal" && file.state.on; });
  if (!portal.length || typeof MutationObserver === "undefined" || typeof document === "undefined") return;
  var waiting = false;
  var look = function () {
    waiting = false;
    placeInPortal(portal);
  };
  new MutationObserver(function () {
    if (waiting) return;
    waiting = true;
    setTimeout(look, PORTAL_DELAY_MS);
  }).observe(document.documentElement, { childList: true, subtree: true });
  look();
}
