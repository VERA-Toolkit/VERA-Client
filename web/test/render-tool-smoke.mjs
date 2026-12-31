// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the M2 tool-lifecycle renderer.
//
// The page is inline JavaScript in web/index.html, so this script slices the
// tool renderer between its markers and runs it against a minimal DOM stub. It
// covers the five recorded dispositions, the output reference, the batch
// summary, and the "never re-derive a success" rule: a denied or cancelled
// proposal must not read as a completed call. It also asserts the page really
// subscribes to the two settlement events, so the wiring cannot regress while
// the renderer stays green. Hermetic: one local file, no network, no model.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const pagePath = resolve(here, "..", "..", "web", "index.html");

class FakeElement {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.attributes = {};
    this.className = "";
    this._text = "";
  }
  append(...kids) { this.children.push(...kids); }
  get textContent() {
    return this._text + this.children.map((child) => child.textContent).join("");
  }
  set textContent(value) {
    this._text = String(value);
    this.children = [];
  }
}

function fakeDocument() {
  return { createElement: (tag) => new FakeElement(tag) };
}

export function runToolRenderSmoke() {
  const page = readFileSync(pagePath, "utf8");
  const failures = [];
  let cases = 0;

  function expect(name, ok) {
    cases += 1;
    if (!ok) failures.push(name);
  }

  function slice(startNeedle, endNeedle) {
    const start = page.indexOf(startNeedle);
    if (start < 0) throw new Error("tool smoke: missing start marker " + JSON.stringify(startNeedle));
    const end = page.indexOf(endNeedle, start);
    if (end < 0) throw new Error("tool smoke: missing end marker " + JSON.stringify(endNeedle));
    return page.slice(start, end);
  }

  const source = slice("// TOOL RENDERER START", "// TOOL RENDERER END");
  const factory = new Function(
    "document",
    source + "\nreturn { renderToolRow, renderToolCall, renderToolBatch, toolDispositionOf };",
  );
  const renderer = factory(fakeDocument());

  function call(payload) {
    return renderer.renderToolCall(payload);
  }
  function text(node) {
    return node ? node.textContent : "";
  }

  const executed = call({
    tool_call_id: "call-list",
    tool: "list_files",
    tool_disposition: "executed",
    output_ref: "output/1",
    output_bytes: 4096,
    batch_id: "batch-1",
  });
  expect("executed tool name", text(executed).includes("list_files"));
  expect("executed disposition", text(executed).includes("executed"));
  expect("executed output bytes", text(executed).includes("4096 B"));
  expect("executed output ref", text(executed).includes("output/1"));
  expect("executed call id", text(executed).includes("call-list"));
  expect("executed class", executed.className.includes("tool-executed"));
  expect("executed tool chip is a native details disclosure", executed.tag === "details" && executed.className.includes("tool-chip") && executed.children[0].tag === "summary");
  expect("first render of a tool chip carries enter motion", executed.className.includes("tool-chip-enter"));
  const executedAgain = call({
    tool_call_id: "call-list",
    tool: "list_files",
    tool_disposition: "executed",
    output_ref: "output/1",
    output_bytes: 4096,
    batch_id: "batch-1",
  });
  expect("re-render of the same tool chip does not replay enter motion", !executedAgain.className.includes("tool-chip-enter") && executedAgain.className.includes("tool-chip"));

  const denied = call({
    tool_call_id: "call-write",
    tool: "write_file",
    tool_disposition: "denied",
    reason: "tool_not_permitted",
  });
  expect("denied disposition", text(denied).includes("denied"));
  expect("denied reason", text(denied).includes("tool_not_permitted"));
  expect("denied is not rendered as executed", !text(denied).includes("executed"));
  expect("denied class", denied.className.includes("tool-denied"));

  const cancelled = call({ tool: "read_file", tool_disposition: "cancelled" });
  expect("cancelled disposition", text(cancelled).includes("cancelled"));
  expect("cancelled is not rendered as executed", !text(cancelled).includes("executed"));

  const unknown = call({ tool: "search_text" });
  expect("missing disposition falls back to unknown", text(unknown).includes("unknown"));

  const partial = call({ tool: "read_file", tool_disposition: "executed", partial: true });
  expect("partial call is spelled out", text(partial).includes("partial"));

  const batch = renderer.renderToolBatch({
    batch_id: "batch-1",
    round: 2,
    calls: 3,
    executed: 2,
    dispositions: { executed: 2, denied: 1 },
    partial: false,
  });
  const batchText = text(batch);
  expect("batch tool chip is a native details disclosure", batch.tag === "details" && batch.className.includes("tool-chip") && batch.children[0].tag === "summary");
  expect("batch round", batchText.includes("round 2"));
  expect("batch calls", batchText.includes("3 call(s)"));
  expect("batch executed count", batchText.includes("executed 2"));
  expect("batch disposition spread", batchText.includes("denied 1") && batchText.includes("executed 2"));
  expect("batch partial is silent when false", !batchText.includes("partial"));

  const partialBatch = renderer.renderToolBatch({
    batch_id: "batch-2",
    round: 3,
    calls: 1,
    executed: 1,
    dispositions: { executed: 1 },
    partial: true,
  });
  expect("partial batch is spelled out", text(partialBatch).includes("partial"));

  expect("empty batch names the missing disposition", text(renderer.renderToolBatch({})).includes("no disposition recorded"));

  const row = renderer.renderToolRow({ kind: "batch", payload: { round: 1, calls: 0, executed: 0 } });
  expect("row dispatch to batch", text(row).startsWith("tool batch ·"));
  const callRow = renderer.renderToolRow({ kind: "call", payload: { tool: "list_files", tool_disposition: "executed" } });
  expect("row dispatch to call", text(callRow).startsWith("tool ·"));
  expect("row dispatch rejects missing record", renderer.renderToolRow(null) === null);

  expect("renderer never writes markup", !/innerHTML|outerHTML|insertAdjacentHTML/.test(source));
  expect(
    "page subscribes to tool_call.settled",
    new RegExp('"tool_call\\.settled"').test(page),
  );
  expect(
    "page subscribes to tool_batch.settled",
    new RegExp('"tool_batch\\.settled"').test(page),
  );
  expect(
    "run stream forwards both settlement events",
    /const names = \[[^\]]*"tool_call\.settled"[^\]]*"tool_batch\.settled"/.test(page),
  );
  expect(
    "tool rows are attached to the rendered turn",
    /for \(const record of toolRows \|\| \[\]\)/.test(page),
  );

  return { failures, cases };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const { failures, cases } = runToolRenderSmoke();
  if (failures.length > 0) {
    console.error("TOOL_RENDER_SMOKE_FAIL (" + failures.length + " failure(s))");
    for (const failure of failures) console.error("  - " + failure);
    process.exit(1);
  }
  console.log("TOOL_RENDER_CHECK_PASS (" + cases + " cases)");
}
