// The text parts of the page.
import { h } from "./dom.js";
import { ago, bytes, cores, count, known, percent, plural, range, seconds, share, time } from "./format.js";
import { badge, modes, states } from "./state.js";
import { eventNames, mark } from "./timeline.js";

const placeName = (c) => (c.project === c.worktree ? c.project : `${c.project} / ${c.worktree}`);

const verb = (n, one, many) => (n === 1 ? one : many);

// headline answers the three questions in plain sentences.
export function headline(view) {
  const total = view.projects.length;
  if (total === 0) return "No projects are registered yet.";
  // A project's own state is that of its worst checkout, so count checkouts.
  const having = (...phases) => new Set(view.contexts.filter((c) => phases.includes(c.phase)).map((c) => c.projectId));
  const analyzed = having("fresh", "stale");
  const held = view.projects.filter((p) => analyzed.has(p.id)).length;
  const loading = view.projects.filter((p) => having("analyzing").has(p.id) && !analyzed.has(p.id)).length;
  const idle = view.contexts.length === 0 ? "open" : "analyzed";
  const parts = [held === 0 && loading === 0 ? `${total === 1 ? "The registered project is not" : `None of the ${total} registered projects is`} ${idle} right now.` : `${held} of ${plural(total, "project")} ${verb(held, "is", "are")} analyzed${loading ? `, ${loading} ${verb(loading, "is", "are")} loading` : ""}.`];
  const contexts = new Set(view.contexts.filter((c) => c.phase !== "failed").map((c) => c.checkoutId)).size;
  if (contexts > 0) {
    const engines = view.embedded ? "one engine" : "gopls backends";
    parts.push(`${plural(view.clients.length, "client")} ${verb(view.clients.length, "uses", "use")} ${plural(contexts, "checkout")} through ${engines}.`);
  }
  parts.push(view.warnings.length === 0 ? "Nothing is close to a limit." : `${plural(view.warnings.length, "problem")} ${verb(view.warnings.length, "needs", "need")} attention.`);
  return parts.join(" ");
}

export function warnings(view) {
  if (view.warnings.length === 0) return null;
  return h("section", { key: "warnings", class: "warnings", "aria-label": "Problems" }, view.warnings.map((w) =>
    h("article", { key: w.id, class: `warning ${w.severity}` },
      h("svg", { viewBox: "0 0 20 20", width: 20, height: 20, "aria-hidden": "true" }, w.severity === "critical" ?
        [h("circle", { cx: 10, cy: 10, r: 9, class: "sign" }), h("path", { d: "M6.5 6.5l7 7M13.5 6.5l-7 7", class: "sign-mark" })] :
        [h("path", { d: "M10 1.5L19 18H1Z", class: "sign" }), h("path", { d: "M10 7v5M10 14.2v1.6", class: "sign-mark" })]),
      h("div", {},
        h("h3", {}, w.title),
        h("p", {}, w.detail),
        w.budget && meter(w.budget),
        h("p", { class: "action" }, w.action)),
      (w.contextId || w.projectId) && h("button", { type: "button", "data-select": w.contextId ? `context:${w.contextId}` : `project:${w.projectId}` }, "Show it"))));
}

function meter(budget) {
  const ratio = share(budget.used, budget.limit);
  const format = budget.unit === "bytes" ? bytes : count;
  const level = ratio >= 0.95 ? "high" : ratio >= 0.8 ? "raised" : "calm";
  return h("div", { class: `meter ${level}` },
    h("div", { class: "track-bar", role: "meter", "aria-label": `${budget.name}, ${budget.scope}`, "aria-valuemin": 0, "aria-valuemax": budget.limit, "aria-valuenow": Math.min(budget.used, budget.limit), "aria-valuetext": `${format(budget.used)} of ${format(budget.limit)}` },
      h("i", { style: { width: `${Math.min(ratio, 1) * 100}%` } })),
    h("span", {}, `${format(budget.used)} of ${format(budget.limit)}`), h("span", { class: "share" }, percent(ratio)));
}

