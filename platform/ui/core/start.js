// Engine, 7 of 7: the start. It ends the script: every file of pages/ and drive/ has registered itself by now.

// Installs the override and keeps the cause of a failure: Drive then starts as Ubiquiti wrote it.
function start() {
  state.waiting = false;
  try {
    install();
  } catch (error) {
    report(state, "override not installed", error);
  }
  try {
    watchPortal();
  } catch (error) {
    report(state, "pages of UniFi OS not watched", error);
  }
}

try {
  whenDriveRuns(start);
} catch (error) {
  report(state, "override not installed", error);
}
