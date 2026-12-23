"use strict";

const byId = (id) => document.getElementById(id);
let token = location.hash.slice(1);
try {
  if (/^[a-f0-9]{64}$/.test(token)) {
    sessionStorage.setItem("crocgui-session", token);
    history.replaceState(null, "", location.pathname);
  } else {
    token = sessionStorage.getItem("crocgui-session") || "";
  }
} catch {}

const state = {
  data: null, peer: null, volume: null, path: [], selected: new Map(),
  browser: null, browseSerial: 0, accessPeer: null, reviewed: null, native: false,
  browsePlatform: "", browseNotice: "", sort: "name", descending: false, volumeDescending: false,
  browseProfile: null, browseQuery: "", showHidden: false,
};
let findTimer;
let activePreview;
const volumeOrder = new Intl.Collator(undefined, {numeric: true, sensitivity: "base"});
const browserPlatforms = ["windows", "linux", "darwin"];
const terminal = new Set(["complete", "failed", "cancelled"]);
const routes = {direct: "Direct", relay: "Relay", offline: "Offline", nearby: "Nearby"};
const jobStates = {
  preparing: "Preparing files", waiting: "Waiting for device",
  connecting: "Connecting", transferring: "Transferring", complete: "Complete",
  finishing: "Finishing", cancelling: "Cancelling", cancelled: "Cancelled", failed: "Failed",
};

function node(name, className, content) {
  const result = document.createElement(name);
  if (className) result.className = className;
  if (content !== undefined) result.textContent = content;
  return result;
}

function button(label, className, listener) {
  const result = node("button", className, label);
  result.type = "button";
  result.addEventListener("click", listener);
  return result;
}

async function api(path, method = "GET", value) {
  const headers = {Authorization: "Bearer " + token};
  let body;
  if (value !== undefined) {
    headers["Content-Type"] = "application/json";
    body = JSON.stringify(value);
  }
  const response = await fetch("/api/" + path, {method, body, headers});
  if (response.status === 204) return null;
  const type = response.headers.get("content-type") || "";
  if (type.includes("application/json")) {
    const result = await response.json();
    if (response.ok) return result;
    const error = new Error(result.error || "Request failed");
    error.status = response.status;
    error.latest = result.latest;
    throw error;
  }
  throw new Error((await response.text()).trim() || "Request failed");
}

function post(path, value) {
  return api(path, "POST", value);
}

function tell(message) {
  const toast = byId("toast");
  toast.textContent = message;
  toast.hidden = false;
  clearTimeout(tell.timer);
  tell.timer = setTimeout(() => { toast.hidden = true; }, 4200);
}

function byteText(bytes) {
  if (bytes < 1024) return bytes + " B";
  const units = ["KB", "MB", "GB", "TB", "PB"];
  let n = bytes / 1024;
  let ix = 0;
  while (n >= 1024 && ix < units.length - 1) {
    n /= 1024;
    ix++;
  }
  return n.toLocaleString(undefined, {maximumFractionDigits: 1}) + " " + units[ix];
}

function initials(value) {
  return Array.from(value.trim()).slice(0, 2).join("").toUpperCase() || "PC";
}

function selectedPeer() {
  return state.data?.devices.find((peer) => peer.id === state.peer);
}

function online(peer) {
  return peer?.paired && (peer.status === "direct" || peer.status === "relay");
}

function controlText(peer) {
  const route = routes[peer.status];
  return online(peer) ? route + " · " + (peer.controlAdapter || "Adapter unknown") : route;
}

function payloadPathText(job, source, destination) {
  if (!job.route) return terminal.has(job.state) ? "Payload path unavailable" : "Payload path pending";
  const adapters = (names) => names?.length ? names.join(", ") : "Adapter unknown";
  const labels = {"direct-tcp": "Direct TCP", p2p: "P2P UDP", derp: "DERP", "croc-relay": "Croc relay", negotiating: "Negotiating P2P"};
  const route = (labels[job.payloadTransport] || (job.route === "direct" ? labels["direct-tcp"] : labels["croc-relay"])) +
    (job.fellBack ? " (fallback)" : "");
  return "Payload · " + route + " · " + source + ": " + adapters(job.sourceAdapters) +
    " · " + destination + ": " + adapters(job.destinationAdapters);
}

function throughputText(bytesPerSecond) {
  const format = (value) => value.toLocaleString(undefined, {maximumSignificantDigits: 3});
  return format(bytesPerSecond * 8 / 1e6) + " Mbps (" + format(bytesPerSecond / 1e6) + " MB/s)";
}

function emptyElement(title, text, action) {
  const wrapper = node("div", "empty");
  const content = node("div");
  content.append(node("strong", "", title), node("p", "", text));
  if (action) content.append(action);
  wrapper.append(content);
  return wrapper;
}

function renderDevices() {
  const list = byId("devices");
  const previous = document.activeElement?.dataset.peer;
  list.replaceChildren();
  const devices = state.data?.devices || [];
  byId("device-count").textContent = devices.length;
  if (!devices.length) {
    list.append(node("p", "rail-empty", "Nearby devices appear here when Croc GUI is running."));
    return;
  }
  for (const peer of devices) {
    const row = button("", "device", () => selectPeer(peer.id));
    row.dataset.peer = peer.id;
    if (peer.id === state.peer) row.setAttribute("aria-current", "true");
    const info = node("span");
    const status = node("small", "", controlText(peer));
    if (online(peer)) status.title = "Control connection · " + status.textContent;
    info.append(node("strong", "", peer.name), status);
    row.append(node("span", "device-tag", initials(peer.name)), info);
    if (online(peer) && state.data.croc) {
      row.id = "peer-drop-" + peer.id;
      row.setAttribute("data-file-drop-target", "");
    }
    list.append(row);
    if (previous === peer.id) row.focus();
  }
}

let nativeTarget = "";
let targetUpdate = Promise.resolve();
function renderHeader() {
  const peer = selectedPeer();
  byId("title").textContent = peer?.name || "Devices";
  byId("subtitle").textContent = !peer ? "Pair a device to send and browse files."
    : !peer.paired ? "Exchange invites to connect to this device."
    : peer.status === "offline" ? "This paired device is currently offline."
    : "Send files or browse the device’s volumes.";
  if (peer?.directIssue) byId("subtitle").textContent += " " + peer.directIssue + ".";
  byId("route").hidden = !peer;
  if (peer) {
    byId("route").dataset.route = peer.status;
    byId("route").textContent = online(peer) ? "Control · " + controlText(peer) : controlText(peer);
  }
  byId("access-open").hidden = !peer?.paired;
  byId("peer-update-open").hidden = !online(peer);
  byId("drop").hidden = !state.native || !online(peer) || !state.data?.croc;
  const target = online(peer) ? peer.id : "";
  if (state.native && target !== nativeTarget) {
    nativeTarget = target;
    targetUpdate = targetUpdate.then(() => post("desktop/target", {peer: target})).catch(() => {});
  }
  byId("drop-detail").textContent = peer?.status === "relay"
    ? "Files and folders go through your croc relay."
    : "Files and folders go directly to this device.";
  byId("local-name").textContent = state.data?.config.name || "This device";
  byId("local-status").textContent = state.data?.sleepProtection || (state.data ? "Running on this device" : "Connecting");
  byId("settings-open").disabled = !state.data;
  byId("pair-open").disabled = !state.data;
}

function resetBrowser() {
  ++state.browseSerial;
  state.volume = null;
  state.path = [];
  state.selected.clear();
  state.browser = null;
  state.browsePlatform = "";
  state.browseProfile = null;
  state.showHidden = false;
  resetFind();
  state.browseNotice = "";
  closePathEditor();
}

function selectPeer(id) {
  state.peer = id;
  resetBrowser();
  renderDevices();
  renderHeader();
  openPeerBrowser();
}

