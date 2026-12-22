// A small keyed renderer. Render functions return plain descriptions, and
// patch changes only what differs, so focus and text selection survive the
// update that arrives every second.

const SVG = "http://www.w3.org/2000/svg";

export function h(tag, attrs, ...children) {
  return { tag, attrs: attrs ?? {}, key: attrs?.key, children: children.flat(Infinity).filter((c) => c !== null && c !== undefined && c !== false) };
}

export function patch(parent, children, svg = false) {
  const keyed = new Map();
  const plain = [];
  for (const node of [...parent.childNodes]) {
    if (node.goplsdKey !== undefined) keyed.set(node.goplsdKey, node);
    else plain.push(node);
  }
  const kept = new Set();
  let position = parent.firstChild;
  for (const child of children) {
    let node = null;
    if (typeof child !== "object") {
      const index = plain.findIndex((n) => n.nodeType === Node.TEXT_NODE);
      node = index >= 0 ? plain.splice(index, 1)[0] : document.createTextNode("");
      if (node.data !== String(child)) node.data = String(child);
    } else {
      if (child.key !== undefined) {
        node = keyed.get(child.key) ?? null;
        if (node && node.localName !== child.tag) node = null;
      } else {
        const index = plain.findIndex((n) => n.localName === child.tag);
        if (index >= 0) node = plain.splice(index, 1)[0];
      }
      const inside = svg || child.tag === "svg";
      if (!node) {
        node = inside ? document.createElementNS(SVG, child.tag) : document.createElement(child.tag);
        if (child.key !== undefined) node.goplsdKey = child.key;
      }
      setAttributes(node, child.attrs);
      patch(node, child.children, inside);
    }
    kept.add(node);
    if (node === position) position = position.nextSibling;
    else parent.insertBefore(node, position);
  }
  for (const node of [...parent.childNodes]) if (!kept.has(node)) node.remove();
}

function setAttributes(node, attrs) {
  const old = node.goplsdAttrs ?? {};
  for (const name of Object.keys(old)) {
    if (name in attrs && attrs[name] !== null && attrs[name] !== undefined && attrs[name] !== false) continue;
    if (name === "style") node.removeAttribute("style");
    else node.removeAttribute(name);
  }
  for (const [name, value] of Object.entries(attrs)) {
    if (name === "key" || value === null || value === undefined || value === false) continue;
    if (name === "style") {
      // The content policy refuses style attributes but allows this.
      for (const [property, setting] of Object.entries(value)) {
        if (old.style?.[property] !== setting) node.style.setProperty(property, setting);
      }
    } else if (old[name] !== value) {
      node.setAttribute(name, value === true ? "" : value);
    }
  }
  node.goplsdAttrs = attrs;
}