export function limits(view, all) {
  const scopes = { service: "this service", process: "the service process", system: "all programs" };
  const sorted = [...view.budgets].sort((a, b) => share(b.used, b.limit) - share(a.used, a.limit));
  const shown = all ? sorted : sorted.slice(0, 7);
  return h("section", { key: "limits" }, h("h2", {}, "Limits"), h("p", { class: "lead" }, "The fullest come first."),
    h("ul", { class: "budgets" }, shown.map((b) => h("li", { key: `${b.name}${b.contextId ?? b.scope}` }, h("div", { class: "budget-name" }, h("b", {}, b.name), h("span", {}, scopes[b.scope] ?? b.scope)), meter(b)))),
    sorted.length > 7 && h("button", { type: "button", class: "quiet", "data-action": "limits", "aria-expanded": String(all) }, all ? "Show fewer limits" : `Show all ${sorted.length} limits`));
}

export function processes(view, rates) {
  const cell = (p, key, format) => h("td", {}, known(p[key]) ? format(p[key]) : h("span", { class: "none", title: "This platform or process does not report it." }, "n/a"));
  const kind = view.processes.find((p) => p.memoryKind)?.memoryKind;
  return h("section", { key: "processes" }, h("h2", {}, "Processes"),
    h("p", { class: "lead" }, "Every project shares the service, so its memory belongs to no single one."),
    h("div", { class: "scroll", tabindex: 0, role: "region", "aria-label": "Processes" }, h("table", { class: "processes" },
      h("thead", {}, h("tr", {}, ["Process", "Cores now", "CPU time", "Memory", "Peak", "Open files"].map((n) => h("th", { scope: "col" }, n)))),
      h("tbody", {}, view.processes.map((p) => h("tr", { key: p.role + p.name },
        h("th", { scope: "row" }, p.name, p.role === "helpers" && known(p.count) && h("span", { class: "none" }, ` ${p.count} running`)),
        h("td", {}, known(rates[p.role]) && view.processes.filter((o) => o.role === p.role).length === 1 ? cores(rates[p.role]) : h("span", { class: "none" }, "n/a")),
        cell(p, "cpuMillis", seconds), cell(p, "memoryBytes", bytes), cell(p, "peakMemoryBytes", bytes), cell(p, "openFiles", (n) => known(p.openFilesLimit) ? `${count(n)} of ${count(p.openFilesLimit)}` : count(n))))))),
    h("p", { class: "note" }, `Memory is ${memoryKind(kind)}. The Go heap in use inside the service is ${bytes(view.goHeapLiveBytes)} and is part of that memory. `, view.processes.find((p) => p.role === "helpers")?.note));
}

function memoryKind(kind) {
  return { footprint: "the physical footprint that macOS reports for each process", resident: "the resident set size of each process", private: "the private memory of each process" }[kind] ?? "the physical memory of each process";
}

export function sharing(view) {
  const s = view.shared;
  const body = !s ? h("p", {}, "A separate gopls backend does not report these counters.") : h("dl", { class: "counts" }, [
    ["Package loads", s.loads, `${plural(s.loadedPackages, "package")} returned`],
    ["Packages type-checked", s.checks, `${plural(s.reused, "package")} reused from another checkout`],
    ["Files parsed", s.parses, `${plural(s.parseHits, "file")} found already parsed`],
    ["Packages run through analyzers", s.analysisRuns, `${plural(s.analysisHits, "result")} read from the cache`],
    ["Packages checked for the saved-file index", s.indexChecks, `${plural(s.indexReused, "package")} read from the index`],
    ["Results kept for reuse", s.retained, `${bytes(s.retainedBytes)} of Go source`],
  ].map(([name, value, detail]) => h("div", { key: name }, h("dt", {}, name), h("dd", {}, h("b", {}, count(value)), h("span", {}, detail)))));
  return h("section", { key: "sharing" }, h("h2", {}, "Shared work"), h("p", { class: "lead" }, "Counted once for the whole service since it started."), body);
}

