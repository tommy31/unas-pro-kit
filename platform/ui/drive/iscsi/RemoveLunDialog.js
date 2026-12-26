// Screen of Drive: the panel of a LUN (/drive/iscsi/luns/<id>), the dialog its button "Remove LUN" opens.
// Source file of Drive: EditLunPanel (the dialog whose title is "iscsi.editLunPanel.removeLun.dialog.title").
// Place: the text of the dialog, after what Drive says.
// Adds: a warning that the snapshots of the LUN and their schedule are removed with it. The kit
// removes them when Drive removes the LUN (DELETE /luns/<id>, server/lun.go).
// Drawn with: the alert of Drive, as Drive warns in this dialog about a LUN that is in use.
kit.override("drive/iscsi/RemoveLunDialog", function (drive) {
  var React = drive.React;
  var create = drive.create;
  // The text Drive gives the title of the dialog: an identifier of its translations.
  var TITLE = "iscsi.editLunPanel.removeLun.dialog.title";
  var WARNING = "The snapshots of this LUN and their schedule are removed with it. A removed snapshot cannot be restored.";
  var alert = null;

  // Returns the alert of Drive: { type, text }. Drive loads it before it draws this dialog.
  function Alert() {
    if (!alert) alert = drive.exportBeside("the alert of Drive", '"alert-global"');
    return alert;
  }

  return {
    applies: function (type, props) {
      return Boolean(props && props.body && props.onConfirm && props.title && props.title.props && props.title.props.id === TITLE);
    },
    change: function (props) {
      var warning = create("div", { key: "unas-kit-snapshots", "data-unas-kit": drive.id }, create(Alert(), { type: "warning", text: WARNING }));
      return { props: Object.assign({}, props, { body: create(React.Fragment, null, props.body, warning) }) };
    },
  };
});
