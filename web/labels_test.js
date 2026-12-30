// Run with make lint-labels. Keep these checks outside the embedded console.
import { parse } from "npm:acorn@8.15.0";
import { parse as parseHTML } from "npm:parse5@7.3.0";

const minor = new Set("a an the and as at but by for from in into nor of on or per to via with".split(" "));
const names = new Map(
  "API APIs GitHub iOS OAuth ID IDs PR PRs URL URLs CLI E2B context-drop cdrop dari.dev CI MCP OK TypeScript macOS JavaScript JSON HTML CSS HTTP HTTPS SDK DM DMs AI SSH OS"
    .split(" ").map((s) => [s.toLowerCase(), s]),
);

function title(text) {
  const word = /dari\.dev|[\p{L}\d]+(?:['’\-][\p{L}\d]+)*/gu;
  const words = text.match(word) || [];
  let i = 0;
  return text.replace(word, (raw) => {
    const lower = raw.toLowerCase();
    const index = i++;
    const phrase = words[index - 1]?.toLowerCase() + " " + lower;
    if (names.has(lower)) return names.get(lower);
    if (index && i < words.length && minor.has(lower) && !["sign in", "log in", "go on"].includes(phrase)) {
      return lower;
    }
    return lower.replace(/(^|-)\p{L}/gu, (s) => s.toUpperCase());
  });
}

const firstArg = new Set(
  "card toolCard row field section orgSection openDialog choice tick keyBox fact labelled".split(" "),
);
const secondArg = new Set("button submitButton iconButton menuButton floatMenu".split(" "));
const tags = /^(h[1-6]|button|label|th|legend|option)$/;

function javascript(source, check) {
  function label(n) {
    if (typeof n?.value === "string") check(n.value, n.loc.start.line);
    if (n?.type === "TemplateLiteral" && !n.expressions.length) check(n.quasis[0].value.cooked, n.loc.start.line);
    if (n?.type === "CallExpression" && n.callee.name === "el" && n.arguments[0]?.value === "span") {
      n.arguments.slice(2).forEach(label);
    }
    if (n?.type === "ArrayExpression") n.elements.forEach(label);
    if (n?.type === "ConditionalExpression") {
      label(n.consequent);
      label(n.alternate);
    }
    if (n?.type === "LogicalExpression") label(n.right);
  }
  function visit(n) {
    if (n.type === "CallExpression") {
      const name = n.callee.name, args = n.arguments;
      if (name === "confirmDo") label(args[0]?.properties?.find((p) => p.key?.name === "title")?.value);
      if (name === "choice" || name === "pick") { for (const option of args[1]?.elements || []) label(option?.elements?.[1]); }
      if (firstArg.has(name)) label(args[0]);
      if (secondArg.has(name)) label(args[1]);
      if (name === "el") {
        const cls = args[1]?.properties?.find((p) => p.key?.name === "class")?.value?.value;
        if (tags.test(args[0]?.value) || /(?:^|[ -])(label|title|heading)(?: |$)/.test(cls)) {
          args.slice(2).forEach(label);
        }
      }
    }
    if (n.type === "Property" && ["label", "aria-label", "yes"].includes(n.key.name ?? n.key.value)) {
      label(n.value);
    }
    if (n.type === "VariableDeclarator") {
      if (n.id.name === "TABS" && n.init?.type === "ObjectExpression") {
        for (const p of n.init.properties) label(p.value?.elements?.[0]);
      }
      if (n.id.name === "TOOLS" && n.init?.type === "ArrayExpression") {
        for (const group of n.init.elements) {
          const [heading, tools] = group?.elements || [];
          label(heading);
          for (const p of tools?.properties || []) label(p.value);
        }
      }
    }
    for (const child of Object.values(n)) {
      if (Array.isArray(child)) child.forEach((c) => c?.type && visit(c));
      else if (child?.type) visit(child);
    }
  }
  visit(parse(source, { ecmaVersion: "latest", sourceType: "module", locations: true }));
}

function html(source, check) {
  function visit(n, parentLabel = false) {
    const line = n.sourceCodeLocation?.startLine;
    for (const a of n.attrs || []) if (a.name === "aria-label") check(a.value, line);
    const isLabel = tags.test(n.tagName) || (parentLabel && ["span", "b", "strong", "em"].includes(n.tagName)) ||
      n.attrs?.some((a) => a.name === "class" && a.value.split(" ").includes("nav-item"));
    for (const child of n.childNodes || []) {
      if (isLabel && child.nodeName === "#text") check(child.value.trim(), child.sourceCodeLocation.startLine);
      visit(child, isLabel);
    }
    if (n.content) visit(n.content);
  }
  visit(parseHTML(source, { sourceCodeLocationInfo: true }));
}

// Built-in extensions supply the visible tool, trigger and setup field names.
function manifest(source, check) {
  source.split("\n").forEach((line, i) => {
    for (const m of line.matchAll(/\bLabel:\s*"([^"]+)"/g)) check(m[1], i + 1);
  });
}

Deno.test("title case preserves product names and handles particles and acronyms", () => {
  for (
    const [input, expected] of [
      ["sign in with github", "Sign In with GitHub"],
      ["pr goes RED", "PR Goes Red"],
      ["created by", "Created By"],
      ["iOS settings for the api", "iOS Settings for the API"],
      ["fine-grained token", "Fine-Grained Token"],
    ]
  ) {
    if (title(input) !== expected || title(expected) !== expected) throw new Error(input);
  }
});

Deno.test("find label literals without treating help, user data or tool IDs as labels", () => {
  const found = [];
  const collect = (text) => {
    if (text) found.push(text);
  };
  javascript(
    `
    pick("Involvement", [["self", "Worked on by this hire"]]);
    toolCard("Base tools", groups, "No tools available.", "Helper text.");
    row("API key", user.name);
    const TOOLS = [["Members", { send_to_people: "Message people" }]];
    button("primary", ready ? "Save changes" : "Saving…");
    el("span", {class: "hire-label"}, "Direct messages");
    el("p", {}, "Help text.");
  `,
    collect,
  );
  html("<label><span>New name<small>Enter a name.</small></span></label>", collect);
  manifest('Label: "Message received", Description: "Some text"}, {Label: "Reaction received"', collect);
  const expected = [
    "Worked on by this hire",
    "Base tools",
    "API key",
    "Members",
    "Message people",
    "Save changes",
    "Saving…",
    "Direct messages",
    "New name",
    "Message received",
    "Reaction received",
  ];
  if (JSON.stringify(found) !== JSON.stringify(expected)) throw new Error(JSON.stringify(found));
});

Deno.test("console labels use title case", () => {
  const errors = [];
  for (const file of Deno.readDirSync("extensions")) {
    if (!file.isDirectory) continue;
    const path = "extensions/" + file.name + "/manifest.go";
    try {
      manifest(Deno.readTextFileSync(path), (text, line) => check(path, text, line));
    } catch (e) {
      if (!(e instanceof Deno.errors.NotFound)) throw e;
    }
  }
  function check(path, text, line) {
    const expected = title(text);
    if (text !== expected) {
      errors.push(path + ":" + line + "  " + JSON.stringify(text) + " → " + JSON.stringify(expected));
    }
  }
  function scan(dir) {
    for (const file of Deno.readDirSync(dir)) {
      const path = dir + "/" + file.name;
      if (file.isDirectory) scan(path);
      else if (/\.(js|html)$/.test(path)) {
        const lint = path.endsWith(".js") ? javascript : html;
        lint(Deno.readTextFileSync(path), (text, line) => check(path, text, line));
      }
    }
  }
  scan("web/console");
  if (errors.length) throw new Error("\n" + errors.sort().join("\n"));
});