export function latency(view) {
  return h("section", { key: "latency" }, h("h2", {}, "How long things took"), h("p", { class: "lead" }, "All requests and loads since the service started."),
    h("div", { class: "histograms" }, view.latency.map((l) => {
      const highest = Math.max(1, ...l.buckets.map((b) => b.count));
      return h("div", { key: l.name, class: "histogram" }, h("h3", {}, l.name), h("p", { class: "note" }, l.count === 0 ? "None yet." : `${count(l.count)} in total, ${count(l.failures)} failed, ${seconds(l.totalMillis / l.count)} on average.`),
        l.count > 0 && h("table", {}, h("thead", { class: "visually-hidden" }, h("tr", {}, h("th", { scope: "col" }, "Duration"), h("th", { scope: "col" }, "Count"))),
          h("tbody", {}, l.buckets.map((b) => h("tr", { key: b.over }, h("th", { scope: "row" }, range(b)), h("td", {}, h("i", { class: "bar", style: { width: `${(b.count / highest) * 60}%` } }), h("span", {}, count(b.count))))))));
    })));
}

export function changes(events, selection, now, all) {
  const chosen = selection?.projectId ? events.filter((e) => !e.projectId || e.projectId === selection.projectId) : events;
  const shown = [...chosen].reverse().slice(0, all ? 100 : 10);
  return h("section", { key: "changes" }, h("h2", {}, "Recent changes"), h("p", { class: "lead" }, "Each was seen between two samples. Choose one to inspect that moment."),
    shown.length === 0 ? h("p", {}, "Nothing has changed since this view opened.") :
      h("ol", { class: "events" }, shown.map((e) => h("li", { key: e.seq }, h("button", { type: "button", "data-time": String(e.time), title: eventNames[e.kind] }, mark(e.kind), h("time", { datetime: e.at }, time(e.time)), h("span", {}, e.text))))),
    chosen.length > 10 && h("button", { type: "button", class: "quiet", "data-action": "events", "aria-expanded": String(all) }, all ? "Show fewer changes" : "Show earlier changes"));
}

function facts(pairs) {
  return h("dl", { class: "facts" }, pairs.filter(([, value]) => value !== null && value !== undefined && value !== "").map(([name, value]) => h("div", { key: name }, h("dt", {}, name), h("dd", {}, value))));
}

function failure(item, now) {
  if (!item.failure) return null;
  const recovered = item.analyzedAt && Date.parse(item.analyzedAt) > Date.parse(item.failedAt ?? 0);
  return h("div", { class: "diagnostic" }, h("h4", {}, recovered ? "Last failure, since recovered" : "Last failure"), h("p", {}, `${item.failure.message}${item.failedAt ? `, ${ago(item.failedAt, now)}` : ""}`), !recovered && h("p", { class: "action" }, item.failure.remediation));
}

const heading = (title, close) => h("header", {}, h("h2", { tabindex: -1, "data-inspector-title": "" }, title), h("button", { type: "button", class: "quiet", "data-action": close }, "Close"));

export function inspectSelection(view, selection, now) {
  const project = view.projects.find((p) => p.id === selection.projectId);
  if (selection.kind === "client") {
    const client = view.clients.find((c) => c.id === selection.id);
    if (!client) return gone("This client has left.");
    return [heading(client.name, "deselect"), facts([["Kind", client.kind === "editor" ? "Editor over LSP" : "Agent over MCP"], ["Checkouts", String(client.contexts.length)]]),
      client.contexts.map((id) => view.contexts.find((c) => c.id === id)).filter(Boolean).map((c) => contextCard(c, now))];
  }
  if (selection.kind === "context") {
    const context = view.contexts.find((c) => c.id === selection.id);
    if (!context) return gone("This checkout was released.");
    return [heading(placeName(context), "deselect"), contextFacts(context, now), failure(context, now)];
  }
  if (!project) return gone("This project is no longer registered.");
  const contexts = view.contexts.filter((c) => c.projectId === project.id);
  return [heading(project.name, "deselect"), badge(project.state), h("p", { class: "note" }, states[project.state]?.hint),
    facts([["Folder", project.root], ["Last analyzed", project.analyzedAt ? ago(project.analyzedAt, now) : "never since the service started"]]), failure(project, now),
    contexts.length > 0 && h("h3", {}, contexts.length === 1 ? "Open checkout" : "Open checkouts and sessions"), contexts.map((c) => contextCard(c, now))];
}

