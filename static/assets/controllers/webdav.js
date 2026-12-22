import { request } from "../requests/http.js?v=14";
import { $, dateLabel, status, toast } from "../views/shared.js?v=14";

const panel = $("#dav-panel");
const folderForm = $("#dav-folder-form");
const passwordForm = $("#dav-password-form");
const scope = $("#dav-scope");
const directory = $("#dav-directory");
const result = $("#dav-result");
const secret = $("#dav-secret");
const listStatus = $("#dav-list-status");
const paths = new Map();

async function copy(target) {
  const text = target === secret ? target.value : target.textContent;
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    toast("Copied to clipboard.");
  } catch {
    if (target === secret) target.select();
    else {
      const range = document.createRange();
      range.selectNodeContents(target);
      window.getSelection().removeAllRanges();
      window.getSelection().addRange(range);
    }
    toast("Clipboard unavailable. Copy the selected text manually.");
  }
}

if ("commandForElement" in HTMLButtonElement.prototype) {
  panel.addEventListener("command", event => {
    if (event.command === "--copy") copy(event.target);
  }, true);
} else {
  for (const button of panel.querySelectorAll("[commandfor]")) {
    button.addEventListener("click", () => copy(document.getElementById(button.getAttribute("commandfor"))));
  }
}

function showScope() {
  const full = scope.value === "all";
  directory.disabled = full;
  $("#dav-picker").hidden = full;
  $("#dav-access-help").textContent = full
    ? "This app can read, change and delete every file in your account."
    : "The app can read, change and delete files inside this folder only.";
}
scope.addEventListener("change", showScope);

function hideSecret() {
  secret.value = "";
  result.hidden = true;
  passwordForm.hidden = false;
}
window.addEventListener("pagehide", hideSecret);
$("#dav-dismiss").addEventListener("click", () => {
  hideSecret();
  $("#dav-label").focus();
});

function credentialRow(item) {
  const row = document.createElement("li");
  row.className = "dav-line";
  const detail = document.createElement("div");
  const name = document.createElement("strong");
  const access = document.createElement("span");
  const created = document.createElement("span");
  name.textContent = item.label;
  access.textContent = item.scopeEntryId == null ? "All files" : paths.get(item.scopeEntryId) ?? `Folder #${item.scopeEntryId}`;
  created.textContent = "Created " + dateLabel(item.created);
  detail.append(name, access, created);
  const revoke = document.createElement("button");
  revoke.type = "button";
  revoke.className = "button button-ghost danger";
  revoke.textContent = "Revoke";
  revoke.setAttribute("aria-label", "Revoke " + item.label);
  revoke.addEventListener("click", async () => {
    if (!confirm(`Revoke “${item.label}”? Apps using this password will lose access. Your files will stay in place.`)) return;
    revoke.disabled = true;
    try {
      await request(passwordForm.action + "/" + item.id, { method: "DELETE" });
      if (result.dataset.id === String(item.id)) hideSecret();
      row.remove();
      status(listStatus, "App password revoked.");
    } catch (error) {
      status(listStatus, error.message, true);
      revoke.disabled = false;
    }
  });
  row.append(detail, revoke);
  return row;
}

async function loadPasswords() {
  try {
    const items = await (await request(passwordForm.action)).json();
    $("#dav-list").replaceChildren(...items.map(credentialRow));
    status(listStatus, items.length ? "" : "No app passwords yet.");
  } catch (error) {
    status(listStatus, "Could not load app passwords. " + error.message, true);
  }
}

async function loadSettings(selected) {
  const settings = await (await request("/api/users/me/webdav")).json();
  if (!settings.enabled) {
    panel.hidden = true;
    status($("#dav-state"), "WebDAV is turned off on this server. Ask the administrator to enable it.");
    return;
  }
  $("#dav-url").textContent = new URL(settings.prefix, location.origin).href;
  paths.clear();
  const options = [new Option("Choose a folder", "")];
  if (settings.manualSelection && selected) settings.directories.push(selected);
  for (const { id, path } of settings.directories) {
    paths.set(id, path);
    if (path.split("/").length - 1 <= settings.maxFolderDepth) options.push(new Option(path, id));
  }
  directory.replaceChildren(...options);
  if (selected) {
    scope.value = "folder";
    directory.value = String(selected.id);
  }
  showScope();
  status($("#dav-state"), settings.manualSelection ? "Too many folders to list. Enter a new or existing path under New sync folder to select it." : "");
  panel.hidden = false;
  await loadPasswords();
}

for (const form of [folderForm, passwordForm]) {
  form.addEventListener("submit", async event => {
    event.preventDefault();
    const output = $(".status", form);
    const folder = form === folderForm;
    const data = folder ? { path: $("#dav-path").value } : { label: $("#dav-label").value };
    if (!folder && scope.value !== "all") data.scopeEntryId = Number(directory.value);
    for (const button of panel.querySelectorAll('[type="submit"]')) button.disabled = true;
    status(output, "Saving…");
    try {
      const response = await request(form.action, {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(data)
      });
      const item = await response.json();
      form.reset();
      if (folder) {
        await loadSettings(item);
        status(output, item.path + " is ready and selected below.");
      } else {
        showScope();
        status(output);
        passwordForm.hidden = true;
        result.dataset.id = item.id;
        secret.value = item.password;
        result.hidden = false;
        secret.focus();
        secret.select();
        await loadPasswords();
      }
    } catch (error) {
      status(output, error.message, true);
    } finally {
      for (const button of panel.querySelectorAll('[type="submit"]')) button.disabled = false;
    }
  });
}

loadSettings().catch(error => {
  const message = error.message === "HTTPS required" ? "Open GoCloud over HTTPS to manage WebDAV." : error.message;
  status($("#dav-state"), message, true);
});
