// Session, polling and page state.
import { h, patch } from "./dom.js";
import { ago, duration, time } from "./format.js";
import { drawMap, related, Seats } from "./map.js";
import * as panels from "./panels.js";
import { bounds, drawTimeline, nearest } from "./timeline.js";

const root = document.getElementById("app");
const maxSamples = 3600;
const windows = [[5, "5 min"], [15, "15 min"], [60, "1 h"]];
const themes = ["system", "light", "dark"];

const page = {
  token: null, problem: null, connection: "connecting", since: null, clock: 0, seq: 0, view: null, samples: [], events: [],
  watched: 1000, hidden: 5000, failures: 0,
  selection: null, pinned: null, cursor: null, minutes: 5, layout: null, sort: { key: "project", down: false },
  allLimits: false, allEvents: false, table: false, theme: "system",
};
const seats = new Seats();

const store = {
  get(key) { try { return sessionStorage.getItem(`goplsd-${key}`); } catch { return null; } },
  set(key, value) { try { sessionStorage.setItem(`goplsd-${key}`, value); } catch { /* The page also works without storage. */ } },
};

async function openSession() {
  const code = new URLSearchParams(location.hash.slice(1)).get("code");
  if (code) {
    history.replaceState(null, "", location.pathname);
    const reply = await fetch("api/session", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ code }) }).catch(() => null);
    if (reply?.ok) {
      page.token = (await reply.json()).token;
      store.set("token", page.token);
      return;
    }
    if (!store.get("token")) {
      page.problem = reply ? "used" : "ended";
      return;
    }
  }
  page.token = store.get("token");
  if (!page.token) page.problem = "link";
}

let timer = 0;
let polling = false;

async function poll() {
  clearTimeout(timer);
  if (polling || page.problem) return;
  polling = true;
  const hidden = document.hidden;
  try {
    const reply = await fetch(`api/state?after=${page.seq}${hidden ? "&hidden=1" : ""}`, { headers: { Authorization: `Bearer ${page.token}` }, signal: AbortSignal.timeout(10000) });
    if (reply.status === 401) page.problem = "link";
    else if (reply.ok) accept(await reply.json());
    page.failures = reply.ok ? 0 : page.failures + 1;
  } catch {
    page.failures++;
  }
  if (page.failures >= 3) page.problem = "ended";
  polling = false;
  if (!hidden) render();
  if (!page.problem) timer = setTimeout(poll, hidden ? page.hidden : page.watched);
}

function accept(update) {
  if (update.restarted || page.seq === 0) {
    page.samples = [];
    page.events = [];
  }
  const stamp = (item) => ({ ...item, time: Date.parse(item.at) });
  page.samples = [...page.samples, ...update.samples.map(stamp)].slice(-maxSamples);
  page.events = [...page.events, ...update.events.map(stamp)].slice(-500);
  page.seq = update.seq;
  page.connection = update.connection;
  page.since = update.since;
  page.clock = Date.parse(update.now);
  page.watched = update.watchedMillis;
  page.hidden = update.hiddenMillis;
  page.view = update.view;
  // A large installation reads better as a list. The choice stays after that.
  if (page.view && page.layout === null) page.layout = page.view.contexts.length + page.view.projects.length > 40 ? "list" : "map";
}

const problems = {
  link: ["Open this view from the terminal", "It needs the link that the command prints, and each link works once. Run this for a new one:"],
  used: ["This link was already used", "Each link works once. Run this for a new one:"],
  ended: ["This view has ended", "The dashboard command is no longer running. It also stops by itself after five minutes without an open page. Run this to open a new view:"],
};

const connections = {
  connecting: ["Connecting", "Reading the first sample."],
  disconnected: ["No connection to the service", ""],
  unsupported: ["The running service is older than this command", "It does not report the data that this view needs. Restart it with the same goplsd version."],
};

function status() {
  const live = page.connection === "live" && !page.problem;
  const view = page.view;
  const late = live && view && page.clock - Date.parse(view.sampledAt) > 5 * page.watched && !document.hidden;
  const text = page.problem ? "Ended" : live ? (late ? "Slow to answer" : "Live") : connections[page.connection][0];
  return h("header", { key: "top", class: "top" },
    h("div", { class: "brand" }, h("svg", { viewBox: "0 0 32 32", width: 26, height: 26, "aria-hidden": "true" }, h("path", { d: "M4 8h20M4 16h20M4 24h20", class: "brand-line" }), h("path", { d: "M24 5v22", class: "brand-trunk" })), h("span", {}, "goplsd")),
    h("p", { class: `connection ${live && !late ? "live" : "lost"}`, role: "status" }, h("b", {}, text)),
    view && h("p", { class: "sampled" }, `Sampled ${time(view.sampledAt)}, ${ago(view.sampledAt, page.clock)}. Service running for ${duration(Date.parse(view.sampledAt) - Date.parse(view.startedAt))}.`),
    h("button", { type: "button", class: "quiet theme", "data-action": "theme" }, `Theme: ${page.theme}`));
}

