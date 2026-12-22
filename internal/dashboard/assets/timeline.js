// Aligned charts with one time axis and one cursor.
import { h } from "./dom.js";
import { bytes, cores, count, known, rate, time } from "./format.js";

export const charts = [
  { id: "cpu", title: "Processor cores in use", format: cores, floor: 1, series: [["daemonCpu", "Service", "s1"], ["helperCpu", "Go and Git commands, when they finish", "s2"], ["backendCpu", "gopls backends", "s3"]] },
  { id: "memory", title: "Physical memory", format: bytes, floor: 64 * 2 ** 20, binary: true, series: [["daemonMemory", "Service", "s1"], ["helperMemory", "Go and Git commands", "s2"], ["backendMemory", "gopls backends", "s3"]] },
  { id: "files", title: "Files goplsd has open", format: count, floor: 20, series: [["daemonFiles", "Service", "s1"], ["helperFiles", "Go and Git commands", "s2"], ["backendFiles", "gopls backends", "s3"]] },
  { id: "system", title: "Files open on this computer", format: count, floor: 100, series: [["systemFiles", "All programs", "s0"]], limit: (view) => view?.system.maxFiles },
  { id: "work", title: "Requests", format: count, floor: 4, series: [["active", "Running", "s4"], ["queued", "Waiting for a slot", "s5"]] },
];

const left = 74;
const right = 14;
const plot = 58;
const pad = 8;

export const eventNames = {
  attach: "Client connected", detach: "Client left", open: "Checkout opened", load: "Packages loaded", refresh: "Analyzed again",
  eviction: "Checkout released", error: "Failure", restart: "Restart", disconnect: "Service lost",
};

const marks = {
  attach: "M-4 -5L5 0L-4 5Z", detach: "M4 -5L-5 0L4 5Z", open: "M-1.5 -5h3v3.5h3.5v3h-3.5v3.5h-3v-3.5h-3.5v-3h3.5z", load: "M-4.5 -4.5h9v9h-9z",
  refresh: "M0 -6L6 0L0 6L-6 0Z", eviction: "M-4.5 -4.5h9v9h-9zM-2.5 -2.5v5h5v-5z", error: "M-5 -3L-3 -5L0 -2L3 -5L5 -3L2 0L5 3L3 5L0 2L-3 5L-5 3L-2 0Z",
  restart: "M-1.5 -7h3v14h-3z", disconnect: "M-6 -1.5h4v3h-4zM2 -1.5h4v3h-4z",
};

export function mark(kind) {
  return h("svg", { viewBox: "-8 -8 16 16", width: 16, height: 16, class: `event-mark ${kind}`, "aria-hidden": "true" }, h("path", { d: marks[kind], "fill-rule": "evenodd" }));
}

// ceiling picks a round top for an axis.
export function ceiling(value, floor, binary) {
  const target = Math.max(value, floor);
  const base = binary ? 2 ** (10 * Math.floor(Math.log2(target) / 10)) : 1;
  const scaled = target / base;
  const power = 10 ** Math.floor(Math.log10(scaled));
  for (const step of [1, 2, 2.5, 5, 10]) if (scaled <= step * power * 1.0001) return step * power * base;
  return target;
}

export function nearest(samples, at) {
  if (samples.length === 0) return null;
  let low = 0;
  let high = samples.length - 1;
  while (low < high) {
    const middle = (low + high) >> 1;
    if (samples[middle].time < at) low = middle + 1;
    else high = middle;
  }
  if (low > 0 && at - samples[low - 1].time < samples[low].time - at) low--;
  return samples[low];
}

// segments turns samples into runs without gaps. When several samples fall on
// one pixel it keeps the highest, so a short spike never disappears.
export function segments(samples, key, x) {
  const runs = [];
  let run = null;
  for (const sample of samples) {
    const value = sample[key];
    if (!known(value)) {
      run = null;
      continue;
    }
    if (!run || sample.gap) {
      run = [];
      runs.push(run);
    }
    const at = Math.round(x(sample.time));
    const last = run[run.length - 1];
    if (last && last[0] === at) last[1] = Math.max(last[1], value);
    else run.push([at, value]);
  }
  return runs;
}

// missing returns the times without samples that reach into a window, cut to
// that window. The sample before such a time can be outside of it.
export function missing(samples, from, to) {
  const result = [];
  samples.forEach((s, i) => {
    if (!s.gap || i === 0 || s.time < from || samples[i - 1].time > to) return;
    result.push([Math.max(samples[i - 1].time, from), Math.min(s.time, to), Boolean(s.reset) && s.time <= to]);
  });
  return result;
}