function gone(text) {
  return [heading(text, "deselect")];
}

function contextCard(c, now) {
  return h("article", { key: c.id, class: "card" }, h("h4", {}, h("button", { type: "button", class: "link", "data-select": `context:${c.id}` }, c.worktree)), contextFacts(c, now));
}

function contextFacts(c, now) {
  return [badge(c.phase), facts([
    ["Analysis", modes[c.mode]], ["Branch", c.branch], ["Profile", c.profile], ["Folder", c.root],
    ["Clients", count(c.clients)], ["Requests", known(c.requests) ? `${count(c.requests)} so far, ${count(c.active)} running` : "not counted for editors"],
    ["Opened", c.createdAt ? ago(c.createdAt, now) : null], ["Last analyzed", c.analyzedAt ? ago(c.analyzedAt, now) : c.mode === "editor" ? null : "not yet"],
    ["Files scanned", known(c.inventoryFiles) ? `${count(c.inventoryFiles)}, ${bytes(c.inventoryBytes)}` : null],
    ["Watched", known(c.watches) ? `${plural(c.watches, "system watch", "system watches")} for ${plural(c.registrations, "pattern")}. These are not open files.` : null],
  ])];
}

// inspectMoment describes what overlapped around one time. It names no cause.
export function inspectMoment(view, samples, events, at) {
  const near = samples.filter((s) => Math.abs(s.time - at) <= 5000);
  if (near.length === 0) return [heading(`Around ${time(at)}`, "unpin"), h("p", {}, "There are no samples for this time.")];
  const peak = (key) => near.reduce((best, s) => (known(s[key]) && (best === null || s[key] > best) ? s[key] : best), null);
  const busy = new Map();
  for (const s of near) for (const b of s.busy ?? []) {
    const entry = busy.get(b.contextId) ?? { requests: 0, active: 0, projectId: b.projectId };
    entry.requests += b.requests;
    entry.active = Math.max(entry.active, b.active);
    busy.set(b.contextId, entry);
  }
  const names = new Map(view.contexts.map((c) => [c.id, `${placeName(c)}${c.mode === "engine" ? "" : `, ${modes[c.mode]}`}`]));
  const projects = new Map(view.projects.map((p) => [p.id, p.name]));
  const inside = events.filter((e) => Math.abs(e.time - at) <= 5000);
  const last = [...events].reverse().find((e) => e.kind === "error" && e.time <= at + 5000);
  const fileLimit = view.processes.find((p) => p.role === "daemon")?.openFilesLimit;
  const room = (used, limit) => (known(used) && known(limit) ? `${count(used)}, room for ${count(Math.max(limit - used, 0))} more` : count(used));
  return [heading(`Around ${time(at)}`, "unpin"),
    h("p", { class: "note" }, `The highest values from ${time(near[0].time)} to ${time(near[near.length - 1].time)}. Things that happened together did not necessarily cause each other.`),
    facts([["Service", `${cores(peak("daemonCpu"))} cores, ${bytes(peak("daemonMemory"))}`],
      ["Go and Git commands", `${cores(peak("helperCpu"))} cores, ${bytes(peak("helperMemory"))}`],
      peak("backendMemory") !== null && ["gopls backends", `${cores(peak("backendCpu"))} cores, ${bytes(peak("backendMemory"))}`],
      ["Service files", room(peak("daemonFiles"), fileLimit)], ["Computer files", room(peak("systemFiles"), view.system.maxFiles)],
      ["Requests", `${count(peak("active"))} running, ${count(peak("queued"))} waiting`]].filter(Boolean)),
    h("h3", {}, "Checkouts with requests"),
    busy.size === 0 ? h("p", {}, "None answered requests then.") : h("ul", { class: "plain" }, [...busy].map(([id, b]) => h("li", { key: id }, h("b", {}, names.get(id) ?? `${projects.get(b.projectId) ?? "a project"}, released since`), ` ${plural(b.requests, "request")} finished${b.active ? `, up to ${b.active} at once` : ""}`))),
    h("h3", {}, "Changes"),
    inside.length === 0 ? h("p", {}, "None were seen.") : h("ul", { class: "plain" }, inside.slice(-12).map((e) => h("li", { key: e.seq }, mark(e.kind), ` ${e.text}`))),
    last && [h("h3", {}, "Most recent failure by then"), h("p", {}, `${time(last.time)}: ${last.text}`)]];
}

