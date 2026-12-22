// Words and shapes for each state. The shape differs for every state, so
// color is never the only sign.
import { h } from "./dom.js";

export const states = {
  fresh: { label: "Up to date", hint: "Analyzed, and no newer files are known." },
  stale: { label: "Changed since analysis", hint: "Files changed. The next request analyzes them." },
  analyzing: { label: "Loading", hint: "The first analysis or a recovery is running." },
  failed: { label: "Failed", hint: "The last attempt to analyze it failed." },
  closing: { label: "Closing", hint: "It is being released." },
  released: { label: "Released", hint: "It was analyzed earlier and holds no analysis now." },
  waiting: { label: "Not opened yet", hint: "Registered, but no client has asked for it." },
  unavailable: { label: "Folder unavailable", hint: "The registered folder cannot be read." },
};

export const modes = {
  engine: "live analysis",
  index: "saved-file index",
  editor: "editor session",
};

export function glyph(state, radius = 7) {
  const r = radius;
  const ring = (extra) => h("circle", { r, class: "glyph-ring", ...extra });
  const shapes = {
    fresh: [h("circle", { r, class: "glyph-fill" })],
    stale: [ring(), h("path", { d: `M0 ${-r}A${r} ${r} 0 0 1 0 ${r}Z`, class: "glyph-fill" })],
    analyzing: [ring({ class: "glyph-ring faint" }), h("path", { d: `M0 ${-r}A${r} ${r} 0 0 1 ${r} 0`, class: "glyph-arc" })],
    failed: [h("circle", { r, class: "glyph-bad" }), h("path", { d: "M-3 -3L3 3M3 -3L-3 3", class: "glyph-mark" })],
    closing: [ring(), h("path", { d: "M-3 0H3", class: "glyph-line" })],
    released: [ring({ class: "glyph-ring faint" })],
    waiting: [ring({ class: "glyph-ring dashed" })],
    unavailable: [ring(), h("path", { d: `M${-r * 0.7} ${r * 0.7}L${r * 0.7} ${-r * 0.7}`, class: "glyph-line" })],
  };
  return h("g", { class: `glyph ${state}` }, shapes[state] ?? [ring()]);
}

export function badge(state) {
  const { label, hint } = states[state] ?? { label: state, hint: "" };
  return h("span", { class: "badge", title: hint }, h("svg", { viewBox: "-9 -9 18 18", width: 16, height: 16, "aria-hidden": "true" }, glyph(state)), label);
}
