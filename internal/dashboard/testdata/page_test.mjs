// Checks for the page code that needs no browser. Run by TestPageCode.
import assert from "node:assert/strict";
import test from "node:test";
import { bytes, duration, percent, range } from "../assets/format.js";
import { layout, related, Seats } from "../assets/map.js";
import { changes, headline, inspectMoment, listRows, sortRows } from "../assets/panels.js";
import { ceiling, clusters, missing, nearest, segments } from "../assets/timeline.js";

const context = (id, projectId, more = {}) => ({ id, checkoutId: id, projectId, project: projectId, worktree: id, mode: "engine", phase: "fresh", clients: 1, ...more });
const view = (projects, contexts, clients) => ({
  embedded: true, warnings: [], shared: null, system: {}, processes: [], contexts,
  projects: projects.map((id) => ({ id, name: id, state: contexts.some((c) => c.projectId === id) ? "fresh" : "waiting" })),
  clients: clients.map(([id, ...ids]) => ({ id, name: id, kind: "agent", contexts: ids })),
});
const text = (node) => (typeof node === "object" ? node.children.map(text).join("") : String(node));

test("histogram ranges are exact", () => {
  assert.equal(range({ over: 0, upTo: 1 }), "up to 1 ms");
  assert.equal(range({ over: 500, upTo: 2000 }), "500 ms to 2 s");
  assert.equal(range({ over: 60000, upTo: null }), "over 60 s");
});

test("values keep their units", () => {
  assert.equal(bytes(null), "not available");
  assert.equal(bytes(1023), "1,023 B");
  assert.equal(bytes(1536), "1.5 KiB");
  assert.equal(bytes(87 * 2 ** 20), "87 MiB");
  assert.equal(duration(3 * 3600e3 + 120e3), "3 h 2 min");
  assert.equal(percent(0.001), "under 1%");
});

test("a new client or project moves nobody else to another seat", () => {
  const seats = new Seats();
  const before = layout(view(["b", "c"], [context("b1", "b")], [["x", "b1"]]), seats, 1200);
  const after = layout(view(["a", "b", "c"], [context("b1", "b"), context("b0", "b")], [["w", "b1"], ["x", "b1"]]), seats, 1200);
  assert.deepEqual(before.projects.map((p) => p.project.id), ["b", "c"]);
  assert.deepEqual(after.projects.map((p) => p.project.id), ["b", "c", "a"]);
  assert.deepEqual(after.projects[0].contexts.map((c) => c.id), ["b1", "b0"]);
  assert.deepEqual(after.clients.map((c) => c.client.id), ["x", "w"]);
});

test("a client of two checkouts is drawn once with two lines", () => {
  const plan = layout(view(["a"], [context("a1", "a"), context("a2", "a")], [["x", "a1", "a2"], ["y", "a1"]]), new Seats(), 1200);
  assert.equal(plan.clients.length, 2);
  assert.deepEqual(plan.edges.map((e) => e.id).sort(), ["x>a1", "x>a2", "y>a1"]);
});

test("sessions of one checkout count as one", () => {
  const v = view(["a", "b"], [context("a1", "a"), context("e1", "a", { checkoutId: "a1", mode: "editor" }), context("b1", "b", { phase: "failed" })], [["x", "a1"], ["y", "e1"]]);
  const plan = layout(v, new Seats(), 1200);
  assert.equal(plan.trunks.length, 1);
  assert.equal(plan.trunks[0].checkouts, 1);
  assert.match(headline(v), /2 clients use 1 checkout through one engine/);
});

test("a selection keeps its clients and checkouts", () => {
  const v = view(["a", "b"], [context("a1", "a"), context("b1", "b")], [["x", "a1"], ["y", "b1"]]);
  assert.deepEqual([...related(v, { kind: "project", id: "a" })].sort(), ["a", "a1", "x"]);
  assert.deepEqual([...related(v, { kind: "client", id: "y" })].sort(), ["b", "b1", "y"]);
  assert.equal(related(v, null), null);
});

test("an unopened project stays in the list and never looks ready", () => {
  const v = view(["a", "b"], [context("a1", "a")], []);
  const rows = listRows(v);
  assert.deepEqual(rows.map((r) => r.phase), ["fresh", "waiting"]);
  assert.deepEqual(sortRows(rows, "project", true).map((r) => r.project), ["b", "a"]);
  assert.match(headline(v), /^1 of 2 projects is analyzed\./);
  assert.match(headline(view([], [], [])), /No projects are registered yet/);
});