const columns = [
  ["project", "Project", (r) => r.project], ["worktree", "Checkout", (r) => r.worktree], ["phase", "State", (r) => states[r.phase]?.label ?? r.phase], ["mode", "Analysis", (r) => modes[r.mode] ?? ""],
  ["branch", "Branch", (r) => r.branch ?? ""], ["profile", "Profile", (r) => r.profile ?? ""], ["clients", "Clients", (r) => r.clients ?? 0], ["active", "Running", (r) => r.active ?? 0], ["requests", "Requests", (r) => r.requests ?? -1],
  ["inventoryFiles", "Files scanned", (r) => r.inventoryFiles ?? -1], ["analyzedAt", "Last analyzed", (r) => (r.analyzedAt ? Date.parse(r.analyzedAt) : 0)],
];

export function listRows(view) {
  const opened = new Set(view.contexts.map((c) => c.projectId));
  return [...view.contexts.map((c) => ({ ...c, select: `context:${c.id}` })),
    ...view.projects.filter((p) => !opened.has(p.id)).map((p) => ({ id: p.id, projectId: p.id, project: p.name, worktree: "", phase: p.state, analyzedAt: p.analyzedAt, select: `project:${p.id}` }))];
}

export function sortRows(rows, key, down) {
  const value = columns.find(([name]) => name === key)?.[2] ?? columns[0][2];
  return [...rows].sort((a, b) => {
    const x = value(a);
    const y = value(b);
    const order = typeof x === "number" ? x - y : x.localeCompare(y);
    return (down ? -order : order) || a.id.localeCompare(b.id);
  });
}

export function list(view, sort, selection, focus, now) {
  const rows = sortRows(listRows(view), sort.key, sort.down);
  const cells = (r) => [h("td", {}, r.worktree), h("td", {}, badge(r.phase)), h("td", {}, modes[r.mode] ?? ""), h("td", {}, r.branch ?? ""), h("td", {}, r.profile ?? ""), h("td", { class: "number" }, known(r.clients) ? count(r.clients) : ""), h("td", { class: "number" }, known(r.active) ? count(r.active) : ""),
    h("td", { class: "number" }, known(r.requests) ? count(r.requests) : ""), h("td", { class: "number" }, known(r.inventoryFiles) ? count(r.inventoryFiles) : ""), h("td", {}, r.analyzedAt ? ago(r.analyzedAt, now) : r.mode === "editor" ? "" : "never")];
  return h("div", { class: "scroll list", tabindex: 0, role: "region", "aria-label": "Projects and checkouts" }, h("table", {},
    h("thead", {}, h("tr", {}, columns.map(([key, name]) => h("th", { key, scope: "col", "aria-sort": sort.key === key ? (sort.down ? "descending" : "ascending") : "none" }, h("button", { type: "button", "data-sort": key }, name, h("span", { "aria-hidden": "true", class: "arrow" }, sort.key === key ? (sort.down ? "▾" : "▴") : "")))))),
    h("tbody", {}, rows.map((r) => h("tr", { key: r.id, class: `${selection?.id === r.id ? "chosen" : ""}${focus && !focus.has(r.id) ? " dim" : ""}` }, h("th", { scope: "row" }, h("button", { type: "button", class: "link", "data-select": r.select }, r.project)), cells(r))))));
}
