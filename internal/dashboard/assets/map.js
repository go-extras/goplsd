// The map: clients on the left, checkouts in the middle, and the analysis
// they share on the right.
import { h } from "./dom.js";
import { count, plural } from "./format.js";
import { glyph, modes, states } from "./state.js";

const clientRow = 30;
const stopRow = 58;
const headRow = 30;
const projectGap = 20;

// Seats remembers where projects, checkouts and clients were drawn, so a new
// one joins at the end and nothing trades places.
export class Seats {
  constructor() {
    this.order = new Map();
    this.next = 0;
  }
  sort(items, name) {
    const seat = (item) => {
      // A checkout that is opened again returns to its place.
      const key = item.checkoutId && item.mode !== "editor" ? `${name}:${item.checkoutId}:${item.mode}` : `${name}:${item.id}`;
      if (!this.order.has(key)) this.order.set(key, this.next++);
      return this.order.get(key);
    };
    return items.map((item) => [seat(item), item]).sort((a, b) => a[0] - b[0]).map(([, item]) => item);
  }
}

export function layout(view, seats, width) {
  const clientX = 190;
  const stopX = Math.round(Math.max(clientX + 90, Math.min(width * 0.34, 420)));
  const trunkX = Math.max(stopX + 250, width - 260);
  const projects = [];
  const stops = new Map();
  const placed = new Map();
  let y = 42;
  const known = new Set(view.projects.map((p) => p.id));
  const listed = [...view.projects];
  for (const c of view.contexts) {
    if (known.has(c.projectId)) continue;
    known.add(c.projectId);
    listed.push({ id: c.projectId, name: c.project, state: c.phase });
  }
  const clients = seats.sort(view.clients, "client");
  for (const project of seats.sort(listed, "project")) {
    const contexts = seats.sort(view.contexts.filter((c) => c.projectId === project.id), "context");
    const top = y;
    y += headRow;
    const rows = contexts.length > 0 ? contexts : [null];
    for (const context of rows) {
      const guests = context ? clients.filter((c) => c.contexts[0] === context.id) : [];
      const height = Math.max(stopRow, guests.length * clientRow + 16);
      const center = y + height / 2;
      stops.set(context?.id ?? project.id, { context, project, x: stopX, y: center });
      guests.forEach((client, i) => placed.set(client.id, { client, x: clientX, y: center + (i - (guests.length - 1) / 2) * clientRow }));
      y += height;
    }
    projects.push({ project, contexts, top, bottom: y });
    y += projectGap;
  }
  const edges = [];
  for (const { client, x, y: from } of placed.values()) {
    for (const id of client.contexts) {
      const stop = stops.get(id);
      if (stop) edges.push({ id: `${client.id}>${id}`, client: client.id, context: id, project: stop.project.id, x, y: from, toX: stop.x, toY: stop.y });
    }
  }
  const trunks = [];
  for (const [kind, x] of [["core", trunkX], ["index", trunkX + 26]]) {
    const members = [...stops.values()].filter((s) => s.context && (s.context.mode === "index") === (kind === "index") && s.context.phase !== "failed");
    if (members.length === 0) continue;
    const ys = members.map((s) => s.y);
    trunks.push({ kind, x, top: Math.min(...ys) - 16, bottom: Math.max(...ys) + 16, checkouts: new Set(members.map((s) => s.context.checkoutId)).size });
  }
  return { width, height: Math.max(y - projectGap + 14, 120), clientX, stopX, trunkX, projects, stops, clients: [...placed.values()], edges, trunks };
}

// related returns the IDs that belong to a selection, or null when nothing is
// selected and everything counts.
export function related(view, selection) {
  if (!selection) return null;
  const ids = new Set([selection.id]);
  const contexts = view.contexts.filter((c) =>
    selection.kind === "project" ? c.projectId === selection.id : selection.kind === "context" ? c.id === selection.id : view.clients.some((k) => k.id === selection.id && k.contexts.includes(c.id)));
  for (const c of contexts) {
    ids.add(c.id);
    ids.add(c.projectId);
  }
  for (const client of view.clients) if (client.contexts.some((id) => contexts.some((c) => c.id === id))) ids.add(client.id);
  return ids;
}