async function refreshState() {
  const before = selectedPeer();
  const previous = state.data;
  const data = await api("state");
  if (JSON.stringify(previous) === JSON.stringify(data)) return;
  state.data = data;
  updatePartialButton();
  renderUpdateDownloads();
  renderPeerUpdateBatch();
  const pending = (data.pairing || []).filter((request) => request.incoming && request.status === "pending").length;
  byId("pair-open").textContent = pending ? "Pair device (" + pending + ")" : "Pair device";
  if (JSON.stringify(previous?.pairing) !== JSON.stringify(data.pairing)) renderPairRequests();
  if (!selectedPeer()) {
    state.peer = data.devices.find(online)?.id || data.devices[0]?.id || null;
    resetBrowser();
  }
  const after = selectedPeer();
  if (JSON.stringify(previous?.devices) !== JSON.stringify(data.devices)) renderDevices();
  renderHeader();
  if (JSON.stringify(previous?.jobs) !== JSON.stringify(data.jobs)) renderTransfers();
  if (!previous || before?.id !== after?.id || before?.paired !== after?.paired || online(before) !== online(after)) {
    if (state.volume || state.browsePlatform) await loadFolder();
    else await openPeerBrowser();
  } else if (previous?.config.previewLimitMB !== data.config.previewLimitMB) {
    renderBrowser();
  } else {
    updateFetchButton();
  }
}

function renderBreadcrumbs() {
  const crumbs = byId("breadcrumbs");
  crumbs.replaceChildren();
  if (!online(selectedPeer())) return;
  if (state.volume || state.browsePlatform) {
    crumbs.append(button("Volumes", "text-button", () => goFolder(null, [])));
  }
  if (state.volume) {
    [state.volume.name, ...state.path].forEach((segment, index, segments) => {
      crumbs.append(node("span", "", "›"));
      if (index < segments.length - 1) {
        crumbs.append(button(segment, "text-button", () => goFolder(state.volume, state.path.slice(0, index))));
      } else if (state.browsePlatform) {
        const current = button(segment, "text-button", openPathEditor);
        current.title = "Go to path";
        current.setAttribute("aria-label", "Edit path, " + segment);
        crumbs.append(current);
      } else crumbs.append(node("span", "", segment));
    });
  } else if (state.browsePlatform) {
    crumbs.append(button("Go to path…", "text-button", openPathEditor));
  }
}

function openPathEditor() {
  if (!state.browsePlatform || !online(selectedPeer())) return;
  const sep = state.browsePlatform === "windows" ? "\\" : "/";
  const root = state.volume?.name || "";
  const input = byId("go-path");
  input.value = state.path.length ? (root.endsWith(sep) ? root : root + sep) + state.path.join(sep) : root;
  byId("breadcrumbs").hidden = true;
  byId("go-path-form").hidden = false;
  input.focus();
  input.select();
}

function closePathEditor() {
  byId("go-path-form").hidden = true;
  byId("breadcrumbs").hidden = false;
}

function requestFolder(peer, volume, path, after = "", query = state.browseQuery) {
  const req = {volume: volume?.id || "", path, after};
  if (volume && state.browsePlatform) {
    req.sort = state.sort;
    req.descending = state.descending;
  }
  if (state.browseProfile) {
    req.query = query;
    req.showHidden = state.showHidden;
  }
  return post("peer/" + peer.id + "/list", req);
}

function applyListing(listing) {
  state.browseProfile = listing.browser || null;
  if (!state.volume) state.browsePlatform = browserPlatforms.includes(listing.platform) ? listing.platform : "";
  state.browser = listing;
  renderBrowser();
}

async function openPeerBrowser() {
  if (!online(selectedPeer())) {
    await loadFolder();
    return;
  }
  state.browser = {loading: true};
  renderBrowser();
  await goHome();
}

async function goHome() {
  const peer = selectedPeer();
  if (!online(peer)) return;
  const sequence = ++state.browseSerial;
  let root;
  resetFind();
  closePathEditor();
  try {
    root = await requestFolder(peer, null, []);
    if (sequence !== state.browseSerial) return;
    state.browseProfile = root.browser || null;
    state.browsePlatform = browserPlatforms.includes(root.platform) ? root.platform : "";
    if (!state.browsePlatform) {
      state.volume = null;
      state.path = [];
      state.selected.clear();
      applyListing(root);
      return;
    }
    const home = root.browser ? (root.browser.home || "~") : (state.data?.config.browserHomes?.[state.browsePlatform] || "~");
    const location = await post("peer/" + peer.id + "/resolve-folder", home);
    if (sequence !== state.browseSerial) return;
    const listing = await requestFolder(peer, location.volume, location.path);
    if (sequence !== state.browseSerial) return;
    state.volume = location.volume;
    state.path = location.path;
    state.selected.clear();
    state.browseNotice = "";
    applyListing(listing);
  } catch (error) {
    if (sequence !== state.browseSerial) return;
    state.volume = null;
    state.path = [];
    state.selected.clear();
    if (root) {
      state.browseNotice = "Home is unavailable. " + error.message;
      applyListing(root);
    } else {
      state.browseProfile = null;
      state.browseNotice = "";
      state.browser = {error: error.message};
      renderBrowser();
    }
  }
}

async function goToPath(path, fromEditor = false) {
  const peer = selectedPeer();
  if (!online(peer) || !state.browsePlatform) return;
  const sequence = ++state.browseSerial;
  const current = () => sequence === state.browseSerial && (!fromEditor || !byId("go-path-form").hidden);
  try {
    const location = await post("peer/" + peer.id + "/resolve-folder", path);
    if (!current()) return;
    const listing = await requestFolder(peer, location.volume, location.path, "", "");
    if (!current()) return;
    state.volume = location.volume;
    state.path = location.path;
    state.selected.clear();
    resetFind();
    state.browseNotice = "";
    closePathEditor();
    applyListing(listing);
  } catch (error) {
    if (current()) throw error;
  }
}

function goFolder(volume, path) {
  closePathEditor();
  resetFind();
  state.volume = volume;
  state.path = path;
  state.browseNotice = "";
  state.selected.clear();
  state.browser = null;
  loadFolder();
}

async function loadFolder(after = "") {
  const sequence = ++state.browseSerial;
  const peer = selectedPeer();
  if (!online(peer)) {
    state.browser = null;
    renderBrowser();
    return;
  }
  if (!after) {
    state.browser = {loading: true};
    renderBrowser();
  }
  try {
    const listing = await requestFolder(peer, state.volume, state.path, after);
    if (sequence !== state.browseSerial) return;
    if (after) {
      const entries = new Map((state.browser.entries || []).map((entry) => [entry.name, entry]));
      for (const entry of listing.entries || []) if (!entries.has(entry.name)) entries.set(entry.name, entry);
      listing.entries = [...entries.values()];
    }
    applyListing(listing);
    return listing;
  } catch (error) {
    if (sequence !== state.browseSerial) return;
    if (after) tell(error.message);
    else state.browser = {error: error.message};
  }
  renderBrowser();
}

function resetFind() {
  clearTimeout(findTimer);
  state.browseQuery = "";
  byId("browse-find").value = "";
}

function findFolder(value) {
  clearTimeout(findTimer);
  state.browseQuery = value;
  state.selected.clear();
  ++state.browseSerial;
  state.browser = {loading: true};
  renderBrowser();
  findTimer = setTimeout(() => loadFolder(), 180);
}

async function applyBrowserEdit(action, item, control) {
  const peer = selectedPeer();
  control.disabled = true;
  try {
    await post("peer/" + peer.id + "/browse-edit", {action, item});
    if (selectedPeer()?.id !== peer.id) return;
    if (action === "hide" && item.volume === state.volume?.id && item.path.length === state.path.length + 1 &&
        state.path.every((segment, i) => item.path[i] === segment)) {
      state.selected.delete(item.path.at(-1));
    }
    clearTimeout(findTimer);
    await loadFolder();
  } catch (error) {
    tell(error.message);
  } finally {
    control.disabled = false;
  }
}

function updateFetchButton() {
  const fetchButton = byId("fetch");
  fetchButton.hidden = !online(selectedPeer()) || !state.volume || !!state.browser?.error;
  fetchButton.disabled = !state.selected.size || !state.data?.croc;
  fetchButton.textContent = state.selected.size ? "Fetch " + state.selected.size : "Fetch";
  const copyButton = byId("copy-files");
  copyButton.hidden = fetchButton.hidden;
  copyButton.disabled = !state.selected.size;
}

