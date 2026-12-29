# Drive interface override

How the kit changes the web interface of UniFi Drive: what it does, how to change it, what to watch.

## What it does

Drive is a React application. The kit does not edit its page: it changes what Drive hands to React before React draws it. What the kit adds is made of the components of Drive itself, so it follows the look of Drive and its theme.

1. nginx appends one script, `unas-kit-override.js`, to the main script of Drive when it serves it. No file of Ubiquiti is changed.
2. The script takes React from the module list of Drive (webpack), and wraps the functions that create elements.
3. Each file of the kit names one place of one screen (`applies`) and what it changes there (`change`), or draws a page Drive does not have.
4. A file that fails is switched off alone: Drive draws that place as it ships it.

| Screen of Drive | File | Adds |
|---|---|---|
| Menu | `platform/ui/drive/layout/SideNav.js` | one entry per page of the kit |
| Any address the kit owns | `platform/ui/drive/layout/RootLayout.js` | the page of the kit in place of the page of Drive |
| Dashboard, card "File Services" | `platform/ui/drive/dashboard/FileServices.js` | the lines S3 and iSCSI |
| Dashboard, storage pool card | `platform/ui/drive/dashboard/StorageInfo.js` | the line "iSCSI Hosts" |
| Dashboard, column of cards | `platform/ui/drive/dashboard/Dashboard.js` | the cards "iSCSI Throughput" and "LUNs & Snapshots" |
| iSCSI, panel of a LUN | `platform/ui/drive/iscsi/EditLunPanel.js` | the identifier to copy, the snapshots (restore, revert, delete) and their schedule |
| iSCSI, dialog "Remove LUN" | `platform/ui/drive/iscsi/RemoveLunDialog.js` | a warning about the snapshots |
| iSCSI, editor of a Host Group | `platform/ui/drive/iscsi/HostGroupEditor.js` | CHAP |
| `/drive/s3` | `platform/ui/pages/s3/` | the S3 page |
| `/drive/lun-backups` | `platform/ui/pages/backup/` | the page of the backup tasks of the LUNs |
| `/drive/lun-backups/new`, `/drive/lun-backups/edit/<id>` | `platform/ui/pages/backup/TaskEditor.js` | the screen that creates or edits a backup task |

## How to change it

The sources are in `platform/ui/`:

| Path | Content |
|---|---|
| `core/` | the engine: it finds React in Drive, wraps it, and gives each file its tools |
| `drive/<screen>/<File>.js` | one place of one screen of Drive. The path follows the source file of Drive it changes |
| `pages/<page>/` | a page Drive does not have, and the pieces it is made of |
| `build.js` | assembles everything into one checked script |
| `tests/` | one test file per source file, at the same path |

**Find the file.** Every element the kit adds carries `data-unas-kit="<path of its file>"`. In the console of the browser:

```js
console.table(unasProKit.files)   // one line per file: on, seen, hits, error
unasProKit.inspect()              // then click an element: the source files of Drive behind it, and the file to write
```

**Change one place of a screen.** A file registers itself once, under its own path:

```js
// Screen of Drive, source file of Drive, place, what it adds: say it here.
kit.override("drive/iscsi/RemoveLunDialog", function (drive) {
  return {
    // Tells whether this element of Drive is the place.
    applies: function (type, props) { return Boolean(props && props.onConfirm); },
    // Returns what changes: { props } and/or { children }.
    change: function (props, children) { return { children: children }; },
  };
});
```

`kit.page` registers a page with its address and its menu entry; `kit.define` registers a piece other files use. `kit.portal` registers a change to a page that UniFi OS draws itself, as its Updates page: the file returns `{ address, place(document) }` and works on the document, because the React of the portal is not the one of Drive (`platform/ui/core/portal.js`). The files of `portal/` are tested with jsdom, against the markup of the real page. `platform/ui/core/kit.js` and `toolsFor` in `platform/ui/core/react.js` describe what a file receives.

**Build, test, deploy.** From the root of the repository:

```bash
# Tests, with the real React 18
docker run --rm -v "$PWD/platform/ui:/src:ro" node:22-alpine sh -c 'mkdir /deps && cd /deps && npm install --silent --no-audit --no-fund react@18.3.1 react-test-renderer@18.3.1 jsdom@24.1.3 && NODE_PATH=/deps/node_modules node --test "/src/tests/**/*.test.js"'

# Build: writes out/ui/unas-kit-override.js and its mark
docker run --rm -v "$PWD:/repo" node:22-alpine node /repo/platform/ui/build.js

# Copy to the NAS, then install the script in nginx
./deploy.sh "$NAS"
ssh "$NAS" 'systemctl restart unas-kit-nginx && cat /run/unas-kit-nginx.state'
```

Expected: `extension active` with the name of the main script of Drive. Then reload Drive: the browser keeps no copy of that script.

**After an update of Drive.** Open Drive and read `console.table(unasProKit.files)`. A file with `on: false` gives its cause in `error`: Drive renamed or moved what the file looks for. Correct that file, build, deploy.

## Warnings and recommendations

- The override runs in the UniFi OS session of whoever opens Drive, with their rights. Review a change to `platform/ui/` as a change to a privileged program.
- Never deploy a script that `build.js` did not write. `nginx-apply.sh` refuses a script whose mark does not match: a script cut short would keep Drive itself from loading.
- It relies on internals of Drive that Ubiquiti does not document: its webpack list, React 18, and the names of its components. An update of Drive can remove any of them. The file concerned is then off, and Drive is intact.
- Drive reports errors to Ubiquiti (Sentry), with the message of the error, the address of the page and of each call, and the `id`, `class`, `title`, `name` and `aria-label` of clicked elements. Keep private data out of all of these.
- Take a component from Drive rather than writing a look by hand, and catch nothing silently: an error must reach `unasProKit.files`.
- Supported: Drive 4.7.13 and 4.7.16.