export function drawMap(view, seats, width, selection, busy) {
  const plan = layout(view, seats, width);
  const focus = related(view, selection);
  const dim = (...ids) => (focus && !ids.every((id) => focus.has(id)) ? " dim" : "");
  const trunkOf = (mode) => plan.trunks.find((t) => t.kind === (mode === "index" ? "index" : "core"));
  const parts = [];
  for (const { project, top, bottom } of plan.projects) {
    parts.push(h("g", { key: `p-${project.id}`, class: `project${dim(project.id)}` },
      h("path", { class: "project-rule", d: `M${plan.stopX - 30} ${top}V${bottom}` }),
      h("g", { class: "hit", tabindex: 0, role: "button", "data-select": `project:${project.id}`, "aria-pressed": String(selection?.id === project.id), "aria-label": `Project ${project.name}, ${states[project.state]?.label ?? project.state}` },
        h("rect", { x: plan.stopX - 24, y: top, width: 220, height: 24, class: "hit-area" }),
        h("text", { x: plan.stopX - 16, y: top + 17, class: "project-name" }, clip(project.name, 30)))));
  }
  for (const edge of plan.edges) {
    const middle = (edge.x + edge.toX) / 2;
    const active = busy.has(edge.context) && view.contexts.find((c) => c.id === edge.context)?.clients === 1;
    parts.push(h("path", { key: `e-${edge.id}`, class: `track${active ? " busy" : ""}${dim(edge.client, edge.context)}`, d: `M${edge.x} ${edge.y}C${middle} ${edge.y} ${middle} ${edge.toY} ${edge.toX} ${edge.toY}` }));
  }
  for (const stop of plan.stops.values()) {
    if (!stop.context) continue;
    const trunk = trunkOf(stop.context.mode);
    if (!trunk || stop.context.phase === "failed") continue;
    const weight = Math.min(2 + stop.context.clients, 7);
    parts.push(h("path", { key: `l-${stop.context.id}`, class: `track line ${trunk.kind}${busy.has(stop.context.id) ? " busy" : ""}${stop.context.phase === "analyzing" ? " loading" : ""}${dim(stop.context.id)}`, d: `M${stop.x} ${stop.y}H${trunk.x}`, "stroke-width": weight }));
  }
  for (const trunk of plan.trunks) {
    parts.push(h("path", { key: `t-${trunk.kind}`, class: `trunk ${trunk.kind}`, d: `M${trunk.x} ${trunk.top}V${trunk.bottom}` }));
    if (trunk.kind === "index") parts.push(h("path", { key: "t-index-inner", class: "trunk index-inner", d: `M${trunk.x} ${trunk.top}V${trunk.bottom}` }));
  }
  for (const stop of plan.stops.values()) {
    const { context, project } = stop;
    const id = context?.id ?? project.id;
    const state = context?.phase ?? project.state;
    const name = context ? clip(context.worktree, 26) : (states[state]?.label ?? state);
    const facts = context ? stopFacts(context) : projectFacts(project);
    parts.push(h("g", { key: `s-${id}`, class: `stop hit${dim(id)}`, style: { transform: `translate(${stop.x}px, ${stop.y}px)` }, tabindex: 0, role: "button", "data-select": context ? `context:${id}` : `project:${id}`, "aria-pressed": String(selection?.id === id),
      "aria-label": context ? `Checkout ${context.worktree} of ${project.name}, ${states[state]?.label}, ${modes[context.mode]}, ${plural(context.clients, "client")}` : `${project.name}, ${states[state]?.label}` },
      h("rect", { x: -14, y: -24, width: 240, height: 48, class: "hit-area" }),
      h("circle", { r: 10, class: "stop-back" }), glyph(state),
      h("text", { x: 18, y: -9, class: "stop-name" }, name),
      h("text", { x: 18, y: 20, class: "stop-facts" }, facts)));
  }
  for (const { client, x, y } of plan.clients) {
    parts.push(h("g", { key: `c-${client.id}`, class: `client hit${dim(client.id)}`, style: { transform: `translate(${x}px, ${y}px)` }, tabindex: 0, role: "button", "data-select": `client:${client.id}`, "aria-pressed": String(selection?.id === client.id), "aria-label": `${client.name}, connected to ${plural(client.contexts.length, "checkout")}` },
      h("rect", { x: -170, y: -13, width: 182, height: 26, class: "hit-area" }),
      h("text", { x: -14, y: 4, "text-anchor": "end", class: "client-name" }, clip(client.name, 22)),
      client.kind === "editor" ? h("rect", { x: -5, y: -5, width: 10, height: 10, rx: 2, class: "client-mark" }) : h("circle", { r: 5, class: "client-mark" })));
  }
  plan.trunks.forEach((trunk) => parts.push(trunkLabel(trunk, view, plan)));
  return h("svg", { class: "map", viewBox: `0 0 ${plan.width} ${plan.height}`, width: plan.width, height: plan.height, role: "group", "aria-label": "Clients, checkouts and the analysis they share" },
    h("text", { key: "h1", x: plan.clientX, y: 24, "text-anchor": "end", class: "column" }, "Clients"),
    h("text", { key: "h2", x: plan.stopX - 16, y: 24, class: "column" }, "Projects and checkouts"),
    plan.trunks.length > 0 && h("text", { key: "h3", x: plan.trunkX - 5, y: 24, class: "column" }, "Shared analysis"),
    parts);
}