function renderBrowser() {
  const panel = byId("file-browser");
  panel.replaceChildren();
  renderBreadcrumbs();
  const peer = selectedPeer();
  const listing = state.browser;
  const notice = byId("browse-notice");
  notice.textContent = state.browseNotice;
  notice.hidden = !state.browseNotice;
  byId("browse-home").hidden = !online(peer) || !state.browsePlatform;
  byId("browse-set-home").hidden = !online(peer) || !state.browseProfile?.canManage || !state.volume || !listing?.entries;
  byId("browse-reset-home").hidden = !online(peer) || !state.browseProfile?.canManage || !state.browseProfile?.home;
  byId("browse-tools").hidden = !online(peer) || !state.browseProfile;
  byId("browse-show-hidden").checked = state.showHidden;
  byId("browse-find").placeholder = state.volume ? "Find in folder" : "Find volumes";
  byId("refresh").hidden = !online(peer);
  updateFetchButton();
  if (!peer) {
    panel.append(emptyElement("No device selected", "Pair two devices to browse and fetch files.",
      button("Pair device", "button secondary", openPair)));
  } else if (!peer.paired) {
    panel.append(emptyElement("Pair to connect", "Approve each device’s invite before browsing.",
      button("Pair device", "button secondary", openPair)));
  } else if (!online(peer)) {
    panel.append(emptyElement("Device offline", "The companion must be running on the other device."));
  } else if (listing?.loading) {
    panel.append(emptyElement("Loading", "Getting the current folder from the device."));
  } else if (listing?.error) {
    panel.append(emptyElement("Can’t open this location", listing.error));
  } else if (listing && !state.volume) {
    if (listing.volumes?.length) {
      const volumes = [...listing.volumes].sort((a, b) =>
        volumeOrder.compare(a.name, b.name) * (state.volumeDescending ? -1 : 1));
      renderFiles(panel, volumes, true);
    } else if (state.browseQuery.trim()) {
      panel.append(emptyElement("No matches", "Try a different name or show hidden volumes."));
    } else panel.append(emptyElement("No volumes visible", state.browseProfile
      ? "Show hidden volumes or go directly to a folder." : "Go directly to a folder if you know its path."));
  } else if (listing?.entries?.length) {
    if (state.browsePlatform && state.sort === "size") {
      panel.append(node("p", "browse-note", "Folders are sorted by name. Files are sorted by size."));
    }
    renderFiles(panel, listing.entries, false);
    if (listing.next) {
      panel.append(button("Load more", "button secondary load-more", async (event) => {
        event.currentTarget.disabled = true;
        const control = event.currentTarget;
        await loadFolder(listing.next);
        control.disabled = false;
      }));
    }
  } else if (listing) {
    if (state.browseQuery.trim()) panel.append(emptyElement("No matches", "Try a different name or show hidden items."));
    else panel.append(emptyElement("This folder is empty", "There are no visible files or folders here."));
  }
}

function renderFiles(panel, entries, volumes) {
  const scroll = node("div", "scroll-table");
  const table = node("table", volumes ? "file-table volume-table" : "file-table");
  const heading = node("tr");
  const canManage = state.browseProfile?.canManage;
  const canPreview = !volumes && state.browseProfile?.canPreview && state.data.config.previewLimitMB > 0;
  const selectAll = node("input");
  selectAll.type = "checkbox";
  selectAll.setAttribute("aria-label", "Select all displayed files and folders");
  selectAll.checked = entries.length > 0 && entries.every((item) => state.selected.has(item.name));
  selectAll.indeterminate = !selectAll.checked && entries.some((item) => state.selected.has(item.name));
  selectAll.addEventListener("change", () => {
    for (const item of entries) {
      if (!selectAll.checked) state.selected.delete(item.name);
      else if (state.selected.size < 256) {
        state.selected.set(item.name, {volume: state.volume.id, path: [...state.path, item.name]});
      }
    }
    renderBrowser();
  });
  const columns = volumes ? [["Name", "name", ""]] : [["Name", "name", ""], ["Size", "size", ""], ["Modified", "modified", "date"]];
  if (!volumes) {
    const selectHead = node("th");
    selectHead.append(selectAll);
    heading.append(selectHead);
  }
  for (const [label, column, className] of columns) {
    const header = node("th", className);
    header.scope = "col";
    if (volumes || state.browsePlatform) {
      const active = volumes || state.sort === column;
      const descending = volumes ? state.volumeDescending : state.descending;
      if (active) header.setAttribute("aria-sort", descending ? "descending" : "ascending");
      const sortButton = button(label, "text-button sort-button", async (event) => {
        if (volumes) {
          state.volumeDescending = !state.volumeDescending;
          renderBrowser();
        } else {
          state.descending = active && !state.descending;
          state.sort = column;
          await loadFolder();
        }
        if (event.detail === 0) byId("file-browser").querySelector("[data-sort=" + column + "]")?.focus();
      });
      sortButton.dataset.sort = column;
      if (active) {
        const arrow = node("span", "", descending ? "↓" : "↑");
        arrow.setAttribute("aria-hidden", "true");
        sortButton.append(arrow);
      }
      header.append(sortButton);
    } else header.textContent = label;
    heading.append(header);
  }
  if (canManage || canPreview) {
    const actions = node("th", "file-actions", canPreview ? "Actions" : "Visibility");
    actions.scope = "col";
    heading.append(actions);
  }
  const head = node("thead");
  head.append(heading);
  table.append(head);
  const body = node("tbody");
  for (const item of entries) {
    const row = node("tr");
    const previewable = canPreview && !item.folder && item.size < state.data.config.previewLimitMB * 1000000;
    if (previewable) {
      row.tabIndex = 0;
      row.dataset.previewFile = item.name;
      row.addEventListener("click", (event) => {
        if (!event.target.closest("button, input, a")) row.focus();
      });
    }
    const check = node("td");
    if (!volumes) {
      const input = node("input");
      input.type = "checkbox";
      input.setAttribute("aria-label", "Select " + item.name);
      input.checked = state.selected.has(item.name);
      input.addEventListener("change", () => {
        if (!input.checked) state.selected.delete(item.name);
        else if (state.selected.size < 256) state.selected.set(item.name, {
          volume: state.volume.id, path: [...state.path, item.name],
        });
        else {
          input.checked = false;
          tell("Select up to 256 entries per transfer.");
        }
        selectAll.checked = entries.every((entry) => state.selected.has(entry.name));
        selectAll.indeterminate = !selectAll.checked && entries.some((entry) => state.selected.has(entry.name));
        updateFetchButton();
      });
      check.append(input);
    }
    const name = node("td");
    const label = node("div", "file-name");
    const icon = node("span", "file-icon", volumes ? "▣" : item.folder ? "▰" : "▤");
    icon.setAttribute("aria-hidden", "true");
    label.append(icon);
    if (volumes) label.append(button(item.name, "text-button", () => goFolder(item, [])));
    else if (item.folder) label.append(button(item.name, "text-button", () => goFolder(state.volume, [...state.path, item.name])));
    else label.append(node("span", "", item.name));
    if (item.hidden) label.append(node("small", "hidden-path-label", "Hidden"));
    name.append(label);
    const modified = item.modified ? new Date(item.modified).toLocaleString() : "—";
    if (volumes) row.append(name);
    else row.append(check, name, node("td", "size", item.folder ? "—" : byteText(item.size)),
      node("td", "date", modified));
    if (canManage || canPreview) {
      const ref = volumes ? {volume: item.id, path: []} : {volume: state.volume.id, path: [...state.path, item.name]};
      const actions = node("td", "file-actions");
      if (canPreview && !item.folder) {
        const preview = button("Preview", "text-button", (event) => openFilePreview(item, event.currentTarget));
        preview.setAttribute("aria-label", "Preview " + item.name);
        preview.disabled = !previewable;
        if (!previewable) preview.title = "This file exceeds your preview size limit";
        preview.setAttribute("aria-keyshortcuts", "Space");
        actions.append(preview);
      }
      if (canManage) {
        const label = item.hidden ? "Show" : "Hide";
        const change = button(label, "text-button", (event) => applyBrowserEdit(label.toLowerCase(), ref, event.currentTarget));
        change.setAttribute("aria-label", label + " " + item.name);
        actions.append(change);
        if (volumes && item.visibility && item.visibility !== "auto") {
          const automatic = button("Automatic", "text-button", (event) => applyBrowserEdit("auto", ref, event.currentTarget));
          automatic.setAttribute("aria-label", "Use automatic visibility for " + item.name);
          actions.append(automatic);
        }
      }
      row.append(actions);
    }
    body.append(row);
  }
  table.append(body);
  scroll.append(table);
  panel.append(scroll);
}