function banner() {
  if (page.problem) {
    const [title, text] = problems[page.problem];
    return h("section", { key: "problem", class: "notice", role: "alert" }, h("h1", {}, title), h("p", {}, text), h("p", {}, h("code", {}, "goplsd dashboard --open")));
  }
  if (page.connection === "live") return null;
  const [title, text] = connections[page.connection];
  const lost = page.connection === "disconnected";
  return h("section", { key: "problem", class: "notice", role: lost ? "alert" : "status" }, h("h1", {}, title),
    h("p", {}, lost ? (page.view ? `Everything below is from ${time(page.view.sampledAt)} and may be out of date. This page continues as soon as the service is back. If it does not come back by itself, start it:` : "No goplsd service answers for this user. This page continues as soon as one starts:") : text),
    lost && h("p", {}, h("code", {}, "goplsd serve")));
}

function toggle(label, options, current, action) {
  return h("div", { class: "toggle", role: "group", "aria-label": label }, options.map(([value, name]) => h("button", { type: "button", "data-action": action, "data-value": String(value), "aria-pressed": String(value === current) }, name)));
}

function busyContexts() {
  const last = page.samples[page.samples.length - 1];
  return new Set((last?.busy ?? []).map((b) => b.contextId));
}

function activity() {
  if (!page.selection?.projectId) return [];
  const result = [];
  page.samples.forEach((s, i) => {
    if (!s.busy?.some((b) => (page.selection.kind === "project" ? b.projectId === page.selection.projectId : b.contextId === page.selection.id))) return;
    result.push([page.samples[i - 1]?.time ?? s.time - 1000, s.time]);
  });
  return result;
}

function empty() {
  return h("section", { key: "empty", class: "notice" }, h("p", {}, "Open a Go project from an editor or an agent that uses goplsd, or register one yourself:"), h("p", {}, h("code", {}, "goplsd project add --root PATH")));
}

function render() {
  document.documentElement.dataset.theme = page.theme;
  const view = page.view;
  if (page.selection && view) page.selection = resolve(page.selection.kind, page.selection.id) ?? page.selection;
  const padding = getComputedStyle(root);
  const width = Math.max(root.clientWidth - parseFloat(padding.paddingLeft) - parseFloat(padding.paddingRight), 300);
  const wide = width >= 1080;
  const content = [status(), banner()];
  document.title = view && !page.problem ? `${view.warnings.length ? `(${view.warnings.length}) ` : ""}goplsd` : "goplsd";
  if (view) {
    const inspecting = page.pinned !== null ? panels.inspectMoment(view, page.samples, page.events, page.pinned) : page.selection ? panels.inspectSelection(view, page.selection, page.clock) : null;
    const main = wide && inspecting ? width - 372 : width;
    const last = page.samples[page.samples.length - 1];
    const layout = main < 720 ? "list" : page.layout;
    const now = page.connection === "live" ? page.clock : last?.time ?? page.clock;
    // A short history fills the width instead of a corner.
    const from = Math.max(now - page.minutes * 60e3, Math.min(page.samples[0]?.time ?? now, now - 60e3));
    page.axis = { from, to: now, width: main };
    const shape = view.projects.length + view.contexts.length === 0 ? empty() :
      layout === "map" ? h("div", { class: "map-scroll" }, drawMap(view, seats, main, page.selection, busyContexts())) :
        panels.list(view, page.sort, page.selection, related(view, page.selection), page.clock);
    const stale = page.connection !== "live" || page.problem;
    content.push(h("main", { key: "main", class: stale ? "stale" : "" },
      h("h1", { class: "headline" }, panels.headline(view)),
      panels.warnings(view),
      h("div", { class: `desk${wide && inspecting ? " split" : ""}` },
        h("div", { class: "work" },
          h("section", { key: "map", class: "shape" }, h("div", { class: "bar" }, h("h2", {}, "Who uses what"), main >= 720 && toggle("Layout", [["map", "Map"], ["list", "List"]], page.layout, "layout")), shape,
            view.truncated && h("p", { class: "note" }, "More projects are registered than this view lists. Use goplsd project list to page through all of them.")),
          h("section", { key: "timeline", id: "timeline" }, h("div", { class: "bar" }, h("h2", {}, "Over time"), page.selection?.projectId && h("p", { class: "note" }, "Shaded: the selection had requests."), toggle("Time range", windows, page.minutes, "minutes")),
            drawTimeline({ samples: page.samples, events: page.selection?.projectId ? page.events.filter((e) => !e.projectId || e.projectId === page.selection.projectId) : page.events, view, width: main, from, to: now, cursor: page.cursor, pinned: page.pinned, highlight: activity(), tableOpen: page.table }))),
        inspecting && h("aside", { key: "inspector", class: "inspector", "aria-label": "Details" }, inspecting)),
      h("div", { class: "columns" },
        h("div", {}, panels.changes(page.events, page.selection, page.clock, page.allEvents), panels.sharing(view)),
        h("div", {}, panels.limits(view, page.allLimits), panels.processes(view, { daemon: last?.daemonCpu, helpers: last?.helperCpu, backend: last?.backendCpu }), panels.latency(view)))));
  }
  patch(root, content.filter(Boolean));
}

