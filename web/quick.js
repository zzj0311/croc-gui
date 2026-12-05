"use strict";

const peer = document.getElementById("quick-peer");
const files = document.getElementById("quick-files");
const message = document.getElementById("quick-message");
let token;
let previous = "";

async function request(path, data) {
  const options = {headers: {Authorization: "Bearer " + token}};
  if (data) {
    options.method = "POST";
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(data);
  }
  const response = await fetch("/api/" + path, options);
  if (!response.ok) throw new Error("Quick Drop is unavailable.");
  if (response.status === 204) return;
  return response.json();
}

async function refreshQuick() {
  try {
    if (!token) token = (await (await fetch("/native/token")).json()).token;
    const [dashboard, quick] = await Promise.all([request("state"), request("desktop/quick")]);
    const online = dashboard.devices.filter((device) => device.paired && ["direct", "relay"].includes(device.status));
    const key = JSON.stringify(online.map(({id, name}) => [id, name]));
    if (key !== previous) {
      peer.replaceChildren(new Option(online.length ? "Choose a device" : "No online paired devices", ""));
      for (const device of online) peer.add(new Option(device.name, device.id));
      peer.disabled = online.length === 0;
      previous = key;
    }
    peer.value = quick.peer;
    files.replaceChildren(...quick.files.map((name) => {
      const item = document.createElement("li");
      item.textContent = name;
      return item;
    }));
    message.textContent = quick.message;
  } catch (error) {
    message.textContent = error.message;
  }
}
window.refreshQuickDrop = refreshQuick;
document.getElementById("quick-close").addEventListener("click", async () => {
  try {
    await request("desktop/quick/hide", {});
  } catch (error) {
    message.textContent = error.message;
  }
});
peer.addEventListener("change", async () => {
  try {
    await request("desktop/quick", {peer: peer.value});
    await refreshQuick();
  } catch (error) {
    message.textContent = error.message;
  }
});
async function tickQuick() {
  await refreshQuick();
  setTimeout(tickQuick, 750);
}
tickQuick();
