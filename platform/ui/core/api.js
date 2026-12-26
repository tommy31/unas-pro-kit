// Engine, 3 of 7: the API of the kit on the NAS, as the files of pages/ and drive/ read it.

var API = "/proxy/drive/api/v2/iscsi/";
// The states the API gives the S3 server, as the kit tells them.
var S3_STATES = { running: "running", stopped: "stopped", not_installed: "absent", not_configured: "absent", error: "unavailable" };

// UniFi OS gives the CSRF token of the session in a header of each answer, and asks for it on each change.
var csrfToken = "";

// Reads one address of the API of the kit. Null means that this NAS does not serve it: the kit is not installed.
function read(path) {
  return fetch(API + path, { credentials: "same-origin", headers: { Accept: "application/json" } }).then(function (answer) {
    csrfToken = answer.headers.get("X-Csrf-Token") || csrfToken;
    if (answer.status === 404) return null;
    if (!answer.ok) throw new Error(path + " answers HTTP " + answer.status);
    return answer.json();
  });
}

// Asks the API of the kit for one change (POST, PATCH or DELETE) and returns its answer. A refusal
// fails with the message of the API, which is written for the person who asked.
function send(method, path, body) {
  var options = { method: method, credentials: "same-origin", headers: { Accept: "application/json", "X-CSRF-Token": csrfToken } };
  if (body !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }
  return fetch(API + path, options).then(function (answer) {
    csrfToken = answer.headers.get("X-Csrf-Token") || csrfToken;
    return answer.json().then(function (data) {
      if (!answer.ok) throw new Error((data.err && data.err.msg) || path + " answers HTTP " + answer.status);
      return data;
    });
  });
}

// Returns the state of the S3 server (running, stopped, absent), and whether this NAS has the kit at all.
function readS3() {
  return read("ext/s3/status").then(function (status) {
    if (status === null) return { kit: false, s3: "absent" };
    if (!S3_STATES[status.state]) throw new Error("unknown state of the S3 server: " + status.state);
    return { kit: true, s3: S3_STATES[status.state] };
  });
}

// What the engine hands the files as "api".
var api = { read: read, send: send, s3: readS3 };