function previewFromKey(event) {
  if (event.defaultPrevented || event.repeat || event.key !== " " || event.ctrlKey || event.metaKey ||
      event.altKey || event.shiftKey || event.target.closest?.("input, textarea, select, button, a, summary, [contenteditable]") ||
      !state.browseProfile?.canPreview || !state.volume || !state.data?.config.previewLimitMB) return false;
  const row = event.target.closest?.("[data-preview-file]");
  const entries = state.browser?.entries || [];
  const matches = row ? entries.filter((item) => item.name === row.dataset.previewFile)
    : entries.filter((item) => !item.folder && state.selected.has(item.name));
  if (matches.length !== 1 || matches[0].size >= state.data.config.previewLimitMB * 1000000) return false;
  event.preventDefault();
  openFilePreview(matches[0], row);
  return true;
}

function closePreviewData() {
  const preview = activePreview;
  if (!preview) return;
  activePreview = null;
  preview.abort.abort();
  if (preview.url) URL.revokeObjectURL(preview.url);
  const image = byId("file-preview-image");
  image.removeAttribute("src");
  image.hidden = true;
  const content = byId("file-preview-text");
  content.textContent = "";
  content.hidden = true;
  const more = byId("file-preview-more");
  more.onclick = null;
  more.hidden = true;
  if (preview.trigger?.isConnected) preview.trigger.focus();
}

async function openFilePreview(item, trigger) {
  const peer = selectedPeer();
  const dialog = byId("file-preview-dialog");
  if (!online(peer) || !state.volume || dialog.open) return;
  closePreviewData();
  const preview = {abort: new AbortController(), trigger};
  activePreview = preview;
  const ref = {volume: state.volume.id, path: [...state.path, item.name]};
  const message = byId("file-preview-message");
  byId("file-preview-title").textContent = item.name;
  message.textContent = "Opening preview…";
  message.hidden = false;
  dialog.showModal();
  try {
    const response = await fetch("/api/peer/" + peer.id + "/file-preview", {
      method: "POST", headers: {Authorization: "Bearer " + token, "Content-Type": "application/json"},
      body: JSON.stringify(ref), signal: preview.abort.signal,
    });
    if (!response.ok) {
      const problem = await response.json().catch(() => ({}));
      throw new Error(problem.error || "Could not open the preview.");
    }
    const media = response.headers.get("content-type") || "";
    const bytes = await response.arrayBuffer();
    if (activePreview !== preview || !dialog.open) return;
    if (media.startsWith("image/")) {
      const image = byId("file-preview-image");
      preview.url = URL.createObjectURL(new Blob([bytes], {type: media}));
      image.alt = item.name;
      image.src = preview.url;
      image.hidden = false;
    } else {
      renderPreviewText(bytes, media);
    }
    message.hidden = true;
  } catch (error) {
    if (activePreview === preview && dialog.open && error.name !== "AbortError") message.textContent = error.message;
  }
}

function renderPreviewText(buffer, media) {
  const charset = media.split("charset=")[1] || "utf-8";
  const content = byId("file-preview-text");
  const more = byId("file-preview-more");
  const data = new Uint8Array(buffer);
  const decoder = new TextDecoder(charset);
  let offset = 0;
  function reveal() {
    const end = Math.min(offset + 65536, data.length);
    content.append(decoder.decode(data.subarray(offset, end), {stream: end < data.length}));
    offset = end;
    more.hidden = end === data.length;
    if (more.hidden && document.activeElement === more) content.focus();
  }
  content.hidden = false;
  more.onclick = reveal;
  reveal();
  if (!content.textContent) content.textContent = "Empty file";
}

function renderTransfers() {
  const queue = byId("transfers");
  const jobs = state.data?.jobs || [];
  const active = jobs.filter((job) => !terminal.has(job.state)).length;
  byId("active-count").textContent = active ? active + " active" : "";
  if (!jobs.length) {
    queue.replaceChildren(emptyElement("No transfers yet", "Sends and fetches will appear here."));
    return;
  }
  const fragment = document.createDocumentFragment();
  for (const job of jobs) {
    const receiver = job.kind === "receive" || job.kind === "fetch";
    const icon = node("span", "transfer-icon", job.kind === "copy" ? "→" : receiver ? "↓" : "↑");
    icon.setAttribute("aria-hidden", "true");
    const label = node("div");
    const peer = state.data.devices.find((entry) => entry.id === job.peer)?.name || "Peer";
    const destination = state.data.devices.find((entry) => entry.id === job.target)?.name || "Destination";
    const direction = job.kind === "copy" ? peer + " → " + destination : receiver ? "From " + peer : "To " + peer;
    const details = [direction, jobStates[job.state] || job.state];
    if (job.transferred != null || job.bytes > 0) {
      const transferred = job.transferred == null ? "—" : byteText(job.transferred);
      details.push(transferred + " / " + byteText(job.bytes));
    }
    if (job.resumed > 0) details.push("Resumed with " + byteText(job.resumed));
    if (job.bytesPerSecond > 0) details.push(throughputText(job.bytesPerSecond));
    label.append(node("strong", "", job.name), node("small", "", details.join(" · ")));
    const sourceEndpoint = job.kind === "copy" ? peer : receiver ? "Peer" : "This PC";
    const destEndpoint = job.kind === "copy" ? destination : receiver ? "This PC" : "Peer";
    label.append(node("small", "payload-path", payloadPathText(job, sourceEndpoint, destEndpoint)));
    if (job.fallbackReason) label.append(node("small", "", job.fallbackReason));
    if (job.routeNote) label.append(node("small", "", job.routeNote));
    if (job.nativeP2PIssue) label.append(node("small", "", job.nativeP2PIssue));
    if (!terminal.has(job.state)) {
      const progress = node("progress");
      progress.max = 100;
      if (job.percent >= 0) progress.value = job.percent;
      progress.setAttribute("aria-label", "Progress for " + job.name);
      label.append(progress);
    }
    if (job.message) label.append(node("p", "field-message", job.message));
    const actions = node("div");
    const save = saveToViews.get(job.id);
    if (save?.path || save?.folder) {
      const device = job.kind === "fetch" ? "This device" : job.kind === "copy" ? destination : peer;
      label.append(node("small", "", device + " · " + (save.path || save.folder)));
    }
    if (save?.state === "saving") label.append(node("small", "", "Saving…"));
    if (save?.error && (!save.unavailable || save.requested)) label.append(node("p", "field-message", save.error));
    if (save?.state === "saving") {
      actions.append(button("Cancel save", "button secondary", async () => {
        try {
          await saveToCall(job, "cancel");
          save.checked = 0;
          await refreshSaveTo();
        } catch (err) {
          tell(err.message);
        }
      }));
    }
    if (job.canSaveTo && (!save?.moved || save.wrapped) && !save?.unavailable && job.state !== "cancelled" && job.state !== "failed") {
      const change = button("Save to…", "button secondary", () => showSaveTo(job));
      change.disabled = save?.state === "saving";
      actions.append(change);
    }
    if (!terminal.has(job.state) && job.state !== "cancelling") actions.append(jobButton(job, "Cancel", "cancel"));
    else if (job.destination) {
      const open = jobButton(job, "Open folder", "open");
      open.title = job.destination;
      actions.append(open);
    } else if (job.retry) actions.append(jobButton(job, "Retry", "retry"));
    const row = node("div", "transfer");
    row.append(icon, label, actions);
    fragment.append(row);
  }
  queue.replaceChildren(fragment);
}

const saveToViews = new Map();
let saveToDialog;
let saveToPathTimer;
let pollingSaveTo = false;
const saveToCall = (job, action, folder = "", list) =>
  post("job/" + job.id + "/save-to", {action, folder, list});

async function refreshSaveTo() {
  if (pollingSaveTo) return;
  pollingSaveTo = true;
  try {
    const jobs = (state.data?.jobs || []).filter(job => job.canSaveTo);
    const live = new Set(jobs.map(job => job.id));
    let changed = false;
    for (const id of saveToViews.keys()) {
      if (!live.has(id)) saveToViews.delete(id);
    }
    const due = jobs.filter(job => {
      const previous = saveToViews.get(job.id);
      return (!previous?.moved || previous.wrapped || previous.state === "saving") &&
        Date.now() - (previous?.checked || 0) > (previous?.unavailable ? 20000 : previous?.state === "saved" ? 10000 : 2000);
    }).slice(0, 8);
    await Promise.all(due.map(async job => {
      const before = saveToViews.get(job.id);
      let view;
      try {
        view = await saveToCall(job, "status");
      } catch (err) {
        view = {...before, unavailable: /uses its default folder|not granted (Full read|remote Save to) access/.test(err.message)};
      }
      view.requested = before?.requested;
      const checked = Date.now();
      changed ||= JSON.stringify({...before, checked}) !== JSON.stringify({...view, checked});
      saveToViews.set(job.id, {...view, checked});
    }));
    if (changed) renderTransfers();
  } finally {
    pollingSaveTo = false;
  }
}