function trunkLabel(trunk, view, plan) {
  const core = trunk.kind === "core";
  const both = plan.trunks.length > 1;
  const x = plan.trunkX + (both ? 50 : 24);
  const shared = view.shared;
  const title = core ? (view.embedded ? "One shared engine" : "gopls backends") : "Saved-file index";
  const lines = [`serves ${plural(trunk.checkouts, "checkout")}`];
  if (shared && core) lines.push(`${count(shared.checks)} packages checked`, `${count(shared.reused)} reused from another`, "checkout instead");
  if (shared && !core) lines.push(`${count(shared.indexChecks)} packages checked`, `${count(shared.indexReused)} read from the index`);
  // Each label sits beside its line. With two lines they share the height.
  const height = 20 + lines.length * 18;
  const middle = (trunk.top + trunk.bottom) / 2;
  const [low, high] = both ? (core ? [40, plan.height / 2] : [plan.height / 2 + 10, plan.height]) : [30, plan.height];
  const top = Math.min(Math.max(middle - height / 2, low), Math.max(high - height, low));
  return h("g", { key: `tl-${trunk.kind}`, class: "trunk-label" },
    both && h("path", { class: `trunk-key ${trunk.kind}`, d: `M${x} ${top - 2}h26` }),
    h("text", { x, y: top + 16, class: "trunk-name" }, title),
    lines.map((line, i) => h("text", { x, y: top + 35 + i * 18, class: "stop-facts" }, line)));
}

function stopFacts(context) {
  const words = [states[context.phase]?.label ?? context.phase];
  if (context.mode !== "engine") words.push(modes[context.mode]);
  else if (context.branch) words.push(`branch ${clip(context.branch, 18)}`);
  return words.join(", ");
}

function projectFacts(project) {
  if (project.state === "waiting") return "no client has asked for it";
  if (project.failure) return clip(project.failure.message, 38);
  return project.state === "released" ? "no analysis is held now" : "";
}

function clip(text, length) {
  return text.length > length ? `${text.slice(0, length - 1)}…` : text;
}