test("a gap or an unknown value breaks the line and a spike survives", () => {
  const samples = [{ time: 0, v: 1 }, { time: 1, v: 9 }, { time: 2, v: 2 }, { time: 100, v: 3, gap: true }, { time: 200, v: null }, { time: 300, v: 4 }];
  const runs = segments(samples, "v", (at) => at / 10);
  assert.deepEqual(runs, [[[0, 9]], [[10, 3]], [[30, 4]]]);
});

test("a failed checkout does not hide an open one of its project", () => {
  const v = view(["a"], [context("a1", "a"), context("a2", "a", { phase: "failed" })], [["x", "a1"]]);
  v.projects[0].state = "failed";
  assert.match(headline(v), /^1 of 1 project is analyzed\. 1 client uses 1 checkout/);
  v.contexts = [context("a2", "a", { phase: "failed" })];
  assert.match(headline(v), /^The registered project is not analyzed right now\./);
  v.contexts = [];
  assert.match(headline(v), /^The registered project is not open right now\./);
});

test("a selected client keeps the changes of its projects", () => {
  const events = [{ seq: 1, time: 1, at: "", kind: "load", text: "in a", projectId: "a" }, { seq: 2, time: 2, at: "", kind: "load", text: "in b", projectId: "b" }];
  const shown = (selection) => text(changes(events, selection, 3, false));
  assert.match(shown({ kind: "client", id: "x" }), /in b.*in a/);
  assert.doesNotMatch(shown({ kind: "project", id: "a", projectId: "a" }), /in b/);
});

test("a gap that began before the window is still shown", () => {
  const samples = [{ time: 300 }, { time: 840, gap: true, reset: true }, { time: 841 }];
  assert.deepEqual(missing(samples, 600, 900), [[600, 840, true]]);
  assert.deepEqual(missing(samples, 0, 500), [[300, 500, false]]);
  assert.deepEqual(missing(samples, 841, 900), []);
});

test("a checkout that is opened again keeps its seat", () => {
  const seats = new Seats();
  layout(view(["a"], [context("a1-1", "a", { checkoutId: "a1" }), context("a2-2", "a", { checkoutId: "a2" })], []), seats, 1200);
  const after = layout(view(["a"], [context("a2-2", "a", { checkoutId: "a2" }), context("a1-3", "a", { checkoutId: "a1" })], []), seats, 1200);
  assert.deepEqual(after.projects[0].contexts.map((c) => c.id), ["a1-3", "a2-2"]);
});

test("axis tops are round and cover the data", () => {
  assert.equal(ceiling(0, 1), 1);
  assert.equal(ceiling(12099, 100), 20000);
  assert.equal(ceiling(87 * 2 ** 20, 64 * 2 ** 20, true), 100 * 2 ** 20);
  assert.ok(ceiling(1.9 * 2 ** 30, 1, true) >= 1.9 * 2 ** 30);
});

test("the cursor takes the nearest sample", () => {
  const samples = [{ time: 0 }, { time: 10 }, { time: 20 }];
  assert.equal(nearest(samples, 14).time, 10);
  assert.equal(nearest(samples, 16).time, 20);
  assert.equal(nearest([], 1), null);
});

test("overlapping events are joined and none is lost", () => {
  const events = [{ time: 0 }, { time: 5 }, { time: 100 }];
  assert.deepEqual(clusters(events, (at) => at).map((c) => c.events.length), [2, 1]);
});

test("a moment lists activity and says that overlap is not a cause", () => {
  const v = view(["a"], [context("a1", "a")], []);
  const samples = [{ time: 1000, daemonCpu: 1, active: 1, queued: 0, busy: [{ contextId: "a1", projectId: "a", requests: 2, active: 1 }] }, { time: 60000, daemonCpu: 9, active: 0, queued: 0 }];
  const events = [{ seq: 1, time: 900, kind: "error", text: "a failed" }, { seq: 2, time: 60000, kind: "load", text: "later" }];
  const shown = inspectMoment(v, samples, events, 1000).flat(Infinity).filter(Boolean).map(text).join("\n");
  assert.match(shown, /did not necessarily cause each other/);
  assert.match(shown, /a1 2 requests finished/);
  assert.match(shown, /a failed/);
  assert.doesNotMatch(shown, /later|9 cores/);
});