async function showSaveTo(job) {
  const dialog = byId("save-to-dialog");
  const target = job.kind === "copy" ? job.target : job.peer;
  const device = job.kind === "fetch" ? "This device" : state.data.devices.find(d => d.id === target)?.name || "Destination";
  const request = saveToDialog = {job, listing: 0};
  byId("save-to-title").textContent = "Save to · " + device;
  byId("save-to-path").value = saveToViews.get(job.id)?.folder || "";
  byId("save-to-path").readOnly = false;
  byId("save-to-folders").hidden = true;
  byId("save-to-native").hidden = job.kind !== "fetch" || !state.native;
  byId("save-to-apply").disabled = true;
  byId("save-to-go").disabled = true;
  byId("save-to-message").textContent = "Checking the destination…";
  dialog.showModal();
  while (saveToDialog === request && dialog.open) {
    try {
      const view = await saveToCall(job, "status");
      if (saveToDialog !== request || !dialog.open) return;
      byId("save-to-path").value = view.folder || "";
      const unwrap = view.moved && view.wrapped;
      byId("save-to-path").readOnly = unwrap;
      byId("save-to-message").textContent = view.error || (unwrap
        ? "Remove the timestamped folder and keep its files here."
        : view.path ? "Choose a folder to move the saved files." : "");
      byId("save-to-apply").disabled = view.moved && !unwrap || view.unavailable || view.state === "saving";
      byId("save-to-go").disabled = view.moved || view.unavailable || view.state === "saving";
      if (unwrap) byId("save-to-native").hidden = true;
      if (!view.unavailable && !unwrap) {
        const folder = view.folder;
        if (!folder || !await browseSaveTo({folder, quiet: true})) {
          if (saveToDialog === request && dialog.open && !request.listingChanged) await browseSaveTo();
        }
      }
      return;
    } catch (err) {
      if (saveToDialog !== request || !dialog.open) return;
      byId("save-to-message").textContent = err.message;
      if (!/waiting for the destination/.test(err.message) || terminal.has(state.data?.jobs.find(row => row.id === job.id)?.state)) return;
      await new Promise(resolve => setTimeout(resolve, 750));
    }
  }
}

async function browseSaveTo({ref, folder, after = "", quiet = false} = {}) {
  const request = saveToDialog;
  const panel = byId("save-to-folders");
  clearTimeout(saveToPathTimer);
  if (!folder && !ref) ref = {volume: "", path: []};
  const listing = ++request.listing;
  try {
    const page = await saveToCall(request.job, "list", folder || after, ref);
    if (saveToDialog !== request || listing !== request.listing || !byId("save-to-dialog").open) return false;
    const current = page.ref || ref;
    panel.hidden = false;
    if (!after) {
      panel.replaceChildren();
      if (current?.volume) {
        if (!quiet) byId("save-to-path").value = page.path;
        panel.append(button("↑ Up one level", "save-folder-option", () => browseSaveTo(current.path.length
          ? {ref: {...current, path: current.path.slice(0, -1)}}
          : undefined)));
      }
    }
    const open = next => {
      request.listingChanged = true;
      browseSaveTo({ref: next});
    };
    for (const volume of page.volumes || []) {
      panel.append(button(volume.name, "save-folder-option", () => open({volume: volume.id, path: []})));
    }
    for (const name of page.names || []) {
      panel.append(button(name, "save-folder-option", () => open({...current, path: [...current.path, name]})));
    }
    if (page.more) {
      panel.append(button("Show more folders", "button secondary", (event) => {
        event.currentTarget.remove();
        browseSaveTo({ref: current, after: page.names.at(-1)});
      }));
    }
    if (!page.names?.length && !page.volumes?.length && !after) {
      panel.append(node("p", "save-folder-empty", current?.volume ? "No subfolders" : "No available volumes"));
    }
    return true;
  } catch (err) {
    if (!quiet && saveToDialog === request && listing === request.listing) byId("save-to-message").textContent = err.message;
    return false;
  }
}

byId("save-to-go").addEventListener("click", () => browseSaveTo({folder: byId("save-to-path").value.trim()}));
byId("save-to-path").addEventListener("input", event => {
  if (byId("save-to-go").disabled) return;
  const request = saveToDialog;
  const folder = event.target.value.trim();
  request.listingChanged = true;
  request.listing++;
  clearTimeout(saveToPathTimer);
  saveToPathTimer = setTimeout(() => {
    if (saveToDialog === request && byId("save-to-dialog").open) browseSaveTo({folder, quiet: true});
  }, 250);
});
byId("save-to-native").addEventListener("click", async () => {
  const request = saveToDialog;
  try {
    const folder = await post("desktop/pick-save-folder", {});
    if (folder && saveToDialog === request && byId("save-to-dialog").open) {
      byId("save-to-path").value = folder;
      await browseSaveTo({folder, quiet: true});
    }
  } catch (err) {
    if (saveToDialog === request) byId("save-to-message").textContent = err.message;
  }
});
byId("save-to-form").addEventListener("submit", async event => {
  event.preventDefault();
  const request = saveToDialog;
  byId("save-to-apply").disabled = true;
  try {
    const view = await saveToCall(request.job, "set", byId("save-to-path").value.trim());
    saveToViews.set(request.job.id, {...view, checked: Date.now(), requested: true});
    if (saveToDialog === request) byId("save-to-dialog").close();
    renderTransfers();
  } catch (err) {
    if (saveToDialog === request) {
      byId("save-to-message").textContent = err.message;
      byId("save-to-apply").disabled = false;
    }
  }
});
setInterval(() => { refreshSaveTo(); }, 2000);

function updatePartialButton() {
  const count = state.data?.savedPartials || 0;
  const control = byId("clear-partials");
  control.hidden = count === 0;
  control.textContent = "Clear saved partials (" + count + ")";
}

byId("clear-partials").addEventListener("click", async (event) => {
  const count = state.data?.savedPartials || 0;
  if (!count || !window.confirm("Delete " + count + " inactive partial transfer" + (count === 1 ? "" : "s") + " from this device?")) return;
  const control = event.currentTarget;
  control.disabled = true;
  try {
    const result = await post("transfers/clear-partials", {});
    tell("Removed " + result.removed + " saved partial transfer" + (result.removed === 1 ? "." : "s."));
  } catch (error) {
    tell(error.message);
  } finally {
    await refreshState().catch(() => {});
    control.disabled = false;
  }
});

function jobButton(job, label, action) {
  return button(label, "button secondary", async (event) => {
    const target = event.currentTarget;
    target.disabled = true;
    try {
      await post("job/" + job.id + "/" + action);
      if (action !== "open") await refreshState();
    } catch (error) {
      tell(error.message);
    } finally {
      target.disabled = false;
    }
  });
}

async function fetchSelection() {
  const peer = selectedPeer();
  if (!online(peer) || !state.selected.size) return;
  try {
    await post("peer/" + peer.id + "/fetch", Array.from(state.selected.values()));
    state.selected.clear();
    renderBrowser();
    await refreshState();
  } catch (error) {
    tell(error.message);
  }
}

let pendingCopy;

async function openCopy() {
  const source = selectedPeer();
  if (!online(source) || !state.selected.size) return;
  const req = {
    source: source.id,
    refs: Array.from(state.selected.values()),
    id: Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, "0")).join(""),
  };
  pendingCopy = req;
  const target = byId("copy-target");
  const message = byId("copy-message");
  byId("copy-selection").textContent = `${req.refs.length} selected from ${source.name}`;
  target.replaceChildren(new Option("Choose a device", ""));
  target.disabled = byId("copy-confirm").disabled = true;
  message.textContent = "Checking which devices the source can reach…";
  byId("copy-dialog").showModal();
  try {
    const targets = await api("peer/" + req.source + "/copy-targets");
    if (pendingCopy !== req) return;
    const reasons = {offline: "Source cannot reach this device", unpaired: "Pair with the source first"};
    let available = false;
    for (const peer of state.data.devices) {
      if (!Object.hasOwn(targets, peer.id)) continue;
      const status = targets[peer.id];
      const option = new Option(peer.name + (reasons[status] ? " · " + reasons[status] : ""), peer.id);
      option.disabled = status !== "ready";
      available ||= !option.disabled;
      target.add(option);
    }
    target.disabled = !available;
    message.textContent = available ? "The files will appear in the destination’s receive folder."
      : "The source cannot reach any eligible destination.";
  } catch (error) {
    if (pendingCopy === req) message.textContent = error.message;
  }
}

