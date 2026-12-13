// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the assistant Markdown renderer.
//
// The renderer is inline JavaScript in web/index.html, so it is sliced out
// between explicit markers and executed against a minimal DOM stub. The checks
// cover the supported subset, the unsafe-input boundaries (raw HTML, non-http
// schemes) and the streaming shape (unclosed constructs render, never throw).
// It reads one local file, uses no network, no model and no npm install.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const pagePath = resolve(here, "..", "..", "web", "index.html");

class FakeText {
  constructor(text) {
    this.tag = "#text";
    this._text = String(text);
  }
  get textContent() { return this._text; }
  set textContent(value) { this._text = String(value); }
}

class FakeElement {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.attributes = {};
    this.className = "";
    this._text = "";
  }
  append(...kids) { this.children.push(...kids); }
  replaceChildren(...kids) { this.children = kids; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null;
  }
  get textContent() {
    return this._text + this.children.map((child) => child.textContent).join("");
  }
  set textContent(value) {
    this._text = String(value);
    this.children = [];
  }
}

function fakeDocument() {
  return {
    createElement: (tag) => new FakeElement(tag),
    createTextNode: (text) => new FakeText(text),
  };
}

function walk(node, visit) {
  visit(node);
  for (const child of node.children || []) walk(child, visit);
}

function byTag(root, tag) {
  const found = [];
  walk(root, (node) => { if (node.tag === tag) found.push(node); });
  return found;
}

function mount(nodes) {
  const wrapper = new FakeElement("div");
  wrapper.append(...nodes);
  return wrapper;
}

function slice(page, startNeedle, endNeedle) {
  const start = page.indexOf(startNeedle);
  if (start < 0) throw new Error("markdown smoke: missing start marker " + JSON.stringify(startNeedle));
  const end = page.indexOf(endNeedle, start);
  if (end < 0) throw new Error("markdown smoke: missing end marker " + JSON.stringify(endNeedle));
  return page.slice(start, end);
}