export function drawTimeline({ samples, events, view, width, from, to, cursor, pinned, highlight, tableOpen }) {
  const inner = Math.max(width - left - right, 100);
  const x = (at) => left + ((at - from) / (to - from)) * inner;
  const shown = samples.filter((s) => s.time >= from - 5000 && s.time <= to);
  const at = cursor ?? pinned;
  const focus = at === null ? null : nearest(shown, at);
  const latest = shown[shown.length - 1];
  const gaps = missing(samples, from, to).map(([start, end, reset]) => [x(start), x(end), reset]);
  const band = highlight?.map(([start, end]) => [Math.max(x(start), left), Math.min(x(end), left + inner)]).filter(([a, b]) => b > a) ?? [];
  const rows = charts.map((chart) => {
    const series = chart.series.filter(([key]) => shown.some((s) => known(s[key])));
    let highest = 0;
    for (const s of shown) for (const [key] of series) highest = Math.max(highest, s[key] ?? 0);
    const limit = chart.limit?.(view);
    const nearLimit = limit && highest > limit * 0.5;
    const top = ceiling(nearLimit ? Math.max(highest, limit) : highest, chart.floor, chart.binary);
    const y = (value) => pad + plot - (value / top) * plot;
    const readout = focus ?? latest;
    return h("figure", { key: chart.id, class: "chart" },
      h("figcaption", {}, h("strong", {}, chart.title), series.length === 0 ? h("span", { class: "key" }, latest ? "not available on this platform" : "waiting for samples") :
        series.map(([key, name, color]) => h("span", { class: "key" }, h("i", { class: `swatch ${color}` }), h("b", {}, chart.format(readout?.[key])), " ", name)),
        chart.id === "work" && readout && h("span", { class: "key" }, h("b", {}, rate(readout.requests)), " finished per second"),
        limit && h("span", { class: "key" }, h("b", {}, count(limit)), " is the limit")),
      h("svg", { width, height: plot + pad * 2, viewBox: `0 0 ${width} ${plot + pad * 2}`, "aria-hidden": "true" },
        band.map(([a, b]) => h("rect", { x: a, y: pad, width: Math.max(b - a, 2), height: plot, class: "band" })),
        gaps.map(([a, b]) => h("rect", { x: a, y: pad, width: Math.max(b - a, 1), height: plot, class: "gap" })),
        [0, 0.5, 1].map((part) => h("path", { class: "grid", d: `M${left} ${pad + plot - part * plot}h${inner}` })),
        h("text", { x: left - 8, y: pad + 5, class: "tick" }, chart.format(top)),
        h("text", { x: left - 8, y: pad + plot + 3, class: "tick" }, "0"),
        nearLimit && h("path", { class: "limit", d: `M${left} ${y(limit)}h${inner}` }),
        series.map(([key, , color]) => segments(shown, key, x).map((run) => run.length === 1 ?
          h("circle", { cx: run[0][0], cy: y(run[0][1]), r: 1.5, class: `dot ${color}` }) :
          h("path", { class: `series ${color}`, d: "M" + run.map(([px, value]) => `${px} ${Math.round(y(value) * 10) / 10}`).join("L") }))),
        gaps.filter(([, , reset]) => reset).map(([, b]) => h("path", { class: "reset", d: `M${b} ${pad}v${plot}` })),
        focus && h("path", { class: `cursor${pinned !== null && cursor === null ? " pinned" : ""}`, d: `M${x(focus.time)} 0v${plot + pad * 2}` }),
        focus && series.map(([key, , color]) => known(focus[key]) && h("circle", { cx: x(focus.time), cy: y(focus[key]), r: 4, class: `dot ringed ${color}` }))));
  });
  return [
    h("div", { key: "surface", class: "charts", tabindex: 0, role: "slider", "data-timeline": "", "aria-label": "Time cursor. Use the arrow keys to move it and Enter to inspect a moment.", "aria-valuemin": 0, "aria-valuemax": Math.max(shown.length - 1, 0), "aria-valuenow": focus ? shown.indexOf(focus) : Math.max(shown.length - 1, 0), "aria-valuetext": describeSample(focus ?? latest) },
      eventLane(events, x, from, to, width, gaps), rows, axis(x, from, to, width, focus)),
    h("details", { key: "table", class: "samples", open: tableOpen, "data-details": "table" }, h("summary", {}, "Show these samples as a table"), tableOpen && sampleTable(shown)),
  ];
}