async function confirmCopy() {
  const req = pendingCopy;
  const target = byId("copy-target");
  const confirm = byId("copy-confirm");
  if (!req || target.disabled || !target.value) return;
  target.disabled = confirm.disabled = true;
  try {
    await post("peer/" + req.source + "/copy", {id: req.id, target: target.value, refs: req.refs});
    if (pendingCopy !== req) return;
    byId("copy-dialog").close();
    if (state.peer === req.source) {
      state.selected.clear();
      renderBrowser();
    }
    await refreshState();
  } catch (error) {
    if (pendingCopy !== req) return;
    byId("copy-message").textContent = error.message;
    target.disabled = confirm.disabled = false;
  }
}

async function openPair() {
  const dialog = byId("pair-dialog");
  state.reviewed = null;
  byId("my-invite").value = "";
  byId("peer-invite").value = "";
  byId("pair-preview").hidden = true;
  byId("pair-permissions").hidden = true;
  byId("pair-error").textContent = "";
  byId("review-invite").textContent = "Review invite";
  const peer = selectedPeer();
  byId("pair-address").value = "";
  byId("pair-request").textContent = peer?.status === "nearby" ? "Send pairing request to " + peer.name : "Send pairing request";
  byId("pair-code-row").hidden = true;
  byId("pair-code").value = "";
  byId("join-pair-code").value = "";
  byId("pairing-message").textContent = "";
  byId("legacy-pair").open = false;
  renderPairRequests();
  dialog.showModal();
  try {
    byId("my-invite").value = (await api("invite")).invite;
  } catch (error) {
    byId("pair-error").textContent = error.message;
  }
}

async function reviewInvite() {
  const control = byId("review-invite");
  const invite = byId("peer-invite").value;
  control.disabled = true;
  byId("pair-error").textContent = "";
  try {
    if (state.reviewed?.invite === invite) {
      await post("pair", {
        invite, id: state.reviewed.id, read: byId("pair-read").checked, update: byId("pair-update").checked,
      });
      byId("pair-dialog").close();
      await refreshState();
      selectPeer(state.reviewed.id);
      tell("Invite approved. The other device must also approve yours.");
      return;
    }
    const peer = await post("preview", {invite});
    state.reviewed = {invite, id: peer.id};
    const preview = byId("pair-preview");
    preview.textContent = peer.name + " · " + peer.id.slice(0, 16).match(/.{4}/g).join(" ");
    preview.hidden = false;
    byId("pair-read").checked = peer.read;
    byId("pair-update").checked = peer.update;
    byId("pair-permissions").hidden = peer.paired;
    control.textContent = "Approve device";
  } catch (error) {
    byId("pair-error").textContent = error.message;
  } finally {
    control.disabled = false;
  }
}

function openAccess() {
  const peer = selectedPeer();
  if (!peer?.paired) return;
  state.accessPeer = peer.id;
  byId("access-peer").textContent = peer.name;
  byId("access-read").checked = peer.read;
  byId("access-update").checked = peer.update;
  byId("direct-address").value = peer.directAddress || "";
  byId("direct-issue").textContent = peer.directIssue || "";
  byId("add-my-peers").hidden = state.data.devices.filter((entry) => entry.paired).length < 2;
  byId("access-error").textContent = "";
  byId("access-dialog").showModal();
}

async function saveAccess(remove) {
  if (remove && !window.confirm("Unpair this device and stop its active transfers?")) return;
  try {
    await post("peer/" + state.accessPeer, {
      read: byId("access-read").checked, update: byId("access-update").checked, remove,
      directAddress: byId("direct-address").value,
    });
    byId("access-dialog").close();
    await refreshState();
  } catch (error) {
    byId("access-error").textContent = error.message;
  }
}

function renderPairRequests() {
  const list = byId("pairing-requests");
  const rows = state.data?.pairing || [];
  list.replaceChildren();
  for (const request of rows) {
    const row = node("div", "notice");
    row.append(node("strong", "", request.name), node("small", "", " · " + request.status));
    if (request.code) row.append(node("p", "", "Compare this code on both screens. " + request.code));
    if (request.incoming && request.status === "pending") {
      const read = node("input");
      const update = node("input");
      const actions = node("div", "dialog-actions");
      for (const [input, text] of [[read, "Full read access"], [update, "Allow remote updates"]]) {
        input.type = "checkbox";
        input.checked = true;
        const label = node("label", "check");
        label.append(input, document.createTextNode(text));
        row.append(label);
      }
      actions.append(
        button("Decline", "button secondary", () => pairingAction("decline", {id: request.id})),
        button("Accept", "button primary", () => pairingAction("accept", {id: request.id, read: read.checked, update: update.checked})),
      );
      row.append(actions);
    }
    list.append(row);
  }
}

async function pairingAction(action, params) {
  const message = byId("pairing-message");
  message.textContent = "";
  try {
    const result = await post("pairing/" + action, params);
    if (result?.code) {
      byId("pair-code").value = result.code;
      byId("pair-code-row").hidden = false;
    }
    await refreshState();
    return true;
  } catch (error) {
    message.textContent = error.message;
    return false;
  }
}

function openEnrollment() {
  const newcomer = state.data.devices.find((peer) => peer.id === state.accessPeer);
  if (!newcomer) return;
  byId("enroll-device").textContent = "Introduce " + newcomer.name + " to these paired devices.";
  byId("enroll-message").textContent = "";
  const list = byId("enroll-peers");
  list.replaceChildren();
  for (const device of state.data.devices.filter((peer) => peer.paired && peer.id !== newcomer.id)) {
    const label = node("label", "check");
    const input = node("input");
    input.type = "checkbox";
    input.value = device.id;
    input.checked = true;
    label.append(input, document.createTextNode(device.name));
    list.append(label);
  }
  byId("access-dialog").close();
  byId("enroll-dialog").showModal();
}

async function sendEnrollment() {
  const peers = Array.from(byId("enroll-peers").querySelectorAll("input:checked"), (input) => input.value);
  try {
    await post("pairing/introduce", {id: state.accessPeer, peers});
    byId("enroll-dialog").close();
    await refreshState();
    await openPair();
  } catch (error) {
    byId("enroll-message").textContent = error.message;
  }
}

let peerUpdate;

async function openPeerUpdate() {
  const peer = selectedPeer();
  if (!online(peer)) return;
  const request = {path: "peer/" + peer.id + "/update", name: peer.name};
  peerUpdate = request;
  const message = byId("peer-update-message");
  const install = byId("peer-update-install");
  install.hidden = true;
  install.disabled = false;
  byId("peer-update-version").textContent = request.name;
  message.textContent = "Checking device…";
  byId("peer-update-dialog").showModal();
  try {
    const info = await api(request.path);
    if (peerUpdate !== request) return;
    request.peerDelivery = Boolean(info.platform);
    request.platform = info.platform;
    request.installed = info.installed;
    request.allowed = info.allowed;
    byId("peer-update-version").textContent = request.name + " · " + info.installed;
    message.textContent = !info.allowed
      ? "On the receiving device, select this computer and turn on Allow remote updates under Manage access."
      : request.peerDelivery ? "This computer will send the verified release and the device will restart."
      : "The device will check GitHub and restart if an update is available.";
    install.hidden = !info.allowed;
    renderUpdateDownloads();
  } catch (error) {
    if (peerUpdate === request) message.textContent = error.message;
  }
}

async function installPeerUpdate(event) {
  const request = peerUpdate;
  const install = event.currentTarget;
  const dialog = byId("peer-update-dialog");
  const message = byId("peer-update-message");
  install.disabled = true;
  request.running = true;
  message.textContent = request.peerDelivery ? "Preparing and sending the verified release…"
    : "Waiting for the device to check and download the release…";
  try {
    const result = await post(request.path, {version: request.version || ""});
    if (peerUpdate !== request) return;
    install.hidden = true;
    request.allowed = false;
    if (!result.available) {
      message.textContent = "The device is up to date on " + result.installed + ".";
      return;
    }
    message.textContent = (result.cached ? "Cached update sent. " : "") + "Restarting into " + result.latest + "…";
    const deadline = Date.now() + 60000;
    while (peerUpdate === request && dialog.open && Date.now() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, 2500));
      try {
        const info = await api(request.path);
        if (peerUpdate === request && info.installed === result.latest) {
          byId("peer-update-version").textContent = request.name + " · " + info.installed;
          message.textContent = "The device reconnected on " + info.installed + ".";
          return;
        }
      } catch {}
    }
    if (peerUpdate === request) message.textContent = "Update started. Open this dialog again after the device reconnects.";
  } catch (error) {
    if (peerUpdate === request) {
      message.textContent = error.message;
      if (error.status === 409) request.version = error.latest;
    }
  } finally {
    request.running = false;
    if (peerUpdate === request) {
      install.disabled = false;
      renderUpdateDownloads();
    }
  }
}