export function runMarkdownRenderSmoke() {
  const page = readFileSync(pagePath, "utf8");
  const rendererSource = slice(page, "// MARKDOWN RENDERER START", "// MARKDOWN RENDERER END");
  const turnSource = slice(page, "// TRANSCRIPT RENDERER START", "// TRANSCRIPT RENDERER END");
  const factory = new Function(
    "document",
    rendererSource + "\n" + turnSource + "\nreturn { renderMarkdown, renderTurn };",
  );
  const { renderMarkdown, renderTurn } = factory(fakeDocument());

  const failures = [];
  let cases = 0;

  function check(label, run) {
    cases += 1;
    try {
      run();
    } catch (error) {
      failures.push(label + ": threw " + error.message);
    }
  }
  function expect(label, condition) {
    if (!condition) failures.push(label);
  }
  function textOf(nodes) { return mount(nodes).textContent; }

  check("renderer never uses HTML injection", () => {
    const source = rendererSource + turnSource;
    expect("renderer source contains innerHTML/outerHTML/insertAdjacentHTML",
      !/innerHTML|outerHTML|insertAdjacentHTML/.test(source));
  });

  check("headings", () => {
    const root = mount(renderMarkdown("# One\n\n###### Six\n\ntext"));
    expect("h1 missing", byTag(root, "h1").length === 1);
    expect("h1 text", byTag(root, "h1")[0]?.textContent === "One");
    expect("h6 missing", byTag(root, "h6").length === 1);
    expect("h6 text", byTag(root, "h6")[0]?.textContent === "Six");
    expect("paragraph missing", byTag(root, "p").length === 1);
  });

  check("paragraph keeps line breaks", () => {
    const root = mount(renderMarkdown("line one\nline two\nline three"));
    const paragraph = byTag(root, "p")[0];
    expect("paragraph missing", Boolean(paragraph));
    expect("line break count", paragraph.children.filter((child) => child.tag === "br").length === 2);
    expect("line text", paragraph.textContent === "line oneline twoline three");
  });

  check("inline bold, italic and code", () => {
    const root = mount(renderMarkdown("a **bold** and *italic* and `code`"));
    expect("strong missing", byTag(root, "strong")[0]?.textContent === "bold");
    expect("em missing", byTag(root, "em")[0]?.textContent === "italic");
    expect("code missing", byTag(root, "code")[0]?.textContent === "code");
    expect("literal markers remain", !root.textContent.includes("**bold**"));
  });

  check("fenced code block", () => {
    const root = mount(renderMarkdown("```js\nconst x = 1;\nconsole.log(x);\n```"));
    const pre = byTag(root, "pre");
    expect("pre missing", pre.length === 1);
    expect("code missing", byTag(root, "code").length === 1);
    expect("language class", byTag(root, "code")[0]?.className === "language-js");
    expect("code text", byTag(root, "code")[0]?.textContent === "const x = 1;\nconsole.log(x);");
  });

  check("unclosed fence renders the rest", () => {
    const root = mount(renderMarkdown("```\nstill open\nline two"));
    expect("pre missing", byTag(root, "pre").length === 1);
    expect("code text", byTag(root, "code")[0]?.textContent === "still open\nline two");
  });

  check("unordered and ordered lists", () => {
    const unordered = mount(renderMarkdown("- one\n- two"));
    expect("ul missing", byTag(unordered, "ul").length === 1);
    expect("ul item count", byTag(unordered, "li").length === 2);
    const ordered = mount(renderMarkdown("1. one\n2. two"));
    expect("ol missing", byTag(ordered, "ol").length === 1);
    expect("ol item count", byTag(ordered, "li").length === 2);
  });

  check("blockquote and thematic break", () => {
    const root = mount(renderMarkdown("> quoted **bold**\n\n---\n\nafter"));
    const quote = byTag(root, "blockquote")[0];
    expect("blockquote missing", Boolean(quote));
    expect("quote text", quote?.textContent === "quoted bold");
    expect("quote inline strong", byTag(root, "strong").length === 1);
    expect("hr missing", byTag(root, "hr").length === 1);
  });

  check("http(s) links open in a new tab", () => {
    const root = mount(renderMarkdown("[docs](https://example.com/a?b=1) and [upper](HTTP://EXAMPLE.COM)"));
    const links = byTag(root, "a");
    expect("link count", links.length === 2);
    expect("link href", links[0]?.getAttribute("href") === "https://example.com/a?b=1");
    expect("link target", links[0]?.getAttribute("target") === "_blank");
    expect("link rel", links[0]?.getAttribute("rel") === "noopener noreferrer");
    expect("upper-case scheme href", links[1]?.getAttribute("href") === "HTTP://EXAMPLE.COM");
  });

  check("non-http schemes stay literal text", () => {
    const source = "[js](javascript:alert(1)) [data](data:text/html;base64,PHNjcmlwdD4=) [rel](/relative)";
    const root = mount(renderMarkdown(source));
    expect("unsafe link rendered as anchor", byTag(root, "a").length === 0);
    expect("literal javascript", root.textContent.includes("[js](javascript:alert(1))"));
    expect("literal data", root.textContent.includes("data:text/html;base64"));
    expect("literal relative", root.textContent.includes("[rel](/relative)"));
  });

  check("raw HTML is displayed, never created", () => {
    const source = "<script>alert(1)</script>\n\n<img src=x onerror=alert(1)>";
    const root = mount(renderMarkdown(source));
    expect("script element created", byTag(root, "script").length === 0);
    expect("img element created", byTag(root, "img").length === 0);
    expect("literal script text", root.textContent.includes("<script>alert(1)</script>"));
  });

  check("partial input never throws", () => {
    const partials = [
      "**unclosed bold",
      "*unclosed italic",
      "`unclosed code",
      "```js\nlet a = 1;",
      "[link](http://example.com",
      ">",
      "-",
      "#",
      "***",
      "1.",
      "[x](https://",
      "",
    ];
    for (const partial of partials) {
      try {
        renderMarkdown(partial);
      } catch (error) {
        failures.push("partial " + JSON.stringify(partial) + " threw " + error.message);
      }
    }
  });

  check("renderTurn keeps waiting/pending semantics", () => {
    const waiting = renderTurn({ turn_id: "t-1" }, "", true);
    const assistant = byTag(waiting, "div").find((node) => node.className.includes("assistant"));
    expect("assistant missing", Boolean(assistant));
    expect("pending class", assistant?.className === "assistant pending");
    expect("waiting text", assistant?.textContent === "waiting for assistant text…");
  });

  check("renderTurn mounts Markdown nodes", () => {
    const turn = renderTurn({ turn_id: "t-2" }, "# Title\n\n- item\n\n<script>x</script>", false);
    const assistant = byTag(turn, "div").find((node) => node.className.includes("assistant"));
    expect("assistant missing", Boolean(assistant));
    expect("assistant not pending", assistant?.className === "assistant");
    expect("h1 present", byTag(assistant, "h1").length === 1);
    expect("ul present", byTag(assistant, "ul").length === 1);
    expect("script element created", byTag(assistant, "script").length === 0);
    expect("script text preserved", assistant?.textContent.includes("<script>x</script>"));
  });

  check("empty text renders no nodes", () => {
    expect("empty render not empty", renderMarkdown("").length === 0);
    expect("null render not empty", renderMarkdown(null).length === 0);
  });

  return { failures, cases };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const { failures, cases } = runMarkdownRenderSmoke();
  if (failures.length > 0) {
    console.error("MARKDOWN_RENDER_SMOKE_FAIL (" + failures.length + " failure(s))");
    for (const failure of failures) console.error("  - " + failure);
    process.exit(1);
  }
  console.log("MARKDOWN_RENDER_CHECK_PASS (" + cases + " cases)");
}