// successor finds the checkout that was opened again after the selected one
// was released.
function successor(view, id) {
  const old = page.selection;
  if (old?.id !== id || old.mode === "editor") return undefined;
  return view.contexts.find((c) => c.checkoutId === old.checkoutId && c.mode === old.mode);
}

function resolve(kind, id) {
  const view = page.view;
  if (kind === "project") return { kind, id, projectId: id };
  if (kind === "context") {
    const context = view.contexts.find((c) => c.id === id) ?? successor(view, id);
    return context && { kind, id: context.id, projectId: context.projectId, checkoutId: context.checkoutId, mode: context.mode };
  }
  return { kind, id };
}

function select(target) {
  const [kind, id] = target.split(/:(.*)/s);
  page.pinned = null;
  page.selection = page.selection?.id === id && page.selection.kind === kind ? null : resolve(kind, id) ?? null;
  render();
  showDetails();
}

// The details open below the charts in a narrow window, so go there.
function showDetails() {
  const title = document.querySelector("[data-inspector-title]");
  if (title && !document.querySelector(".desk.split")) title.focus();
}

function pin(at) {
  page.pinned = at;
  page.cursor = null;
  render();
  showDetails();
}

function step(direction, event) {
  const shown = page.samples.filter((s) => s.time >= page.axis.from && s.time <= page.axis.to);
  if (shown.length === 0) return;
  const current = nearest(shown, page.cursor ?? page.pinned ?? shown[shown.length - 1].time);
  const index = Math.min(Math.max(shown.indexOf(current) + direction * (event.shiftKey ? 10 : 1), 0), shown.length - 1);
  page.cursor = shown[index].time;
  render();
}

function timeAt(event) {
  const surface = event.target.closest?.("[data-timeline]");
  if (!surface || !page.axis) return null;
  const { left, inner } = bounds(page.axis.width);
  const part = (event.clientX - surface.getBoundingClientRect().left - left) / inner;
  if (part < 0 || part > 1.01) return null;
  return page.axis.from + part * (page.axis.to - page.axis.from);
}

const actions = {
  theme() {
    page.theme = themes[(themes.indexOf(page.theme) + 1) % themes.length];
    store.set("theme", page.theme);
  },
  layout(value) { page.layout = value; },
  minutes(value) { page.minutes = Number(value); },
  limits() { page.allLimits = !page.allLimits; },
  events() { page.allEvents = !page.allEvents; },
  deselect() { page.selection = null; },
  unpin() { page.pinned = null; },
};

document.addEventListener("click", (event) => {
  const target = event.target.closest("[data-select],[data-action],[data-sort],[data-time]");
  if (target?.dataset.select) return select(target.dataset.select);
  if (target?.dataset.time) return pin(Number(target.dataset.time));
  if (target?.dataset.sort) {
    page.sort = { key: target.dataset.sort, down: page.sort.key === target.dataset.sort && !page.sort.down };
    return render();
  }
  if (target?.dataset.action) {
    actions[target.dataset.action](target.dataset.value);
    return render();
  }
  const at = timeAt(event);
  if (at !== null) {
    const sample = nearest(page.samples, at);
    if (sample) pin(sample.time);
  }
});

document.addEventListener("keydown", (event) => {
  if (event.key === "Escape") {
    if (page.cursor !== null) page.cursor = null;
    else if (page.pinned !== null) page.pinned = null;
    else page.selection = null;
    return render();
  }
  const element = event.target;
  if ((event.key === "Enter" || event.key === " ") && element.matches?.("g[data-select]")) {
    event.preventDefault();
    return select(element.dataset.select);
  }
  if (!element.matches?.("[data-timeline]")) return;
  if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
    event.preventDefault();
    step(event.key === "ArrowLeft" ? -1 : 1, event);
  } else if (event.key === "Enter" && page.cursor !== null) {
    pin(page.cursor);
  }
});

document.addEventListener("pointermove", (event) => {
  const at = timeAt(event);
  if (at === null && page.cursor === null) return;
  if (at === null && document.activeElement?.matches("[data-timeline]")) return;
  page.cursor = at;
  requestRender();
});

document.addEventListener("toggle", (event) => {
  if (event.target.dataset?.details !== "table" || event.target.open === page.table) return;
  page.table = event.target.open;
  render();
}, true);

let frame = 0;
function requestRender() {
  if (!frame) frame = requestAnimationFrame(() => { frame = 0; render(); });
}

document.addEventListener("visibilitychange", () => { if (!document.hidden) poll(); });
new ResizeObserver(requestRender).observe(root);

page.theme = themes.includes(store.get("theme")) ? store.get("theme") : "system";
await openSession();
render();
poll();