function openSettings() {
  if (!state.data) return;
  const config = state.data.config;
  byId("device-name").value = config.name;
  byId("receive-dir").value = config.receiveDir;
  byId("preview-size-limit").value = config.previewLimitMB;
  byId("relay-address").value = config.relayAddress;
  byId("relay-password").value = "";
  byId("relay-password").placeholder = config.hasRelayPassword ? "Saved password" : "Use relay default";
  byId("clear-password-row").hidden = !config.hasRelayPassword;
  byId("clear-password").checked = false;
  byId("auto-start").checked = config.autoStart;
  byId("desktop-start-row").hidden = !!config.headlessLinux;
  byId("headless-service").hidden = !config.headlessLinux;
  if (config.headlessLinux) {
    const status = byId("headless-service-status");
    status.textContent = "Checking service…";
    api("headless-service").then((info) => {
      status.textContent = "Service " + info.status + " · " + info.enabled + " · linger " + info.linger;
    }).catch((error) => { status.textContent = error.message; });
  }
  byId("pairing-mode").value = config.askPairing ? "ask" : "automatic";
  byId("app-version").textContent = config.version;
  byId("github-token").value = "";
  byId("github-token").placeholder = config.hasGitHubToken ? "Saved token" : "Repository Contents read token";
  byId("clear-github-token-row").hidden = !config.hasGitHubToken;
  byId("clear-github-token").checked = false;
  byId("install-update").hidden = true;
  latestUpdate = null;
  byId("update-message").textContent = config.updateNotice || "";
  byId("settings-message").textContent = "";
  byId("settings-dialog").showModal();
  renderUpdateDownloads();
}

async function saveSettings(test) {
  const message = byId("settings-message");
  const save = byId("settings-save");
  const testButton = byId("test-relay");
  save.disabled = testButton.disabled = true;
  message.textContent = "";
  message.classList.remove("ok");
  try {
    await post("settings", settingsInput());
    if (test) {
      message.textContent = "Testing relay…";
      const result = await post("test-relay");
      message.classList.toggle("ok", result.status === "ok");
      message.textContent = result.message;
    } else byId("settings-dialog").close();
    await refreshState();
  } catch (error) {
    message.textContent = error.message;
  } finally {
    save.disabled = testButton.disabled = false;
  }
}

function settingsInput() {
  const preview = byId("preview-size-limit");
  if (!preview.checkValidity()) throw new Error("Enter a preview size limit between 0 and 50 MB.");
  return {
    name: byId("device-name").value, receiveDir: byId("receive-dir").value,
    relayAddress: byId("relay-address").value, relayPassword: byId("relay-password").value,
    clearPassword: byId("clear-password").checked, autoStart: byId("auto-start").checked,
    askPairing: byId("pairing-mode").value === "ask",
    previewLimitMB: preview.valueAsNumber,
    githubToken: byId("github-token").value, clearGitHubToken: byId("clear-github-token").checked,
  };
}

let latestUpdate;
let checkingUpdate = false;
let installingUpdate = false;

function compareVersions(a, b) {
  const left = (a || "").slice(1).split(".").map(Number);
  const right = (b || "").slice(1).split(".").map(Number);
  for (let i = 0; i < 3; i++) {
    if (left[i] !== right[i]) return (left[i] || 0) - (right[i] || 0);
  }
  return 0;
}

function updateDownload(platform, installed, preferred) {
  return (state.data?.updateDownloads || []).filter((item) => item.platform === platform &&
    compareVersions(item.version, installed) > 0 && (!preferred || item.version === preferred))
    .sort((a, b) => compareVersions(b.version, a.version))[0];
}

function renderDownloadProgress(element, item) {
  element.hidden = !item;
  if (!item) return;
  const label = {downloading: "Downloading", verifying: "Verifying", retrying: "Retrying", saved: "Saved"}[item.state];
  element.textContent = label + " " + item.version + " · " + byteText(item.bytes) + " / " + byteText(item.total) +
    (item.retryAt ? " · Retry after " + new Date(item.retryAt).toLocaleTimeString() : "");
}

function renderUpdateDownloads() {
  const config = state.data?.config;
  if (!config) return;
  const local = updateDownload(config.updatePlatform, config.version, latestUpdate?.latest);
  renderDownloadProgress(byId("update-progress"), local);
  const localButton = byId("install-update");
  if (local && local.state === "saved" && !checkingUpdate && !installingUpdate && byId("settings-dialog").open) {
    latestUpdate = {available: true, latest: local.version};
    localButton.textContent = local.bytes === local.total ? "Install and restart" : local.bytes ? "Resume download" : "Retry download";
    localButton.hidden = false;
  }
  const peer = peerUpdate;
  const download = peer?.allowed && peer.peerDelivery
    ? updateDownload(peer.platform, peer.installed, peer.version) : null;
  renderDownloadProgress(byId("peer-update-progress"), download);
  if (peer?.allowed && !peer.running) {
    peer.version ||= download?.version;
    byId("peer-update-install").textContent = download?.state === "saved" && download.bytes < download.total
      ? (download.bytes ? "Resume download" : "Retry download") : "Install latest and restart";
  }
}

const batchStatus = {
  queued: "Queued", preparing: "Preparing package", sending: "Sending package",
  installing: "Installing", restarting: "Waiting for restart", updated: "Updated",
  current: "Already current", busy: "Busy", offline: "Offline",
  "permission-denied": "Permission denied", failed: "Failed", "restart-unconfirmed": "Restart unconfirmed",
};

function renderPeerUpdateBatch() {
  const batch = state.data?.peerUpdateBatch;
  const running = Boolean(batch?.running);
  const start = byId("update-online");
  start.disabled = running || !state.data?.devices.some(online);
  byId("update-results").hidden = !batch;
  byId("peer-update-open").disabled = running;
  const retry = byId("batch-update-retry");
  retry.hidden = running || !batch?.peers.some((peer) => peer.state !== "updated" && peer.state !== "current");
  const summary = byId("batch-update-summary");
  summary.textContent = running ? "Updating one device at a time." : batch ? "Update batch finished." : "";
  const list = byId("batch-update-peers");
  const rows = (batch?.peers || []).map((peer) => {
    const row = node("li", "");
    const status = node("span", "muted", batchStatus[peer.state] || peer.state);
    row.append(node("strong", "", peer.name), status);
    const version = peer.version || peer.installed;
    const download = peer.state === "preparing" && peer.platform ? updateDownload(peer.platform, peer.installed, peer.version) : null;
    const detail = node("small", "muted");
    if (download) renderDownloadProgress(detail, download);
    else detail.textContent = [version, peer.message].filter(Boolean).join(" · ");
    if (detail.textContent) row.append(detail);
    return row;
  });
  list.replaceChildren(...rows);
}

async function startPeerUpdateBatch(retry) {
  const control = byId(retry ? "batch-update-retry" : "update-online");
  control.disabled = true;
  try {
    const batch = await post("peer-updates", {retry});
    state.data.peerUpdateBatch = batch;
    renderPeerUpdateBatch();
    const dialog = byId("batch-update-dialog");
    if (!dialog.open) dialog.showModal();
  } catch (error) {
    tell(error.message);
  } finally {
    control.disabled = false;
    renderPeerUpdateBatch();
  }
}

byId("check-update").addEventListener("click", async (event) => {
  const button = event.currentTarget;
  const message = byId("update-message");
  byId("install-update").hidden = true;
  button.disabled = true;
  checkingUpdate = true;
  try {
    await post("settings", settingsInput());
    message.textContent = "Checking GitHub Releases…";
    latestUpdate = await api("update");
    message.textContent = latestUpdate.available ? latestUpdate.latest + " is available." : "Croc GUI is up to date.";
    byId("install-update").hidden = !latestUpdate.available;
    byId("install-update").textContent = "Install and restart";
  } catch (error) {
    message.textContent = error.message;
  } finally {
    checkingUpdate = false;
    renderUpdateDownloads();
    button.disabled = false;
  }
});
byId("install-update").addEventListener("click", async (event) => {
  const button = event.currentTarget;
  button.disabled = true;
  installingUpdate = true;
  byId("update-message").textContent = "Downloading and verifying the update…";
  try {
    await post("update/install", {version: latestUpdate.latest});
    byId("update-message").textContent = "Restarting Croc GUI…";
  } catch (error) {
    byId("update-message").textContent = error.message;
    button.disabled = false;
    installingUpdate = false;
    renderUpdateDownloads();
  }
});

