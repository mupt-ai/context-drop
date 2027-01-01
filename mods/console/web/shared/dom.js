// Building and changing the page. Both the console and the home page use it.

const SVG = "http://www.w3.org/2000/svg";

export const $ = (id) => document.getElementById(id);
export const show = (id, on) => { $(id).hidden = !on; };

// el builds DOM from text only, never HTML: transcripts are shown exactly as written. Attributes that
// are undefined, and children that are null, undefined or false, are left out.
export function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) {
    if (name === "class") node.className = value;
    else if (name.startsWith("on")) node.addEventListener(name.slice(2), value);
    else if (value !== undefined) node.setAttribute(name, value);
  }
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : String(child));
  }
  return node;
}

export function svgEl(tag, attrs = {}) {
  const node = document.createElementNS(SVG, tag);
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  return node;
}

// Extension logos are images, never markup inserted into the page.
export function icon(name, cls = "icon") {
  if (cls === "conn-logo" && /^data:image\/(png|svg\+xml);base64,/.test(name)) return el("img", { class: cls, alt: "", src: name });
  const svg = svgEl("svg", { class: cls, "aria-hidden": "true" });
  svg.append(svgEl("use", { href: "#i-" + name }));
  return svg;
}

// swapIcon makes an icon show another symbol.
export const swapIcon = (svg, name) => svg.firstChild.setAttribute("href", "#i-" + name);

// sync makes nodes the children of parent without detaching the ones already in place, so an open
// agent's messages keep their scroll position and any selected text across a refresh.
export function sync(parent, nodes) {
  const keep = new Set(nodes);
  for (const child of [...parent.childNodes]) if (!keep.has(child)) child.remove();
  let next = parent.firstChild;
  for (const node of nodes) {
    if (node === next) next = next.nextSibling;
    else parent.insertBefore(node, next);
  }
}

// calm matches when the person asked for less motion.
export const calm = matchMedia("(prefers-reduced-motion: reduce)");

// flash marks a node for a moment, again if it was marked already.
export function flash(node) {
  node.classList.remove("flash");
  void node.offsetWidth;
  node.classList.add("flash");
}
