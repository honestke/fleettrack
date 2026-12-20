// FleetTrack dashboard. Plain JavaScript, no build step. All data is inserted
// with textContent, never innerHTML, so names and alert text cannot inject markup.
"use strict";

const TOKEN_KEY = "fleettrack.token";
const $ = (id) => document.getElementById(id);

let token = sessionStorage.getItem(TOKEN_KEY);
let map;
const vehicles = new Map(); // id → { info, state, marker }
let socket;
let retry = 1000;

async function api(path, opts = {}) {
  const res = await fetch(path, {
    ...opts,
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json", ...(opts.headers || {}) },
  });
  if (res.status === 401) {
    signOut("Your token was refused. It may have been revoked.");
    throw new Error("unauthorized");
  }
  if (!res.ok) throw new Error(`${res.status} ${path}`);
  return res.status === 204 ? null : res.json();
}

function el(tag, opts = {}, ...children) {
  const node = document.createElement(tag);
  if (opts.className) node.className = opts.className;
  if (opts.text !== undefined) node.textContent = opts.text;
  if (opts.type) node.type = opts.type;
  for (const c of children) node.append(c);
  return node;
}

function ago(iso) {
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 60) return `${Math.round(s)}s ago`;
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  return `${Math.round(s / 3600)} h ago`;
}

function status(v) {
  if (!v.state?.last) return "idle";
  if (v.state.offline) return "offline";
  return v.state.last.speedKmh > 3 ? "moving" : "idle";
}

function icon(kind) {
  return L.divIcon({ className: "", html: `<div class="vmarker ${kind}"></div>`, iconSize: [14, 14] });
}

function renderVehicle(v) {
  const last = v.state?.last;
  if (!last) return;
  const ll = [last.lat, last.lon];
  const label = `${v.info.plate} · ${Math.round(last.speedKmh)} km/h`;
  if (!v.marker) {
    v.marker = L.marker(ll, { icon: icon(status(v)), title: v.info.plate }).addTo(map);
    v.marker.bindTooltip(label);
  } else {
    v.marker.setLatLng(ll);
    v.marker.setIcon(icon(status(v)));
    v.marker.setTooltipContent(label);
  }
}

function renderList() {
  const list = $("vehicles");
  list.replaceChildren();
  let moving = 0;
  let offline = 0;
  const sorted = [...vehicles.values()].sort((a, b) => a.info.plate.localeCompare(b.info.plate));
  for (const v of sorted) {
    const st = status(v);
    if (st === "moving") moving++;
    if (st === "offline") offline++;
    const last = v.state?.last;
    const meta = last ? `${st} · ${Math.round(last.speedKmh)} km/h · ${ago(last.receivedAt)}` : "no signal yet";
    const btn = el("button", { type: "button" }, el("span", { text: v.info.plate }), el("span", { className: "meta", text: meta }));
    btn.addEventListener("click", () => last && map.setView([last.lat, last.lon], 16));
    list.append(el("li", {}, btn));
  }
  if (!sorted.length) list.append(el("li", { className: "empty", text: "No vehicles yet. Add them through the API." }));
  $("stat-total").textContent = sorted.length;
  $("stat-moving").textContent = moving;
  $("stat-offline").textContent = offline;
}

async function loadAlerts() {
  const alerts = await api("/v1/alerts?open=true");
  const list = $("alerts");
  list.replaceChildren();
  for (const a of alerts.slice(0, 30)) {
    const ack = el("button", { className: "ack", type: "button", text: "Acknowledge" });
    ack.addEventListener("click", async () => {
      await api(`/v1/alerts/${encodeURIComponent(a.id)}/ack`, { method: "POST" });
      loadAlerts();
    });
    list.append(el("li", { className: a.kind }, el("span", { text: a.message }), el("span", { className: "meta", text: ago(a.at) }), ack));
  }
  if (!alerts.length) list.append(el("li", { className: "empty", text: "Nothing needs attention." }));
}

function connectLive() {
  const proto = location.protocol === "https:" ? "wss" : "ws";
  socket = new WebSocket(`${proto}://${location.host}/v1/live`);
  socket.addEventListener("open", () => socket.send(JSON.stringify({ token })));
  socket.addEventListener("message", (msg) => {
    const e = JSON.parse(msg.data);
    if (e.type === "ready") {
      $("live").textContent = "live";
      $("live").className = "pill on";
      retry = 1000;
    } else if (e.type === "position") {
      const v = vehicles.get(e.data.vehicleId);
      if (!v) return;
      v.state = { ...(v.state || {}), last: e.data, offline: false };
      renderVehicle(v);
      renderList();
    } else if (e.type === "alert") {
      loadAlerts();
    }
  });
  socket.addEventListener("close", () => {
    $("live").textContent = "reconnecting…";
    $("live").className = "pill off";
    if (token) setTimeout(connectLive, (retry = Math.min(retry * 2, 30000)));
  });
}

async function start() {
  $("signin").hidden = true;
  $("app").hidden = false;
  if (!map) {
    map = L.map("map").setView([-1.2864, 36.8172], 12); // Nairobi
    L.tileLayer("https://tile.openstreetmap.org/{z}/{x}/{y}.png", {
      maxZoom: 19,
      attribution: "&copy; OpenStreetMap contributors",
    }).addTo(map);
  }
  const [list, states] = await Promise.all([api("/v1/vehicles"), api("/v1/live/state")]);
  vehicles.clear();
  for (const info of list) vehicles.set(info.id, { info, state: null, marker: null });
  for (const st of states) {
    const v = vehicles.get(st.vehicleId);
    if (v) v.state = st;
  }
  vehicles.forEach(renderVehicle);
  renderList();
  await loadAlerts();
  connectLive();
  setInterval(renderList, 15000); // keep "x min ago" fresh
}

function signOut(message = "") {
  token = null;
  sessionStorage.removeItem(TOKEN_KEY);
  if (socket) socket.close();
  $("app").hidden = true;
  $("signin").hidden = false;
  $("signin-error").textContent = message;
}

$("signin-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  token = $("token").value.trim();
  $("token").value = "";
  sessionStorage.setItem(TOKEN_KEY, token);
  $("signin-error").textContent = "";
  try {
    await start();
  } catch (err) {
    if (err.message !== "unauthorized") signOut("Could not reach the server.");
  }
});
$("signout").addEventListener("click", () => signOut());

if (token) start().catch(() => {});