async function tick() {
  const errorBox = byId("connection-error");
  try {
    await refreshState();
    errorBox.hidden = state.data.croc;
    errorBox.textContent = state.data.croc ? "" : "The bundled croc executable is missing or has the wrong version.";
  } catch {
    errorBox.hidden = false;
    errorBox.textContent = "Can’t reach the companion. Open Croc GUI again from the tray.";
  }
  setTimeout(tick, 1100);
}

byId("pair-open").addEventListener("click", openPair);
byId("review-invite").addEventListener("click", reviewInvite);
byId("peer-invite").addEventListener("input", () => {
  state.reviewed = null;
  byId("pair-preview").hidden = true;
  byId("pair-permissions").hidden = true;
  byId("review-invite").textContent = "Review invite";
});
byId("copy-invite").addEventListener("click", async () => {
  const input = byId("my-invite");
  try {
    await navigator.clipboard.writeText(input.value);
    tell("Invite copied.");
  } catch {
    input.select();
  }
});
byId("access-open").addEventListener("click", openAccess);
byId("add-my-peers").addEventListener("click", openEnrollment);
byId("enroll-save").addEventListener("click", sendEnrollment);
byId("pair-request").addEventListener("click", () => {
  const peer = selectedPeer();
  const address = byId("pair-address").value.trim();
  pairingAction("request", {id: !address && peer?.status === "nearby" ? peer.id : "", address});
});
byId("make-pair-code").addEventListener("click", () => pairingAction("code", {}));
byId("join-pair").addEventListener("click", () => pairingAction("join", {code: byId("join-pair-code").value}));
byId("copy-pair-code").addEventListener("click", async () => {
  const field = byId("pair-code");
  try { await navigator.clipboard.writeText(field.value); tell("Pairing code copied"); }
  catch { field.select(); tell("Copy the selected pairing code"); }
});
byId("copy-files").addEventListener("click", openCopy);
byId("copy-confirm").addEventListener("click", confirmCopy);
byId("copy-target").addEventListener("change", (event) => { byId("copy-confirm").disabled = !event.target.value; });
byId("access-save").addEventListener("click", () => saveAccess(false));
byId("peer-update-open").addEventListener("click", openPeerUpdate);
byId("peer-update-install").addEventListener("click", installPeerUpdate);
byId("update-online").addEventListener("click", () => startPeerUpdateBatch(false));
byId("update-results").addEventListener("click", () => byId("batch-update-dialog").showModal());
byId("batch-update-retry").addEventListener("click", () => startPeerUpdateBatch(true));
byId("unpair").addEventListener("click", () => saveAccess(true));
byId("settings-open").addEventListener("click", openSettings);
const settingsDialog = byId("settings-dialog");
let pressedSettingsBackdrop = false;
function isSettingsBackdrop(event) {
  if (event.target !== settingsDialog) return false;
  const {left, right, top, bottom} = settingsDialog.getBoundingClientRect();
  return event.clientX < left || event.clientX > right || event.clientY < top || event.clientY > bottom;
}
settingsDialog.addEventListener("pointerdown", (event) => {
  pressedSettingsBackdrop = isSettingsBackdrop(event);
});
settingsDialog.addEventListener("click", (event) => {
  if (pressedSettingsBackdrop && isSettingsBackdrop(event)) settingsDialog.close();
  pressedSettingsBackdrop = false;
});
byId("settings-save").addEventListener("click", () => saveSettings(false));
byId("test-relay").addEventListener("click", () => saveSettings(true));
byId("quit").addEventListener("click", async () => {
  if (!window.confirm("Quit Croc GUI and stop active transfers?")) return;
  try {
    await post("quit");
    byId("settings-dialog").close();
  } catch (error) {
    tell(error.message);
  }
});
byId("refresh").addEventListener("click", () => {
  state.selected.clear();
  loadFolder();
});
byId("browse-home").addEventListener("click", () => goHome());
byId("browse-set-home").addEventListener("click", (event) => {
  if (state.volume) applyBrowserEdit("set-home", {volume: state.volume.id, path: state.path}, event.currentTarget);
});
byId("browse-reset-home").addEventListener("click", (event) => {
  applyBrowserEdit("reset-home", undefined, event.currentTarget);
});
byId("browse-show-hidden").addEventListener("change", (event) => {
  state.showHidden = event.currentTarget.checked;
  if (!state.showHidden) state.selected.clear();
  clearTimeout(findTimer);
  loadFolder();
});
byId("browse-find").addEventListener("input", (event) => findFolder(event.currentTarget.value));
byId("browse-find").addEventListener("keydown", (event) => {
  if (event.key === "Escape" && event.currentTarget.value) {
    event.preventDefault();
    event.currentTarget.value = "";
    findFolder("");
  }
});
byId("go-path-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  const submit = form.querySelector("button");
  submit.disabled = true;
  try {
    await goToPath(byId("go-path").value, true);
  } catch (error) {
    tell(error.message);
  } finally {
    submit.disabled = false;
  }
});
byId("go-path").addEventListener("keydown", (event) => {
  if (event.key === "Escape") {
    event.preventDefault();
    closePathEditor();
    byId("breadcrumbs").lastElementChild?.focus();
  }
});
document.addEventListener("keydown", (event) => {
  if (document.querySelector("dialog[open]") || !online(selectedPeer())) return;
  if (previewFromKey(event)) return;
  if (state.browseProfile && (event.ctrlKey || event.metaKey) && !event.altKey &&
      !event.shiftKey && event.key.toLowerCase() === "f") {
    event.preventDefault();
    byId("browse-find").focus();
    byId("browse-find").select();
    return;
  }
  if (state.native && state.browsePlatform && event.ctrlKey && !event.altKey && event.key.toLowerCase() === "l") {
    event.preventDefault();
    openPathEditor();
  }
  if (event.altKey && !event.ctrlKey && event.key === "ArrowUp" && state.volume &&
      !event.target.matches?.("input, textarea, select, [contenteditable]")) {
    event.preventDefault();
    if (state.path.length) goFolder(state.volume, state.path.slice(0, -1));
    else goFolder(null, []);
  }
});
byId("file-preview-dialog").addEventListener("cancel", (event) => {
  event.preventDefault();
  event.currentTarget.close();
  closePreviewData();
});
byId("file-preview-dialog").addEventListener("close", (event) => {
  if (!event.currentTarget.open) closePreviewData();
});
byId("file-preview-image").addEventListener("error", (event) => {
  if (!activePreview?.url || event.currentTarget.src !== activePreview.url) return;
  event.currentTarget.hidden = true;
  const message = byId("file-preview-message");
  message.textContent = "This image could not be displayed.";
  message.hidden = false;
});
byId("fetch").addEventListener("click", fetchSelection);
async function pickFiles(folder) {
  const peer = selectedPeer();
  if (!online(peer)) return;
  try {
    await post("desktop/pick", {peer: peer.id, folder});
    await refreshState();
  } catch (error) {
    tell(error.message);
  }
}
byId("send-files").addEventListener("click", () => pickFiles(false));
byId("send-folder").addEventListener("click", () => pickFiles(true));
for (const close of document.querySelectorAll("dialog .close")) {
  close.addEventListener("click", () => close.closest("dialog").close());
}
renderDevices();
renderHeader();
renderBrowser();
renderTransfers();
window.crocDesktopNotice = tell;
for (const type of ["dragover", "drop"]) {
  window.addEventListener(type, event => {
    if (!event.dataTransfer?.types.includes("Files")) return;
    event.preventDefault();
    if (type === "drop" && !state.native) tell("Open the Croc GUI desktop window to drop files.");
  });
}
async function startDashboard() {
  try {
    const response = await fetch("/native/token");
    if (response.ok) {
      token = (await response.json()).token;
      state.native = true;
      await import("/wails/runtime.js").catch(() => tell("Drag and drop is unavailable. Use Send files or Send folder."));
    }
  } catch {}
  tick();
}
startDashboard();