export function bounds(width) {
  return { left, inner: Math.max(width - left - right, 100) };
}

export function describeSample(sample) {
  if (!sample) return "No samples yet";
  return `${time(sample.time)}: ${cores(sample.daemonCpu)} cores, ${bytes(sample.daemonMemory)} of memory and ${count(sample.daemonFiles)} open files in the service, ${sample.active} requests running, ${sample.queued} waiting`;
}

// clusters joins marks that would overlap.
export function clusters(events, x) {
  const result = [];
  for (const event of events) {
    const at = x(event.time);
    const last = result[result.length - 1];
    if (last && at - last.x < 26) last.events.push(event);
    else result.push({ x: at, events: [event] });
  }
  return result;
}

function eventLane(events, x, from, to, width, gaps) {
  const shown = events.filter((e) => e.time >= from && e.time <= to);
  return h("div", { key: "lane", class: "lane" }, h("span", { class: "lane-name" }, "Changes"),
    h("svg", { width, height: 26, viewBox: `0 0 ${width} 26`, "aria-hidden": "true" },
      gaps.map(([a, b]) => h("rect", { x: a, y: 3, width: Math.max(b - a, 1), height: 20, class: "gap" })),
      clusters(shown, x).map((c) => {
        const kinds = new Set(c.events.map((e) => e.kind));
        const kind = kinds.has("error") ? "error" : kinds.has("restart") ? "restart" : c.events[0].kind;
        return h("g", { class: `event-mark ${kind}`, transform: `translate(${Math.round(c.x)} 13)` },
          h("title", {}, c.events.slice(0, 8).map((e) => `${time(e.time)} ${e.text}`).join("\n")),
          h("rect", { x: -12, y: -13, width: 24, height: 26, class: "hit-area" }),
          h("path", { d: marks[kind], "fill-rule": "evenodd" }),
          c.events.length > 1 && h("text", { x: 8, y: -3, class: "cluster" }, String(c.events.length)));
      })));
}

function axis(x, from, to, width, focus) {
  const step = [5, 15, 30, 60, 120, 300, 600, 900].map((s) => s * 1000).find((s) => (to - from) / s <= Math.max(width / 130, 2)) ?? 1800e3;
  const ticks = [];
  for (let at = Math.ceil(from / step) * step; at <= to; at += step) ticks.push(at);
  const label = focus && x(focus.time);
  return h("svg", { key: "axis", width, height: 22, viewBox: `0 0 ${width} 22`, "aria-hidden": "true" },
    ticks.filter((at) => x(at) < width - 34 && (!focus || Math.abs(x(at) - label) > 74)).map((at) => h("text", { x: x(at), y: 14, class: "tick middle" }, time(at))),
    focus && h("text", { x: Math.min(Math.max(label, left + 30), width - 36), y: 14, class: "tick middle now" }, time(focus.time)));
}

function sampleTable(samples) {
  const every = Math.max(1, Math.ceil(samples.length / 60));
  const rows = samples.filter((_, i) => (samples.length - 1 - i) % every === 0).reverse();
  const columns = [["Time", (s) => time(s.time)], ["Service cores", (s) => cores(s.daemonCpu)], ["Command cores", (s) => cores(s.helperCpu)], ["Service memory", (s) => bytes(s.daemonMemory)], ["Command memory", (s) => bytes(s.helperMemory)],
    ["Service files", (s) => count(s.daemonFiles)], ["Computer files", (s) => count(s.systemFiles)], ["Running", (s) => count(s.active)], ["Waiting", (s) => count(s.queued)], ["Note", (s) => (s.reset ? "service restarted" : s.gap ? "after a gap" : "")]];
  return h("div", { class: "scroll", tabindex: 0, role: "region", "aria-label": "Samples" }, h("table", {},
    every > 1 && h("caption", {}, `One of every ${every} samples.`),
    h("thead", {}, h("tr", {}, columns.map(([name]) => h("th", { scope: "col" }, name)))),
    h("tbody", {}, rows.map((s) => h("tr", { key: s.seq }, columns.map(([, cell], i) => h(i === 0 ? "th" : "td", i === 0 ? { scope: "row" } : {}, cell(s))))))));
}
